package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// The sweeper is a second, tiny container without a network. It is the only part with write access to the
// torrents folder, and it can do one thing there: remove a file that is still in the library as well.
// So whatever it is asked, it can't remove the last copy of anything.

type Copy struct{ Library, Path string }

type findRequest struct {
	Files []string // library files
	Skip  []string // files and folders that qBittorrent lists, as paths below the torrents folder
	Words []string // look here first
}

type Sweeper struct{ library, torrents string }

// inside turns an absolute path into one below root, or refuses.
func inside(root, path string) (string, error) {
	rel, err := filepath.Rel(root, path)
	if err != nil || !filepath.IsAbs(path) || rel == "." || !filepath.IsLocal(rel) {
		return "", errors.New("that path isn't allowed")
	}
	return rel, nil
}

func (s Sweeper) open() (lib, tor *os.Root, err error) {
	if lib, err = os.OpenRoot(s.library); err != nil {
		return nil, nil, errors.New("the library folder isn't there")
	}
	if tor, err = os.OpenRoot(s.torrents); err != nil {
		lib.Close()
		return nil, nil, errors.New("the torrents folder isn't there")
	}
	return lib, tor, nil
}

const maxLooks = 4000 // files looked at in one search, to go easy on the disk

// find looks for other names of these library files, only in entries qBittorrent doesn't list, and stops
// as soon as it has them all.
func (s Sweeper) find(ctx context.Context, q findRequest) ([]Copy, error) {
	lib, tor, err := s.open()
	if err != nil {
		return nil, err
	}
	defer lib.Close()
	defer tor.Close()
	type want struct {
		path string
		info fs.FileInfo
		left uint64
	}
	var wants []*want
	for _, f := range q.Files {
		rel, err := inside(s.library, f)
		if err != nil {
			return nil, err
		}
		fi, err := lib.Lstat(rel)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
			wants = append(wants, &want{f, fi, uint64(st.Nlink) - 1})
		}
	}
	top, err := fs.ReadDir(tor.FS(), ".")
	if err != nil {
		return nil, errors.New("the torrents folder can't be read")
	}
	likely := func(e fs.DirEntry) int {
		n := strings.ToLower(e.Name())
		for _, w := range q.Words {
			if strings.Contains(n, strings.ToLower(w)) {
				return 0
			}
		}
		return 1
	}
	slices.SortStableFunc(top, func(a, b fs.DirEntry) int { return likely(a) - likely(b) })
	var out []Copy
	looks := 0
	done := func() bool {
		return !slices.ContainsFunc(wants, func(w *want) bool { return w.left > 0 })
	}
	for _, e := range top {
		if done() || looks >= maxLooks {
			break
		}
		err := fs.WalkDir(tor.FS(), e.Name(), func(p string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil || looks >= maxLooks || done() {
				return fs.SkipAll
			}
			if slices.Contains(q.Skip, p) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if strings.Count(p, "/") >= 4 {
					return fs.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() {
				return nil
			}
			looks++
			fi, err := tor.Lstat(p)
			if err != nil {
				return nil
			}
			for _, w := range wants {
				if w.left > 0 && os.SameFile(fi, w.info) {
					w.left--
					out = append(out, Copy{w.path, filepath.Join(s.torrents, p)})
				}
			}
			return nil
		})
		if err != nil {
			return nil, errors.New("the disk isn't answering")
		}
	}
	return out, nil
}

// remove deletes these copies. Each one is checked right before: the same data must still be in the library.
func (s Sweeper) remove(copies []Copy) (int, error) {
	lib, tor, err := s.open()
	if err != nil {
		return 0, err
	}
	defer lib.Close()
	defer tor.Close()
	for n, c := range copies {
		keep, err := inside(s.library, c.Library)
		if err != nil {
			return n, err
		}
		gone, err := inside(s.torrents, c.Path)
		if err != nil {
			return n, err
		}
		a, err := lib.Lstat(keep)
		if err != nil {
			return n, fmt.Errorf("%s isn't in the library, so its copy stays", filepath.Base(keep))
		}
		b, err := tor.Lstat(gone)
		if err != nil {
			return n, fmt.Errorf("the copy of %s isn't there any more", filepath.Base(keep))
		}
		st, ok := b.Sys().(*syscall.Stat_t)
		if !ok || !a.Mode().IsRegular() || !b.Mode().IsRegular() || !os.SameFile(a, b) || st.Nlink < 2 {
			return n, fmt.Errorf("%s isn't the same file as the one in the library, so it stays", filepath.Base(gone))
		}
		if err := tor.Remove(gone); err != nil {
			return n, fmt.Errorf("the copy of %s couldn't be removed", filepath.Base(keep))
		}
		log.Printf("removed the second copy %s", gone)
		for d := filepath.Dir(gone); d != "."; d = filepath.Dir(d) {
			if tor.Remove(d) != nil { // only works on an empty folder
				break
			}
		}
	}
	return len(copies), nil
}

func (s Sweeper) handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /ok", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	answer := func(w http.ResponseWriter, v any, err error) {
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		_ = json.NewEncoder(w).Encode(v)
	}
	m.HandleFunc("POST /find", func(w http.ResponseWriter, r *http.Request) {
		var q findRequest
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&q) != nil {
			http.Error(w, "that wasn't readable", 400)
			return
		}
		c, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		l, err := s.find(c, q)
		answer(w, l, err)
	})
	m.HandleFunc("POST /remove", func(w http.ResponseWriter, r *http.Request) {
		var q []Copy
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&q) != nil {
			http.Error(w, "that wasn't readable", 400)
			return
		}
		n, err := s.remove(q)
		answer(w, n, err)
	})
	return m
}

func (s Sweeper) serve(ctx context.Context, socket string) error {
	_ = os.Remove(socket)
	l, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	if err := os.Chmod(socket, 0o660); err != nil {
		return err
	}
	srv := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	}()
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func sweep() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	log.Print("sweeper is running")
	return Sweeper{"/data/media", "/data/torrents"}.serve(ctx, env("SWEEP_SOCKET", "/sweep/sweep.sock"))
}

// ---- The app's side ----

// askSweeper talks to the helper over its socket file.
func (a *App) askSweeper(ctx context.Context, method, path string, in, out any) error {
	c := &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "unix", a.cfg.SweepSocket)
	}}}
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://sweeper"+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	res, err := c.Do(req)
	if err != nil {
		return errors.New("the helper for second copies isn't running")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		m := make([]byte, 300)
		n, _ := res.Body.Read(m)
		return errors.New(strings.TrimSpace(string(m[:n])))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

const torrentsFolder = "/data/torrents"

// findCopies looks up where the second copies of a title are that no torrent knows about.
func (a *App) findCopies(ctx context.Context, sh *Shelf, t Title) ([]Copy, error) {
	q := findRequest{}
	for _, f := range t.Files {
		if sh.strays(f) > 0 {
			q.Files = append(q.Files, f.Path)
		}
	}
	if len(q.Files) == 0 {
		return nil, nil
	}
	for _, tor := range sh.Torrents {
		for _, f := range tor.Files {
			first, _, _ := strings.Cut(f.Name, "/") // the torrent's own folder, or its single file
			rel, err := filepath.Rel(a.torrentsFolder(), filepath.Join(tor.SavePath, first))
			if err == nil && filepath.IsLocal(rel) && !slices.Contains(q.Skip, rel) {
				q.Skip = append(q.Skip, rel)
			}
		}
	}
	for _, w := range strings.FieldsFunc(t.Name, func(r rune) bool { return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') }) {
		if len(w) >= 4 && w != "season" {
			q.Words = append(q.Words, w)
		}
	}
	var out []Copy
	err := a.askSweeper(ctx, "POST", "/find", q, &out)
	return out, err
}

func (a *App) torrentsFolder() string {
	if a.cfg.TorrentsFolder != "" {
		return a.cfg.TorrentsFolder
	}
	return torrentsFolder
}

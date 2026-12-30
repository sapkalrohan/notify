package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSweeperOnlyRemovesDuplicates(t *testing.T) {
	d := &disk{t: t, root: t.TempDir()}
	s := Sweeper{filepath.Join(d.root, "media"), filepath.Join(d.root, "torrents")}
	lib := d.file("media/movies/a.mkv", 1000)
	d.link(lib, "torrents/A Movie/a.mkv")
	d.link(lib, "torrents/Full/a.mkv")
	d.file("torrents/Full/readme.txt", 5)
	d.file("torrents/same-size.mkv", 1000)
	d.link(filepath.Join(d.root, "torrents/same-size.mkv"), "torrents/same-size-again.mkv") // two names, but none in the library
	d.file("torrents/only.mkv", 2000)
	d.file("secret.txt", 9)
	d.link(filepath.Join(d.root, "secret.txt"), "media/movies/secret.txt")
	_ = os.Symlink(lib, filepath.Join(d.root, "torrents/link.mkv"))
	_ = os.Symlink(d.root, filepath.Join(d.root, "torrents/up"))
	tor := func(n string) string { return filepath.Join(s.torrents, n) }
	for name, c := range map[string]Copy{
		"another file of the same size":    {lib, tor("same-size.mkv")},
		"a file the library doesn't have":  {lib, tor("only.mkv")},
		"not in the library any more":      {filepath.Join(s.library, "movies/gone.mkv"), tor("A Movie/a.mkv")},
		"outside the torrents folder":      {lib, lib},
		"climbing out":                     {filepath.Join(s.library, "movies/secret.txt"), s.torrents + "/../secret.txt"},
		"climbing out through a link":      {filepath.Join(s.library, "movies/secret.txt"), tor("up/secret.txt")},
		"a symbolic link":                  {lib, tor("link.mkv")},
		"a folder":                         {lib, tor("A Movie")},
		"the torrents folder itself":       {lib, s.torrents},
		"a library path that isn't one":    {tor("A Movie/a.mkv"), tor("A Movie/a.mkv")},
		"the same file named as both ways": {tor("Full/a.mkv"), tor("A Movie/a.mkv")},
		"empty":                            {},
	} {
		if n, err := s.remove([]Copy{c}); err == nil || n != 0 {
			t.Errorf("%s: removed %d, %v", name, n, err)
		}
	}
	for _, f := range []string{"media/movies/a.mkv", "torrents/A Movie/a.mkv", "torrents/Full/a.mkv", "torrents/same-size.mkv", "torrents/only.mkv", "secret.txt"} {
		if !d.left(f) {
			t.Fatal(f, "is gone")
		}
	}
	if n, err := s.remove([]Copy{{lib, tor("A Movie/a.mkv")}, {lib, tor("Full/a.mkv")}}); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	if d.left("torrents/A Movie/a.mkv") || d.left("torrents/Full/a.mkv") || !d.left("media/movies/a.mkv") || !d.left("torrents/Full/readme.txt") {
		t.Fatal("the wrong files are gone")
	}
	if _, err := os.Stat(tor("A Movie")); err == nil {
		t.Error("an empty folder is left")
	}
}

func TestSweeperFinds(t *testing.T) {
	d := &disk{t: t, root: t.TempDir()}
	s := Sweeper{filepath.Join(d.root, "media"), filepath.Join(d.root, "torrents")}
	a, b, c := d.file("media/a.mkv", 1000), d.file("media/b.mkv", 1000), d.file("media/c.mkv", 1000)
	d.link(a, "torrents/zz Mayday/disc/a.mkv")
	d.link(b, "torrents/shared/listed/b.mkv")
	d.link(c, "torrents/shared/forgotten.mkv") // next to something qBittorrent lists
	d.file("torrents/aa/other.mkv", 1000)
	got, err := s.find(context.Background(), findRequest{Files: []string{a, b, c}, Skip: []string{"shared/listed"}, Words: []string{"mayday"}})
	if err != nil || len(got) != 2 || got[0] != (Copy{a, filepath.Join(s.torrents, "zz Mayday/disc/a.mkv")}) || got[1] != (Copy{c, filepath.Join(s.torrents, "shared/forgotten.mkv")}) {
		t.Fatal(got, err)
	}
	if _, err := s.find(context.Background(), findRequest{Files: []string{"/etc/passwd"}}); err == nil {
		t.Fatal("looked outside the library")
	}
}

// helper runs a real sweeper on a socket, over the stand-in library.
func helper(t *testing.T, a *App, d *disk) {
	t.Helper()
	dir, err := os.MkdirTemp("", "sw") // a socket's path has to be short
	if err != nil {
		t.Fatal(err)
	}
	a.cfg.SweepSocket, a.cfg.TorrentsFolder = filepath.Join(dir, "s"), filepath.Join(d.root, "torrents")
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = Sweeper{d.root, a.cfg.TorrentsFolder}.serve(ctx, a.cfg.SweepSocket)
	}()
	t.Cleanup(func() { stop(); <-done; os.RemoveAll(dir) })
	for i := 0; a.askSweeper(ctx, "GET", "/ok", nil, nil) != nil; i++ {
		if i > 100 {
			t.Fatal("the helper didn't start")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSecondCopyCheckbox(t *testing.T) {
	a, _, d := library(t)
	v := finish(t, a, begin(t, a, []string{"nora"}, "movie:1", "movie:4"))
	b := signIn(t, a)
	path := fmt.Sprintf("/votes/%d/delete", v.ID)
	q := url.Values{"t": {fmt.Sprint(v.Titles[0].ID), fmt.Sprint(v.Titles[1].ID)}}
	four := fmt.Sprint(v.Titles[1].ID)
	show := func(extra ...string) string {
		x := url.Values{"t": q["t"]}
		for _, e := range extra {
			x.Add("c", e)
		}
		return b.do("GET", path+"?"+x.Encode(), nil).Body.String()
	}
	box4 := `name="c" value="` + four + `"`
	// without the helper there is nothing to tick, and it says why
	a.cfg.SweepSocket = filepath.Join(t.TempDir(), "none")
	if s := show(); strings.Contains(s, box4) || !strings.Contains(s, "the helper for second copies isn&#39;t running") {
		t.Fatal(s)
	}
	helper(t, a, d)
	// not ticked by itself
	s := show()
	if !strings.Contains(s, "Delete the second copy of Movie 4 too (104 MB)") || !strings.Contains(s, "forgotten.mkv") || strings.Contains(s, box4+" checked") ||
		!strings.Contains(s, "104 MB would be free") || strings.Contains(s, "with its second copy") || strings.Contains(s, "second copy of Movie 1") {
		t.Fatal(s)
	}
	// ticked, but a dry run
	s = show(four)
	if !strings.Contains(s, box4+" checked") || !strings.Contains(s, "209 MB would be free") || !strings.Contains(s, "with its second copy") || strings.Contains(s, "would stay taken") {
		t.Fatal(s)
	}
	post := func(page string, c ...string) {
		b.do("POST", path, url.Values{"t": q["t"], "c": c, "sum": {sum(page)}})
	}
	post(s, four)
	if len(d.changes) != 0 || !d.left("torrents/forgotten.mkv") || !d.left("movies/m4.mkv") {
		t.Fatal("a dry run changed something:", d.changes)
	}
	_ = a.st.SetBool("delete_real", true)
	// ticking on one page and sending something else doesn't pass
	post(show(), four)
	if s := b.do("GET", "/votes", nil).Body.String(); !strings.Contains(s, "something changed since you looked") || !d.left("torrents/forgotten.mkv") || len(d.changes) != 0 {
		t.Fatal(d.changes)
	}
	post(show(four), four)
	for f, stays := range map[string]bool{"movies/m1.mkv": false, "torrents/m1.mkv": false, "movies/m4.mkv": false, "torrents/forgotten.mkv": false,
		"movies/m3.mkv": true, "torrents/m3.mkv": true, "torrents/game.iso": true, "torrents/other.iso": true, "torrents/pack/s4e1.mkv": true} {
		if d.left(f) != stays {
			t.Errorf("%s: still there %v, want %v", f, !stays, stays)
		}
	}
}

func TestSecondCopyStaysWhenNotTicked(t *testing.T) {
	a, _, d := library(t)
	helper(t, a, d)
	_ = a.st.SetBool("delete_real", true)
	v := finish(t, a, begin(t, a, []string{"nora"}, "movie:4"))
	if _, err := a.remove(context.Background(), plan(t, a, v)); err != nil {
		t.Fatal(err)
	}
	if d.left("movies/m4.mkv") || !d.left("torrents/forgotten.mkv") {
		t.Fatal("not ticked, but something else happened")
	}
}

func TestSecondCopyThatChangedStopsTheDelete(t *testing.T) {
	a, _, d := library(t)
	helper(t, a, d)
	_ = a.st.SetBool("delete_real", true)
	v := finish(t, a, begin(t, a, []string{"nora"}, "movie:4"))
	id := map[int64]bool{v.Titles[0].ID: true}
	p, _, err := a.votePlan(context.Background(), v, id, id, nil)
	if err != nil || !p.Titles[0].Take || p.Stays != 0 {
		t.Fatal(p, err)
	}
	_ = os.Remove(filepath.Join(d.root, "torrents/forgotten.mkv"))
	d.file("torrents/forgotten.mkv", 100*mb+4) // same name and size, but another file
	d.link(filepath.Join(d.root, "torrents/forgotten.mkv"), "elsewhere.mkv")
	if _, err := a.remove(context.Background(), p); err == nil || !d.left("torrents/forgotten.mkv") || !d.left("movies/m4.mkv") || len(d.changes) != 0 {
		t.Fatal(err, d.changes)
	}
}

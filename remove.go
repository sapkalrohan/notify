package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
)

// Everything that can delete something is in this file, and every such call goes through change(). The one
// exception is the helper in sweeper.go, which only this file asks to remove something.

var errDryRun = errors.New("deleting is switched off, so nothing was deleted")

// change is the only way to alter anything in Radarr, Sonarr or qBittorrent. It refuses unless the admin
// has switched real deleting on.
func (a *App) change(f func() error) error {
	if !a.st.Bool("delete_real", false) {
		return errDryRun
	}
	return f()
}

const bigFile = 50 << 20 // smaller files are samples, subtitles and texts

type PlanTitle struct {
	Title
	VoteTitle int64
	Problem   string // not empty: it stays
	Copies    []Copy // second copies in the torrents folder that no torrent knows about
	CopySize  int64
	CopyNote  string // why they can't be removed
	Take      bool   // the admin ticked them
}

type PlanTorrent struct {
	Hash, Name string
	Remove     bool
	Why        string
	Extra      []string // big files that aren't in the library
	ExtraSize  int64
}

type Plan struct {
	Titles       []PlanTitle
	Torrents     []PlanTorrent
	Frees, Stays int64
	Loose        int64 // part of Stays that has a second copy no torrent knows about
	Ready        int   // titles without a problem
}

// Sum changes whenever the plan would delete something else than what the admin was shown. The order in
// which the apps list things doesn't matter.
func (p Plan) Sum() string {
	var l []string
	for _, t := range p.Titles {
		if t.Problem != "" {
			continue
		}
		l = append(l, t.Key)
		for _, f := range t.Files {
			l = append(l, fmt.Sprintln(t.Key, f.ID, f.Path, f.Size))
		}
		if t.Take {
			for _, c := range t.Copies {
				l = append(l, fmt.Sprintln("copy", c.Path, c.Library))
			}
		}
	}
	for _, t := range p.Torrents {
		l = append(l, fmt.Sprintln(t.Hash, t.Remove))
	}
	sort.Strings(l)
	h := sha256.Sum256([]byte(strings.Join(l, "\n")))
	return hex.EncodeToString(h[:])[:16]
}

// isSample spots the short preview clip that often comes with a movie.
func isSample(f torrentFile) bool {
	return f.Size < 1<<30 && strings.Contains(strings.ToLower(f.Name[strings.LastIndexByte(f.Name, '/')+1:]), "sample")
}

// Extras names the first few files that aren't in the library.
func (t PlanTorrent) Extras() string {
	l := append([]string(nil), t.Extra...)
	sort.Strings(l)
	if len(l) > 3 {
		l = append(l[:3], fmt.Sprint(len(l)-3, " more"))
	}
	return joinAnd(l)
}

// CopyNames shows where the second copies are, shortened.
func (t PlanTitle) CopyNames() string {
	var l []string
	for _, c := range t.Copies {
		l = append(l, strings.TrimPrefix(c.Path, torrentsFolder+"/"))
	}
	if len(l) > 2 {
		l = append(l[:2], fmt.Sprint(len(l)-2, " more"))
	}
	return joinAnd(l)
}

// planRemoval works out what deleting these titles together would do. It only looks.
func planRemoval(sh *Shelf, titles []PlanTitle, takeExtras map[string]bool) Plan {
	p := Plan{Titles: titles}
	going := map[string]bool{}
	for _, t := range titles {
		if t.Problem == "" {
			going[t.Key] = true
			p.Ready++
		}
	}
	owner := map[int64][]Title{} // exact file size -> who has a file like that
	for _, t := range sh.Titles {
		for _, f := range t.Files {
			owner[f.Size] = append(owner[f.Size], t)
		}
	}
	leaves := map[int64]bool{} // sizes whose torrent copy goes too
	for _, tor := range sh.Torrents {
		mine, stay := false, map[string]bool{}
		x := PlanTorrent{Hash: tor.Hash, Name: tor.Name}
		for _, f := range tor.Files {
			if f.Progress == 0 {
				continue
			}
			for _, t := range owner[f.Size] {
				if going[t.Key] {
					mine = true
				} else {
					stay[t.Name] = true
				}
			}
			if len(owner[f.Size]) == 0 && f.Size >= bigFile && !isSample(f) {
				x.Extra = append(x.Extra, f.Name[strings.LastIndexByte(f.Name, '/')+1:])
				x.ExtraSize += f.Size
			}
		}
		if !mine {
			continue
		}
		switch {
		case len(stay) > 0:
			names := make([]string, 0, len(stay))
			for n := range stay {
				names = append(names, n)
			}
			sort.Strings(names)
			if len(names) > 3 {
				names = append(names[:3], fmt.Sprint(len(names)-3, " more"))
			}
			x.Why = "stays, because it also holds " + joinAnd(names)
		case len(x.Extra) > 0 && !takeExtras[tor.Hash]:
			x.Why = "stays, because it also holds " + plural(len(x.Extra), "file") + " that aren't in your library"
			if len(x.Extra) == 1 {
				x.Why = "stays, because it also holds a file that isn't in your library"
			}
		default:
			x.Remove = true
			for _, f := range tor.Files {
				leaves[f.Size] = true
			}
			if takeExtras[tor.Hash] {
				p.Frees += x.ExtraSize
			}
		}
		p.Torrents = append(p.Torrents, x)
	}
	for _, t := range titles {
		if t.Problem != "" {
			continue
		}
		found := map[string]int{}
		if t.Take {
			for _, c := range t.Copies {
				found[c.Library]++
			}
		}
		for _, f := range t.Files {
			left := f.Links - 1 - found[f.Path]
			if leaves[f.Size] {
				left--
			}
			if left <= 0 {
				p.Frees += f.Size
				continue
			}
			p.Stays += f.Size
			if sh.strays(f)-found[f.Path] > 0 {
				p.Loose += f.Size
			}
		}
	}
	return p
}

// votePlan checks the chosen titles of a finished vote against how things are right now.
func (a *App) votePlan(ctx context.Context, v Vote, chosen, takeCopies map[int64]bool, takeExtras map[string]bool) (Plan, *Shelf, error) {
	if !a.qbitReady() {
		return Plan{}, nil, errors.New("connect qBittorrent in Setup first. Without it, deleting wouldn't free the space")
	}
	if v.State != "closed" {
		return Plan{}, nil, errors.New("the vote is still running")
	}
	sh, err := a.shelf(ctx, true)
	if err != nil {
		return Plan{}, nil, err
	}
	var l []PlanTitle
	for _, vt := range v.Titles {
		if !chosen[vt.ID] {
			continue
		}
		t, ok := sh.find(vt.Key)
		x := PlanTitle{Title: t, VoteTitle: vt.ID}
		switch {
		case vt.DeletedAt > 0:
			x.Problem = "It was already deleted."
		case !ok:
			x.Title = Title{Key: vt.Key, Name: vt.Name}
			x.Problem = "It isn't on the disk any more."
		case vt.Outcome != "go" && vt.Outcome != "ask":
			x.Problem = "Someone wants to keep it."
		case !t.Visible():
			x.Problem = "Its files can't be seen right now. If it's on the extra drive, open that first."
		case t.LastWatched() > v.Created:
			x.Problem = t.Watched[0].Name + " watched it " + ago(t.LastWatched()) + ", after the vote started."
		case len(t.Requested) > 0 && t.Requested[len(t.Requested)-1].At > v.Created:
			x.Problem = t.Requested[len(t.Requested)-1].Name + " requested it after the vote started."
		case t.InVote > 0:
			x.Problem = "It's in another vote that is still running."
		case t.KeptUntil > now():
			x.Problem = "Someone chose Keep in another vote."
		case t.Stuck > 0:
			if x.Copies, err = a.findCopies(ctx, sh, t); err != nil {
				x.CopyNote = err.Error()
			} else if len(x.Copies) == 0 {
				x.CopyNote = "it wasn't found"
			}
			for _, f := range t.Files {
				if slices.ContainsFunc(x.Copies, func(c Copy) bool { return c.Library == f.Path }) {
					x.CopySize += f.Size
				}
			}
			x.Take = takeCopies[vt.ID] && len(x.Copies) > 0
		}
		l = append(l, x)
	}
	return planRemoval(sh, l, takeExtras), sh, nil
}

// remove carries a plan out. The torrents go first: if anything after that fails, the title is still in the
// library and can be tried again. The other way round, a torrent could be left that nothing points to.
// Then the second copies the admin ticked, then the library.
func (a *App) remove(ctx context.Context, p Plan) (gone []PlanTitle, err error) {
	if p.Ready == 0 {
		return nil, errors.New("there is nothing to delete")
	}
	var hashes []string
	for _, t := range p.Torrents {
		if t.Remove {
			hashes = append(hashes, t.Hash)
		}
	}
	if len(hashes) > 0 {
		if err = a.change(func() error {
			q := a.qbit()
			c, err := q.client(ctx)
			if err != nil {
				return err
			}
			return q.post(ctx, c, "/torrents/delete", url.Values{"hashes": {strings.Join(hashes, "|")}, "deleteFiles": {"true"}})
		}); err != nil {
			return nil, err
		}
		log.Printf("removed %d torrent(s) with their files", len(hashes))
	}
	var copies []Copy
	for _, t := range p.Titles {
		if t.Problem == "" && t.Take {
			copies = append(copies, t.Copies...)
		}
	}
	if len(copies) > 0 { // while the library still has them: the helper insists on that
		if err = a.change(func() error { return a.askSweeper(ctx, "POST", "/remove", copies, nil) }); err != nil {
			return nil, err
		}
	}
	for _, t := range p.Titles {
		if t.Problem != "" {
			continue
		}
		if t.Kind == "movie" {
			err = a.change(func() error {
				return a.radarr().send(ctx, "DELETE", fmt.Sprintf("/movie/%d?deleteFiles=true&addImportExclusion=false", t.ArrID), nil)
			})
		} else {
			err = a.removeSeason(ctx, t.Title)
		}
		if err != nil {
			return gone, fmt.Errorf("%s: %w", t.Name, err)
		}
		log.Printf("deleted %s from the library", t.Name)
		gone = append(gone, t)
	}
	return gone, nil
}

// removeSeason first tells Sonarr to stop looking for the season, or it might download it again.
func (a *App) removeSeason(ctx context.Context, t Title) error {
	s := a.sonarr()
	path := fmt.Sprint("/series/", t.ArrID)
	var series map[string]any // everything Sonarr knows about it goes back unchanged, except one switch
	if err := s.get(ctx, path, &series); err != nil {
		return err
	}
	found := false
	l, _ := series["seasons"].([]any)
	for _, x := range l {
		if m, ok := x.(map[string]any); ok && m["seasonNumber"] == float64(t.Season) {
			m["monitored"], found = false, true
		}
	}
	if !found {
		return errors.New("Sonarr doesn't list that season")
	}
	if err := a.change(func() error { return s.send(ctx, "PUT", path, series) }); err != nil {
		return err
	}
	ids := make([]int64, 0, len(t.Files))
	for _, f := range t.Files {
		ids = append(ids, f.ID)
	}
	return a.change(func() error {
		return s.send(ctx, "DELETE", "/episodefile/bulk", map[string]any{"episodeFileIds": ids})
	})
}

// deleting big files can take a while on a hard disk
var slowClient = &http.Client{Timeout: 3 * time.Minute}

func (a Arr) send(ctx context.Context, method, path string, in any) error {
	return call(ctx, slowClient, a.Name, method, a.Base+"/api/v3"+path, map[string]string{"X-Api-Key": a.Key}, in, nil)
}

// waitGone checks that the files have really left the disk. It returns the ones that haven't, or that
// can't be checked.
func waitGone(titles []PlanTitle, patience time.Duration) (left []string) {
	end := time.Now().Add(patience)
	for {
		res := make(chan []string, 1)
		if err := within(10*time.Second, func() {
			var l []string
			for _, t := range titles {
				for _, f := range t.Files {
					if _, err := os.Lstat(f.Path); !errors.Is(err, os.ErrNotExist) {
						l = append(l, f.Path)
					}
				}
			}
			res <- l
		}); err != nil {
			return []string{"unknown: " + err.Error()}
		}
		if left = <-res; len(left) == 0 || time.Now().After(end) {
			return left
		}
		time.Sleep(time.Second)
	}
}

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The shelf is what is on disk right now: every movie and every season, how big it is, who asked for it,
// who watched it and which torrents belong to it. It is put together when a vote page needs it.

type MediaFile struct {
	ID    int64
	Path  string
	Size  int64
	Links int // names this file has on disk. 2 usually means the torrent still has it too. 0: can't be seen
}

type Seen struct {
	Person int64
	Name   string
	At     int64
}

// Title is one thing that can be voted on: a movie, or one season of a show.
type Title struct {
	Key                      string // movie:<tmdb> or season:<tvdb>:<season>
	Kind, Name, JellyfinID   string
	TMDB, TVDB, ArrID        int64
	Season                   int
	Size, Added              int64
	Files                    []MediaFile
	Watched                  []Seen // latest first
	Requested                []Seen // At is when they asked
	KeptUntil, InVote, Stuck int64  // Stuck: bytes that deleting wouldn't free
	Decided                  int64  // when a vote about it ended without a Keep, if it is still here
}

func (t Title) LastWatched() int64 {
	if len(t.Watched) == 0 {
		return 0
	}
	return t.Watched[0].At
}

func (t Title) Visible() bool {
	for _, f := range t.Files {
		if f.Links == 0 {
			return false
		}
	}
	return len(t.Files) > 0
}

type Shelf struct {
	At          time.Time
	Titles      []Title
	Torrents    []torrent
	Free, Total int64 // the data drive
	listed      map[int64]bool
}

func (s *Shelf) find(key string) (Title, bool) {
	for _, t := range s.Titles {
		if t.Key == key {
			return t, true
		}
	}
	return Title{}, false
}

// strays counts the other names a library file has on disk that no torrent knows about.
func (s *Shelf) strays(f MediaFile) int {
	if s.listed == nil {
		s.listed = map[int64]bool{}
		for _, t := range s.Torrents {
			for _, x := range t.Files {
				if x.Progress > 0 {
					s.listed[x.Size] = true
				}
			}
		}
	}
	n := f.Links - 1
	if s.listed[f.Size] {
		n--
	}
	return max(n, 0)
}

// ---- What the apps say ----

type arrFile struct {
	ID        int64
	Path      string
	Size      int64
	Season    int       `json:"seasonNumber"`
	DateAdded time.Time `json:"dateAdded"`
}

type shelfMovie struct {
	ID          int64
	Title       string
	Year        int
	TmdbID      int64   `json:"tmdbId"`
	HasFile     bool    `json:"hasFile"`
	File        arrFile `json:"movieFile"`
	Monitored   bool
	IsAvailable bool `json:"isAvailable"`
}

type shelfSeries struct {
	sonarrSeries
	TvdbID     int64 `json:"tvdbId"`
	Statistics struct {
		SizeOnDisk int64 `json:"sizeOnDisk"`
	}
}

type play struct {
	ID       string `json:"Id"`
	Type     string
	SeriesID string `json:"SeriesId"`
	Season   *int   `json:"ParentIndexNumber"`
	UserData struct {
		LastPlayedDate *time.Time
	}
}

// Plays lists what this user has played, latest first.
func (j Jellyfin) Plays(ctx context.Context) ([]play, error) {
	var all []play
	for start := 0; start < 20000; start += 500 {
		var r struct{ Items []play }
		q := url.Values{"recursive": {"true"}, "includeItemTypes": {"Movie,Episode"}, "sortBy": {"DatePlayed"}, "sortOrder": {"Descending"}, "enableImages": {"false"},
			"enableTotalRecordCount": {"false"}, "limit": {"500"}, "startIndex": {fmt.Sprint(start)}}
		if err := j.get(ctx, "/Items", q, &r); err != nil {
			return nil, err
		}
		for _, p := range r.Items {
			if p.UserData.LastPlayedDate == nil {
				return all, nil // from here on nothing was ever played
			}
			all = append(all, p)
		}
		if len(r.Items) < 500 {
			break
		}
	}
	return all, nil
}

// showID finds a show in Jellyfin. Seerr and Jellyfin can file a show under different TMDB numbers, so
// Sonarr's own come before Seerr's.
func showID(lib Library, tvdb int64, s *sonarrSeries, tmdb int64) string {
	keys := []string{fmt.Sprint("tvdb:", tvdb)}
	if s != nil {
		keys = append(keys, fmt.Sprint("tmdb:", s.TmdbID), "imdb:"+s.ImdbID)
	}
	for _, k := range append(keys, fmt.Sprint("tmdb:", tmdb)) {
		if id := lib.Show[k]; id != "" {
			return id
		}
	}
	return ""
}

// links counts how many names a file has on disk, without opening it.
func links(path string) int {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return 0
	}
	if s, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(s.Nlink)
	}
	return 1
}

// within runs f but gives up waiting after d, because a failing disk can hang for minutes.
func within(d time.Duration, f func()) error {
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
		return nil
	case <-time.After(d):
		return errors.New("the disk isn't answering")
	}
}

const shelfAge = 10 * time.Minute

// shelf puts everything together. A recent one is reused unless fresh is asked for.
func (a *App) shelf(ctx context.Context, fresh bool) (*Shelf, error) {
	a.shelfMu.Lock()
	defer a.shelfMu.Unlock()
	if a.lastShelf == nil || fresh || time.Since(a.lastShelf.At) > shelfAge {
		s, err := a.loadShelf(ctx)
		if err != nil {
			return nil, err
		}
		a.lastShelf = s
	}
	s := *a.lastShelf
	s.Titles = append([]Title(nil), a.lastShelf.Titles...)
	return &s, a.markVotes(&s)
}

func (a *App) forgetShelf() {
	a.shelfMu.Lock()
	a.lastShelf = nil
	a.shelfMu.Unlock()
}

func (a *App) loadShelf(ctx context.Context) (*Shelf, error) {
	sh := &Shelf{At: time.Now()}
	lib, err := a.jellyfin().Library(ctx)
	if err != nil {
		return nil, err
	}
	var movies []shelfMovie
	if err := a.radarr().get(ctx, "/movie", &movies); err != nil {
		return nil, err
	}
	var series []shelfSeries
	if err := a.sonarr().get(ctx, "/series", &series); err != nil {
		return nil, err
	}
	byItem := map[string]int{} // Jellyfin movie id, or show id/season -> place in Titles
	for _, m := range movies {
		if !m.HasFile {
			continue
		}
		t := Title{Key: fmt.Sprint("movie:", m.TmdbID), Kind: "movie", Name: m.Title, TMDB: m.TmdbID, ArrID: m.ID, Season: -1, Size: m.File.Size,
			Added: m.File.DateAdded.Unix(), Files: []MediaFile{{ID: m.File.ID, Path: m.File.Path, Size: m.File.Size}}, JellyfinID: lib.Movie[fmt.Sprint("tmdb:", m.TmdbID)]}
		if t.JellyfinID != "" {
			byItem[t.JellyfinID] = len(sh.Titles)
		}
		sh.Titles = append(sh.Titles, t)
	}
	for _, s := range series {
		if s.Statistics.SizeOnDisk == 0 {
			continue
		}
		var files []arrFile
		if err := a.sonarr().get(ctx, fmt.Sprint("/episodefile?seriesId=", s.ID), &files); err != nil {
			return nil, err
		}
		seasons := 0
		for _, x := range s.Seasons {
			if x.SeasonNumber > 0 {
				seasons++
			}
		}
		show := showID(lib, s.TvdbID, &s.sonarrSeries, s.TmdbID)
		at := map[int]int{}
		for _, f := range files {
			n, ok := at[f.Season]
			if !ok {
				n = len(sh.Titles)
				at[f.Season] = n
				sh.Titles = append(sh.Titles, Title{Key: fmt.Sprintf("season:%d:%d", s.TvdbID, f.Season), Kind: "season", TMDB: s.TmdbID, TVDB: s.TvdbID, ArrID: s.ID, Season: f.Season,
					Name: showName(Item{Kind: "season", Title: s.Title, Season: f.Season, SeasonsInShow: seasons}), JellyfinID: show})
				if show != "" {
					byItem[fmt.Sprint(show, "/", f.Season)] = n
				}
			}
			t := &sh.Titles[n]
			t.Files = append(t.Files, MediaFile{ID: f.ID, Path: f.Path, Size: f.Size})
			t.Size += f.Size
			t.Added = max(t.Added, f.DateAdded.Unix())
		}
	}
	if err := a.addWatched(ctx, sh, byItem); err != nil {
		return nil, err
	}
	paths := map[string]int{}
	for _, t := range sh.Titles {
		for _, f := range t.Files {
			paths[f.Path] = 0
		}
	}
	res := make(chan map[string]int, 1)
	if err := within(40*time.Second, func() {
		m := make(map[string]int, len(paths))
		for p := range paths {
			m[p] = links(p)
		}
		res <- m
	}); err != nil {
		return nil, err
	}
	found := <-res
	for i := range sh.Titles {
		for n := range sh.Titles[i].Files {
			sh.Titles[i].Files[n].Links = found[sh.Titles[i].Files[n].Path]
		}
	}
	if a.qbitReady() {
		if sh.Torrents, err = a.qbit().List(ctx); err != nil {
			return nil, err
		}
	}
	var disks []struct {
		Path       string
		FreeSpace  int64 `json:"freeSpace"`
		TotalSpace int64 `json:"totalSpace"`
	}
	if a.radarr().get(ctx, "/diskspace", &disks) == nil {
		for _, d := range disks {
			if d.Path == "/data" {
				sh.Free, sh.Total = d.FreeSpace, d.TotalSpace
			}
		}
	}
	return sh, nil
}

func (a *App) addWatched(ctx context.Context, sh *Shelf, byItem map[string]int) error {
	people, err := a.st.People(`WHERE jellyfin_id IS NOT NULL ORDER BY id`)
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 3)
	plays, errs := make([][]play, len(people)), make([]error, len(people))
	for n, p := range people {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			j := a.jellyfin()
			j.UserID = p.JellyfinID.String
			plays[n], errs[n] = j.Plays(ctx)
		}()
	}
	wg.Wait()
	for n, p := range people {
		if errs[n] != nil {
			return errs[n]
		}
		seen := map[int]bool{}
		for _, x := range plays[n] {
			k := x.ID
			if x.Type == "Episode" {
				if x.Season == nil {
					continue
				}
				k = fmt.Sprint(x.SeriesID, "/", *x.Season)
			}
			i, ok := byItem[k]
			if !ok || seen[i] { // latest first, so the first one counts. Any play counts, however short
				continue
			}
			seen[i] = true
			t := &sh.Titles[i]
			t.Watched = append(t.Watched, Seen{Person: p.ID, Name: p.Name, At: x.UserData.LastPlayedDate.Unix()})
		}
	}
	for i := range sh.Titles {
		w := sh.Titles[i].Watched
		sort.SliceStable(w, func(x, y int) bool { return w[x].At > w[y].At })
	}
	return nil
}

// markVotes adds what this app knows itself: who requested a title, and whether it is in a vote or kept.
func (a *App) markVotes(sh *Shelf) error {
	at := map[string]int{}
	for i := range sh.Titles {
		at[sh.Titles[i].Key] = i
		sh.Titles[i].Requested, sh.Titles[i].Stuck = nil, 0
	}
	rows, err := a.st.db.Query(`SELECT CASE i.kind WHEN 'movie' THEN 'movie:'||i.tmdb ELSE 'season:'||i.tvdb||':'||i.season END, p.id, p.name, max(i.requested_at)
		FROM items i JOIN people p ON p.seerr_id=i.seerr_user WHERE i.state NOT IN ('declined','gone') GROUP BY 1,2 ORDER BY 4`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var s Seen
		if err := rows.Scan(&k, &s.Person, &s.Name, &s.At); err != nil {
			return err
		}
		if i, ok := at[k]; ok {
			sh.Titles[i].Requested = append(sh.Titles[i].Requested, s)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	marks, err := a.st.db.Query(`SELECT t.key, max(CASE WHEN v.state IN ('open','waiting') THEN v.id ELSE 0 END), max(t.kept_until),
		max(CASE WHEN v.state='closed' AND t.outcome IN ('go','ask') AND t.deleted_at=0 THEN v.closed_at ELSE 0 END) FROM vote_titles t JOIN votes v ON v.id=t.vote_id
		WHERE v.state IN ('open','waiting') OR (v.test=0 AND (t.kept_until>? OR (v.state='closed' AND v.closed_at>?))) GROUP BY t.key`, now(), now()-int64(a.keepDays())*86400)
	if err != nil {
		return err
	}
	defer marks.Close()
	for marks.Next() {
		var k string
		var vote, kept, decided int64
		if err := marks.Scan(&k, &vote, &kept, &decided); err != nil {
			return err
		}
		if i, ok := at[k]; ok {
			t := &sh.Titles[i]
			t.InVote, t.KeptUntil, t.Decided = vote, kept, decided
			if t.Added > decided { // it was downloaded again since
				t.Decided = 0
			}
		}
	}
	if err := marks.Err(); err != nil {
		return err
	}
	if a.qbitReady() {
		for i := range sh.Titles {
			for _, f := range sh.Titles[i].Files {
				if sh.strays(f) > 0 {
					sh.Titles[i].Stuck += f.Size
				}
			}
		}
	}
	return nil
}

// ---- qBittorrent ----

type torrentFile struct {
	Name     string
	Size     int64
	Progress float64
}

type torrent struct {
	Hash, Name string
	SavePath   string `json:"save_path"`
	Files      []torrentFile
}

type QBit struct{ Base, User, Pass string }

func (a *App) qbit() QBit {
	return QBit{trimURL(a.st.Or("qbit_url", a.cfg.QBitURL)), a.st.Get("qbit_user"), a.st.Secret("qbit_pass")}
}

func (a *App) qbitReady() bool { return a.st.Bool("qbit_ok", false) }

func (q QBit) client(ctx context.Context) (*http.Client, error) {
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Timeout: 25 * time.Second, Jar: jar}
	if q.User != "" {
		if err := q.post(ctx, c, "/auth/login", url.Values{"username": {q.User}, "password": {q.Pass}}); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func (q QBit) post(ctx context.Context, c *http.Client, path string, form url.Values) error {
	req, err := http.NewRequestWithContext(ctx, "POST", q.Base+"/api/v2"+path, strings.NewReader(form.Encode()))
	if err != nil {
		return errors.New("the address for qBittorrent isn't valid")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := c.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("can't reach qBittorrent: %v", err)
	}
	defer res.Body.Close()
	b := make([]byte, 64)
	n, _ := res.Body.Read(b)
	if res.StatusCode >= 300 || strings.HasPrefix(string(b[:n]), "Fails") {
		if path == "/auth/login" {
			return httpError{res.StatusCode, "qBittorrent refused the login. After 5 wrong tries it blocks us for an hour"}
		}
		return httpError{res.StatusCode, fmt.Sprintf("qBittorrent answered with an error (%d)", res.StatusCode)}
	}
	return nil
}

func (q QBit) Version(ctx context.Context) (string, error) {
	c, err := q.client(ctx)
	if err != nil {
		return "", err
	}
	var v struct{ Qt string }
	return v.Qt, call(ctx, c, "qBittorrent", "GET", q.Base+"/api/v2/app/buildInfo", nil, nil, &v)
}

func (q QBit) List(ctx context.Context) ([]torrent, error) {
	c, err := q.client(ctx)
	if err != nil {
		return nil, err
	}
	var l []torrent
	if err := call(ctx, c, "qBittorrent", "GET", q.Base+"/api/v2/torrents/info", nil, nil, &l); err != nil {
		return nil, err
	}
	for i := range l {
		if err := call(ctx, c, "qBittorrent", "GET", q.Base+"/api/v2/torrents/files?hash="+url.QueryEscape(l[i].Hash), nil, nil, &l[i].Files); err != nil {
			return nil, err
		}
	}
	return l, nil
}

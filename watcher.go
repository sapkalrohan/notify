package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"
)

const holdAbove = 5 // more announcements than this at once wait for the admin

func (a *App) jellyfin() Jellyfin {
	return Jellyfin{trimURL(a.st.Or("jellyfin_url", a.cfg.JellyfinURL)), a.st.Secret("jellyfin_key"), a.st.Get("jellyfin_admin_id")}
}
func (a *App) seerr() Seerr {
	return Seerr{trimURL(a.st.Or("seerr_url", a.cfg.SeerrURL)), a.st.Secret("seerr_key")}
}
func (a *App) sonarr() Arr {
	return Arr{"Sonarr", trimURL(a.st.Or("sonarr_url", a.cfg.SonarrURL)), a.st.Secret("sonarr_key")}
}
func (a *App) radarr() Arr {
	return Arr{"Radarr", trimURL(a.st.Or("radarr_url", a.cfg.RadarrURL)), a.st.Secret("radarr_key")}
}

func (a *App) connected() bool {
	return a.jellyfin().Key != "" && a.seerr().Key != "" && a.sonarr().Key != "" && a.radarr().Key != ""
}

func (a *App) text(key string) string { return a.st.Or(key, defaultTexts[key]) }

func (a *App) watch(ctx context.Context) {
	t := time.NewTicker(a.cfg.Every)
	defer t.Stop()
	for {
		if a.connected() {
			c, cancel := context.WithTimeout(ctx, 4*time.Minute)
			err := a.cycle(c)
			cancel()
			a.noteCheck(err)
		}
		if err := a.closeDue(ctx); err != nil {
			log.Printf("closing votes: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.wake:
		}
	}
}

func (a *App) noteCheck(err error) {
	_ = a.st.Set("last_check", fmt.Sprint(now()))
	msg := ""
	if err != nil {
		msg = err.Error()
		log.Printf("check failed: %v", err)
	}
	_ = a.st.Set("last_check_error", msg)
}

// cycle is one look at everything. If any app can't be read, nothing is decided and the next cycle tries again.
func (a *App) cycle(ctx context.Context) error {
	a.cycleMu.Lock()
	defer a.cycleMu.Unlock()
	if err := a.syncPeople(ctx); err != nil {
		return err
	}
	reqs, err := a.seerr().Requests(ctx)
	if err != nil {
		return err
	}
	lib, err := a.jellyfin().Library(ctx)
	if err != nil {
		return err
	}
	if len(reqs) == 0 || len(lib.Movie)+len(lib.Show) == 0 {
		return errors.New("Seerr or Jellyfin came back empty, so nothing was decided")
	}
	first := !a.st.Bool("baseline_done", false)
	if err := a.addItems(reqs); err != nil {
		return err
	}
	if err := a.closeDeleted(reqs); err != nil {
		return err
	}
	open, err := a.st.Items(`WHERE state='open' ORDER BY id`)
	if err != nil {
		return err
	}
	facts := &factFinder{a: a, reqs: reqs, lib: lib, series: map[int64]*seriesFacts{}, details: map[int64]seerrRequest{}}
	wait := a.st.Bool("wait_full_season", false)
	var done, still []Item
	for _, it := range open {
		r, ok := reqs[it.RequestID]
		if !ok {
			it.State, it.Reason = stGone, "The request was removed from Seerr"
			if err := a.st.SaveItem(it); err != nil {
				return err
			}
			continue
		}
		if first && r.Status == reqCompleted {
			it.State = stBaseline // finished some time in the past
			if err := a.st.SaveItem(it); err != nil {
				return err
			}
			continue
		}
		f, err := facts.find(ctx, &it, r)
		if err != nil {
			return err // decide nothing on half the facts
		}
		it = judge(it, f, wait, time.Now())
		switch it.State {
		case stDone:
			it.DoneAt = now()
			if first {
				it.State = stBaseline
			} else {
				done = append(done, it)
				continue // saved together with its message below
			}
		case stOpen:
			still = append(still, it)
		}
		if err := a.st.SaveItem(it); err != nil {
			return err
		}
	}
	if first {
		if err := a.st.SetBool("baseline_done", true); err != nil {
			return err
		}
		log.Printf("first look finished: %d requests still open", len(still))
		return nil
	}
	if err := a.announce(done, still); err != nil {
		return err
	}
	return a.tellWaiting(ctx, lib) // last, so that nobody hears twice
}

// addItems starts following requests we haven't seen before.
func (a *App) addItems(reqs map[int64]seerrRequest) error {
	known := map[string]bool{}
	items, err := a.st.Items("")
	if err != nil {
		return err
	}
	for _, i := range items {
		known[fmt.Sprint(i.RequestID, "/", i.Season)] = true
	}
	add := func(r seerrRequest, kind string, season int) error {
		if known[fmt.Sprint(r.ID, "/", season)] {
			return nil
		}
		_, err := a.st.db.Exec(`INSERT OR IGNORE INTO items(request_id,kind,season,seerr_user,media_id,tmdb,tvdb,requested_at) VALUES(?,?,?,?,?,?,?,?)`,
			r.ID, kind, season, r.RequestedBy.ID, r.Media.ID, r.Media.TmdbID, r.Media.TvdbID, r.CreatedAt.Unix())
		return err
	}
	for _, id := range slices.Sorted(maps.Keys(reqs)) { // oldest first
		r := reqs[id]
		if r.Status == reqDeclined {
			continue
		}
		if r.Type == "movie" {
			if err := add(r, "movie", -1); err != nil {
				return err
			}
			continue
		}
		for _, s := range r.Seasons {
			if err := add(r, "season", s.SeasonNumber); err != nil {
				return err
			}
		}
	}
	return nil
}

// closeDeleted cancels messages that haven't gone out yet for titles that were deleted meanwhile.
func (a *App) closeDeleted(reqs map[int64]seerrRequest) error {
	items, err := a.st.Items(`WHERE state='done' AND done_at>?`, now()-30*86400)
	if err != nil {
		return err
	}
	for _, i := range items {
		r, ok := reqs[i.RequestID]
		if ok && r.Media.Status != mediaDeleted {
			continue
		}
		if err := a.cancelFor(i.ID, "The title was deleted"); err != nil {
			return err
		}
		i.State = stDeleted
		if err := a.st.SaveItem(i); err != nil {
			return err
		}
	}
	return nil
}

type seriesFacts struct {
	found    *sonarrSeries
	episodes []sonarrEpisode
}

type factFinder struct {
	a       *App
	reqs    map[int64]seerrRequest
	lib     Library
	series  map[int64]*seriesFacts
	details map[int64]seerrRequest
}

func (ff *factFinder) find(ctx context.Context, it *Item, r seerrRequest) (Facts, error) {
	it.TVDB, it.SeerrUser = r.Media.TvdbID, r.RequestedBy.ID
	f := Facts{ReqStatus: r.Status, MediaStatus: r.Media.Status}
	var err error
	if it.Kind == "movie" {
		f.JellyfinID = ff.lib.Movie[fmt.Sprint("tmdb:", it.TMDB)]
		m, err := ff.a.radarr().Movie(ctx, it.TMDB)
		if err != nil {
			return f, err
		}
		if m != nil {
			it.Title = m.Title
			f.InArr, f.MovieHasFile, f.MovieMonitored, f.MovieReleased, f.MovieStatus = true, m.HasFile, m.Monitored, m.IsAvailable, m.Status
		}
	} else if f, err = ff.season(ctx, it, r, f); err != nil {
		return f, err
	}
	if it.Title == "" {
		if it.Title, err = ff.a.seerr().Title(ctx, it.Kind, it.TMDB); err != nil || it.Title == "" {
			it.Title = "Unknown title" // Seerr couldn't look it up; tried again next time
			if f.JellyfinID != "" {
				return f, fmt.Errorf("no title for a finished request: %v", err)
			}
		}
	} else if it.Title == "Unknown title" {
		if t, err := ff.a.seerr().Title(ctx, it.Kind, it.TMDB); err == nil && t != "" {
			it.Title = t
		}
	}
	return f, nil
}

func (ff *factFinder) season(ctx context.Context, it *Item, r seerrRequest, f Facts) (Facts, error) {
	f.MediaStatus = 0
	if r.Media.Status == mediaDeleted {
		f.MediaStatus = mediaDeleted
	}
	if r.Status == reqCompleted || r.Media.Status == mediaDeleted {
		d, ok := ff.details[r.ID]
		if !ok {
			var err error
			if d, err = ff.a.seerr().Request(ctx, r.ID); err != nil {
				return f, err
			}
			ff.details[r.ID] = d
		}
		for _, s := range d.Media.Seasons {
			if s.SeasonNumber == it.Season {
				f.MediaStatus = s.Status
			}
		}
	}
	sf := ff.series[it.TVDB]
	if sf == nil {
		sf = &seriesFacts{}
		if it.TVDB > 0 {
			var err error
			if sf.found, sf.episodes, err = ff.a.sonarr().Series(ctx, it.TVDB); err != nil {
				return f, err
			}
		}
		ff.series[it.TVDB] = sf
	}
	if sf.found != nil {
		it.Title, it.SeasonsInShow = sf.found.Title, 0
		for _, s := range sf.found.Seasons {
			if s.SeasonNumber > 0 {
				it.SeasonsInShow++
			}
		}
		t := time.Now()
		for _, e := range sf.episodes {
			if e.SeasonNumber != it.Season {
				continue
			}
			f.InArr = true
			f.Total++
			if e.HasFile {
				f.Have++
			}
			if e.HasFile || (e.AirDateUtc != nil && e.AirDateUtc.Before(t)) {
				f.Aired++
			}
		}
	}
	if show := showID(ff.lib, it.TVDB, sf.found, it.TMDB); show != "" {
		var err error
		if f.JellyfinID, f.JellyfinEpisodes, err = ff.a.jellyfin().Season(ctx, show, it.Season); err != nil {
			return f, err
		}
	}
	return f, nil
}

// refresh looks at one open item again, for the "Notify now" preview.
func (a *App) refresh(ctx context.Context, it Item) (Item, error) {
	r, err := a.seerr().Request(ctx, it.RequestID)
	if err != nil {
		return it, err
	}
	lib, err := a.jellyfin().Library(ctx)
	if err != nil {
		return it, err
	}
	ff := &factFinder{a: a, lib: lib, series: map[int64]*seriesFacts{}, details: map[int64]seerrRequest{it.RequestID: r}}
	f, err := ff.find(ctx, &it, r)
	if err != nil {
		return it, err
	}
	state := it.State
	it = judge(it, f, a.st.Bool("wait_full_season", false), time.Now())
	it.State = state // only the regular check moves items on
	return it, nil
}

func normID(s string) string { return strings.ToLower(strings.ReplaceAll(s, "-", "")) }

func realEmail(s string) string {
	s = strings.TrimSpace(s)
	at := strings.IndexByte(s, '@')
	if at < 1 || !strings.Contains(s[at:], ".") || strings.ContainsAny(s, " ,;<>\r\n") {
		return ""
	}
	return s
}

// syncPeople keeps the list of people in step with Jellyfin and Seerr. It never touches numbers, and
// never overwrites an email that was edited in the panel.
func (a *App) syncPeople(ctx context.Context) error {
	ju, err := a.jellyfin().Users(ctx)
	if err != nil {
		return err
	}
	su, err := a.seerr().Users(ctx)
	if err != nil {
		return err
	}
	type merged struct {
		name, jf, email string
		seerr           int64
		requests        int
		admin, hidden   bool
	}
	adminID := normID(a.st.Get("jellyfin_admin_id"))
	byJF := map[string]*merged{}
	var all []*merged
	for _, u := range ju {
		id := normID(u.ID)
		m := &merged{name: u.Name, jf: id, admin: id == adminID, hidden: u.Policy.IsDisabled}
		byJF[id] = m
		all = append(all, m)
	}
	for _, id := range slices.Sorted(maps.Keys(su)) {
		u := su[id]
		m := byJF[normID(u.JellyfinUserID)]
		if m == nil || u.JellyfinUserID == "" {
			m = &merged{name: u.Name(), hidden: u.RequestCount == 0} // no Jellyfin account and nothing requested
			all = append(all, m)
		}
		m.seerr, m.requests, m.email = u.ID, u.RequestCount, realEmail(u.Email)
	}
	for _, m := range all {
		var id int64
		var edited bool
		row := a.st.db.QueryRow(`SELECT id,email_edited FROM people WHERE (jellyfin_id IS NOT NULL AND jellyfin_id=?) OR (seerr_id IS NOT NULL AND seerr_id=?) ORDER BY jellyfin_id IS NULL LIMIT 1`, m.jf, m.seerr)
		jf, se := any(nil), any(nil)
		if m.jf != "" {
			jf = m.jf
		}
		if m.seerr != 0 {
			se = m.seerr
		}
		if row.Scan(&id, &edited) != nil {
			if _, err := a.st.db.Exec(`INSERT INTO people(name,seerr_id,jellyfin_id,email,is_admin,hidden,requests) VALUES(?,?,?,?,?,?,?)`,
				m.name, se, jf, m.email, m.admin, m.hidden, m.requests); err != nil {
				return fmt.Errorf("save a person: %w", err)
			}
			continue
		}
		if se != nil { // the same person may have had a Seerr-only row before
			if _, err := a.st.db.Exec(`UPDATE people SET seerr_id=NULL WHERE seerr_id=? AND id<>?`, se, id); err != nil {
				return fmt.Errorf("update a person: %w", err)
			}
		}
		if _, err := a.st.db.Exec(`UPDATE people SET name=?,seerr_id=?,jellyfin_id=?,is_admin=?,requests=?,email=CASE WHEN email_edited=1 THEN email ELSE ? END WHERE id=?`,
			m.name, se, jf, m.admin, m.requests, m.email, id); err != nil {
			return fmt.Errorf("update a person: %w", err)
		}
	}
	return nil
}

package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"
)

// The admin can tell anybody about a movie by hand, also people who never requested it. The movies come from Radarr.

// film is one movie in Radarr. Without a Jellyfin id there is nothing to open yet, so nobody can be told about it.
type film struct {
	TMDB, Added int64
	Name        string // as in a message
	Label       string // with the year, for the panel
	JellyfinID  string
	Why         string // why it can't be watched yet
}

// films lists what is in Radarr: first what can be watched, newest first, then the rest by name.
func (a *App) films(ctx context.Context) (ready, later []film, err error) {
	lib, err := a.jellyfin().Library(ctx)
	if err != nil {
		return nil, nil, err
	}
	var l []shelfMovie
	if err := a.radarr().get(ctx, "/movie", &l); err != nil {
		return nil, nil, err
	}
	for _, m := range l {
		f := film{TMDB: m.TmdbID, Name: m.Title, Label: m.Title, JellyfinID: lib.Movie[fmt.Sprint("tmdb:", m.TmdbID)]}
		if m.Year > 0 {
			f.Label += fmt.Sprintf(" (%d)", m.Year)
		}
		if !m.File.DateAdded.IsZero() {
			f.Added = m.File.DateAdded.Unix()
		}
		switch {
		case f.JellyfinID != "":
			ready = append(ready, f)
			continue
		case m.HasFile:
			f.Why = "downloaded, waiting for Jellyfin to pick it up"
		default:
			f.Why = "not downloaded yet"
		}
		later = append(later, f)
	}
	slices.SortFunc(ready, func(x, y film) int { return cmp.Or(cmp.Compare(y.Added, x.Added), cmp.Compare(x.Label, y.Label)) })
	slices.SortFunc(later, func(x, y film) int { return cmp.Compare(strings.ToLower(x.Label), strings.ToLower(y.Label)) })
	return ready, later, nil
}

func (a *App) film(ctx context.Context, tmdb int64) (film, error) {
	ready, later, err := a.films(ctx)
	if err != nil {
		return film{}, err
	}
	for _, f := range append(ready, later...) {
		if f.TMDB == tmdb && f.Why != "" {
			return f, fmt.Errorf("%s can't be watched yet: %s", f.Name, f.Why)
		} else if f.TMDB == tmdb {
			return f, nil
		}
	}
	return film{}, errors.New("that movie isn't in Radarr any more")
}

var errSentAlready = errors.New("that was already sent")

func (f film) ref() string { return fmt.Sprint("movie:", f.TMDB) }

// told says when each number or email last got a message about this movie, by hand or by itself.
func (a *App) told(ctx context.Context, f film) (map[string]int64, error) {
	rows, err := a.st.db.QueryContext(ctx, `SELECT address,max(created) FROM outbox o WHERE kind IN ('ready','manual') AND test=0 AND status NOT IN ('failed','cancelled','held')
		AND (item_ids=?1 OR EXISTS(SELECT 1 FROM items i WHERE i.kind='movie' AND i.tmdb=?2 AND o.item_ids LIKE '%,'||i.id||',%')) GROUP BY address`, ","+f.ref()+",", f.TMDB)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]int64{}
	for rows.Next() {
		var addr string
		var at int64
		if err := rows.Scan(&addr, &at); err != nil {
			return nil, err
		}
		m[addr] = at
	}
	return m, rows.Err()
}

// tellAbout sends the text to every ticked number. The same form sent twice counts once.
func (a *App) tellAbout(ctx context.Context, f film, text, form string, keys map[string]bool) (names []string, err error) {
	if text == "" || len(text) > 3000 {
		return nil, errors.New("the message is empty or too long")
	}
	if form == "" || len(form) > 40 {
		return nil, errors.New("open the page again, then send")
	}
	all, err := a.askable(ctx, Vote{})
	if err != nil {
		return nil, err
	}
	to, _ := onlyTicked(all, keys)
	if len(to) == 0 {
		return nil, errors.New("tick at least one number")
	}
	admin, _ := a.st.Admin()
	err = a.st.tx(ctx, func(tx *sql.Tx) error {
		count := func() (n int, err error) { err = tx.QueryRow(`SELECT count(*) FROM outbox`).Scan(&n); return }
		for _, p := range to {
			before, err := count()
			if err != nil {
				return err
			}
			if err := a.post(tx, admin, p, note{Kind: "manual", Subject: f.Name + " is ready", Body: text, Ref: f.ref(), Dedupe: "tell," + f.ref() + "," + form}); err != nil {
				return err
			}
			after, err := count()
			if err != nil {
				return err
			}
			if after > before {
				names = append(names, p.Name+", "+targets(p))
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, errSentAlready
	}
	log.Printf("told %d people about a movie by hand", len(names))
	a.nudge()
	return names, nil
}

// ---- The panel ----

func (p *Panel) movies(w http.ResponseWriter, r *http.Request) {
	c, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	ready, later, err := p.a.films(c)
	if err != nil {
		p.bad("couldn't get the movies just now: %v", err)
	}
	p.show(w, "movies", "Tell people about a movie", map[string]any{"Ready": ready, "Later": later, "Failed": err != nil})
}

func (p *Panel) getFilm(w http.ResponseWriter, r *http.Request) (film, bool) {
	c, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	f, err := p.a.film(c, id(r))
	if err != nil {
		p.bad("%v", err)
		back(w, r, "/movies")
	}
	return f, err == nil
}

func (p *Panel) movie(w http.ResponseWriter, r *http.Request) {
	f, ok := p.getFilm(w, r)
	if !ok {
		return
	}
	link, err := p.a.st.Link(p.a.cfg.PublicURL, f.JellyfinID, f.Name)
	if err != nil {
		p.bad("%v", err)
		back(w, r, "/movies")
		return
	}
	_, text := announceText(p.a.text, Announcement{Items: []Item{{Kind: "movie", Title: f.Name}}}, link)
	p.whoToTell(w, r, f, text, randomCode(12), nil)
}

func (p *Panel) whoToTell(w http.ResponseWriter, r *http.Request, f film, text, form string, on map[string]bool) {
	people, err := p.a.askable(r.Context(), Vote{})
	if err != nil {
		p.bad("%v", err)
	}
	told, err := p.a.told(r.Context(), f)
	if err != nil {
		p.bad("%v", err)
	}
	soon := map[int64]bool{} // requested it, and the next check is going to tell them
	open, _ := p.a.st.Items(`WHERE state='open' AND kind='movie' AND tmdb=?`, f.TMDB)
	for _, it := range open {
		to, _ := p.a.recipients(it)
		for _, x := range to {
			soon[x.ID] = true
		}
	}
	c, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	var title Title
	sh, err := p.a.shelf(c, false)
	if err != nil {
		log.Printf("nobody's plays for the movie page: %v", err)
	} else {
		title, _ = sh.find(f.ref())
	}
	type who struct {
		Person
		Key, Why, Targets string
		On                bool
	}
	var l []who
	for _, x := range people {
		var why []string
		if s := cares(title, x.ID); s != "" {
			why = append(why, s)
		}
		addr := x.Email
		if len(x.Numbers) > 0 {
			addr = x.Numbers[0].Phone
		}
		if at := told[addr]; at > 0 {
			why = append(why, "got a message about it "+ago(at))
		}
		if soon[x.ID] {
			why = append(why, "gets a message by itself at the next check")
		}
		l = append(l, who{x, askKey(x), strings.Join(why, " · "), targets(x), on[askKey(x)]})
	}
	missing := 0
	all, _ := p.a.st.People(`WHERE hidden=0`)
	for _, x := range all {
		if !canReach(x) {
			missing++
		}
	}
	p.show(w, "movie", f.Label, map[string]any{"Movie": f, "People": l, "Text": text, "Form": form, "Missing": missing, "NoPlays": sh == nil, "TestOn": p.a.st.Bool("test_mode", true)})
}

func (p *Panel) tellMovie(w http.ResponseWriter, r *http.Request) {
	f, ok := p.getFilm(w, r) // it may have been deleted since the page was opened
	if !ok {
		return
	}
	keys := ticked(r)
	text := strings.TrimSpace(strings.ReplaceAll(r.FormValue("text"), "\r\n", "\n"))
	names, err := p.a.tellAbout(r.Context(), f, text, r.FormValue("form"), keys)
	if errors.Is(err, errSentAlready) { // pressed twice
		p.say("%v", err)
		back(w, r, "/movies")
		return
	}
	if err != nil { // keep what was typed and ticked
		p.bad("%v", err)
		p.whoToTell(w, r, f, text, randomCode(12), keys)
		return
	}
	if p.a.st.Bool("test_mode", true) {
		p.say("test mode is on, so the message about %s goes to you instead", f.Name)
	} else {
		p.say("the message about %s is on its way to %s", f.Name, strings.Join(names, "; "))
	}
	back(w, r, "/movies")
}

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

// The admin can tell anybody about a movie by hand, also people who never requested it. If it isn't here yet, the message
// waits for it (later.go).

// film is one movie people can be told about.
type film struct {
	TMDB, Added int64
	Name        string // as in a message
	Label       string // with the year, for the panel
	JellyfinID  string
	Why         string // why it can't be watched yet
	Who         string // who requested it, if it isn't here yet
	Off         bool   // Radarr isn't looking for it
	by, asked   int64  // the same as a Seerr user, and when
}

// Here says whether it can be watched. Only then there is a link to it.
func (f film) Here() bool { return f.JellyfinID != "" }

// films lists what can be watched, newest first, and what isn't here yet: first what somebody requested, then what Radarr is
// looking for, then the rest.
func (a *App) films(ctx context.Context) (ready, later []film, err error) {
	lib, err := a.jellyfin().Library(ctx)
	if err != nil {
		return nil, nil, err
	}
	var l []shelfMovie
	if err := a.radarr().get(ctx, "/movie", &l); err != nil {
		return nil, nil, err
	}
	open, err := a.st.Items(`WHERE state='open' AND kind='movie' ORDER BY requested_at`)
	if err != nil {
		return nil, nil, err
	}
	saved, err := waits(ctx, a.st.db, "")
	if err != nil {
		return nil, nil, err
	}
	asked, seen := map[int64]Item{}, map[int64]bool{}
	for _, it := range open {
		asked[it.TMDB] = it
	}
	add := func(f film) {
		if seen[f.TMDB] {
			return
		}
		seen[f.TMDB] = true
		if f.JellyfinID = lib.Movie[fmt.Sprint("tmdb:", f.TMDB)]; f.Here() {
			f.Why, f.Off = "", false
			ready = append(ready, f)
			return
		}
		f.by, f.asked = asked[f.TMDB].SeerrUser, asked[f.TMDB].RequestedAt
		later = append(later, f)
	}
	for _, m := range l {
		f := film{TMDB: m.TmdbID, Name: m.Title, Label: m.Title, Off: !m.Monitored && !m.HasFile}
		f.Why = judgeMovie(Item{}, Facts{InArr: true, MovieHasFile: m.HasFile, MovieReleased: m.IsAvailable || f.Off, MovieMonitored: m.Monitored}).Reason
		if m.Year > 0 {
			f.Label += fmt.Sprintf(" (%d)", m.Year)
		}
		if !m.File.DateAdded.IsZero() {
			f.Added = m.File.DateAdded.Unix()
		}
		add(f)
	}
	for _, it := range open { // not approved yet, or lost on the way to Radarr
		add(film{TMDB: it.TMDB, Name: it.Title, Label: it.Title, Why: it.Reason})
	}
	for _, x := range saved {
		add(film{TMDB: x.TMDB, Name: x.Name, Label: x.Name, Why: "Not in Radarr any more", Off: true})
	}
	name := func(x, y film) int { return cmp.Compare(strings.ToLower(x.Label), strings.ToLower(y.Label)) }
	slices.SortFunc(ready, func(x, y film) int { return cmp.Or(cmp.Compare(y.Added, x.Added), name(x, y)) })
	slices.SortFunc(later, func(x, y film) int {
		if x.Off != y.Off && x.asked == y.asked {
			return map[bool]int{true: 1, false: -1}[x.Off]
		}
		return cmp.Or(cmp.Compare(y.asked, x.asked), name(x, y))
	})
	return ready, later, nil
}

func (a *App) film(ctx context.Context, tmdb int64) (film, error) {
	ready, later, err := a.films(ctx)
	if err != nil {
		return film{}, err
	}
	for _, f := range append(ready, later...) {
		if f.TMDB == tmdb {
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
	saved, err1 := waits(c, p.a.st.db, "")
	lines, err2 := p.a.askable(c, Vote{})
	if e := errors.Join(err1, err2); e != nil {
		p.bad("%v", e)
	}
	type row struct {
		film
		To string
	}
	var waiting []row
	mine := map[int64][]wait{}
	for _, x := range saved {
		if mine[x.TMDB] == nil {
			waiting = append(waiting, row{film: film{TMDB: x.TMDB, Name: x.Name, Label: x.Name}})
		}
		mine[x.TMDB] = append(mine[x.TMDB], x)
	}
	for n := range waiting {
		x := &waiting[n]
		x.To = whoText(whoWaits(mine[x.TMDB], lines))
		if i := slices.IndexFunc(later, func(f film) bool { return f.TMDB == x.TMDB }); i >= 0 {
			x.film = later[i]
		} else if i := slices.IndexFunc(ready, func(f film) bool { return f.TMDB == x.TMDB }); i >= 0 {
			x.film = ready[i]
			x.Why = "It's here, the message goes out at the next check"
		}
	}
	later = slices.DeleteFunc(later, func(f film) bool { return mine[f.TMDB] != nil })
	names := p.names()
	for i := range later {
		later[i].Who = names[later[i].by]
	}
	n := 0 // the newest requests can be seen without opening the list
	for n < min(3, len(later)) && later[n].asked > 0 {
		n++
	}
	p.show(w, "movies", "Tell people about a movie", map[string]any{"Ready": ready, "Asked": later[:n], "Later": later[n:], "Waiting": waiting, "Failed": err != nil})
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
	link, on := "{link}", map[string]bool{} // without a movie there is no link yet, it is put in later
	if f.Here() {
		var err error
		if link, err = p.a.st.Link(p.a.cfg.PublicURL, f.JellyfinID, f.Name); err != nil {
			p.bad("%v", err)
			back(w, r, "/movies")
			return
		}
	}
	_, text := announceText(p.a.text, Announcement{Items: []Item{{Kind: "movie", Title: f.Name}}}, link)
	if !f.Here() {
		saved, _ := waits(r.Context(), p.a.st.db, `WHERE w.tmdb=?`, f.TMDB)
		lines, _ := p.a.askable(r.Context(), Vote{})
		for _, x := range saved {
			text = x.Text
			for _, l := range lines {
				on[askKey(l)] = on[askKey(l)] || x.is(l)
			}
		}
	}
	p.whoToTell(w, r, f, text, randomCode(12), on)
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
	soon := map[int64]string{} // gets a message without being ticked, and why
	open, _ := p.a.st.Items(`WHERE state='open' AND kind='movie' AND tmdb=?`, f.TMDB)
	for _, it := range open {
		to, _ := p.a.recipients(it)
		for _, x := range to {
			if x.SeerrID.Valid && x.SeerrID.Int64 == it.SeerrUser {
				soon[x.ID] = "requested it"
			} else if soon[x.ID] == "" {
				soon[x.ID] = "added on the request's page"
			}
		}
	}
	saved, err := waits(r.Context(), p.a.st.db, `WHERE w.tmdb=?`, f.TMDB)
	if err != nil {
		p.bad("%v", err)
	}
	c, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	var title Title
	noPlays := false
	if f.Here() {
		if sh, err := p.a.shelf(c, false); err != nil {
			log.Printf("nobody's plays for the movie page: %v", err)
			noPlays = true
		} else {
			title, _ = sh.find(f.ref())
		}
	}
	type who struct {
		Person
		Key, Why, Targets string
		On, Fixed         bool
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
		if !f.Here() && soon[x.ID] != "" {
			why = append(why, soon[x.ID]+", so a message comes anyway")
		} else if soon[x.ID] != "" || f.Here() && slices.ContainsFunc(saved, func(y wait) bool { return y.is(x) }) {
			why = append(why, "gets a message by itself at the next check")
		}
		l = append(l, who{x, askKey(x), strings.Join(why, " · "), targets(x), on[askKey(x)], !f.Here() && soon[x.ID] != ""})
	}
	missing := 0
	all, _ := p.a.st.People(`WHERE hidden=0`)
	for _, x := range all {
		if !canReach(x) {
			missing++
		}
	}
	p.show(w, "movie", f.Label, map[string]any{"Movie": f, "People": l, "Text": text, "Form": form, "Missing": missing, "NoPlays": noPlays, "TestOn": p.a.st.Bool("test_mode", true),
		"Later": !f.Here(), "Saved": len(saved) > 0})
}

func (p *Panel) tellMovie(w http.ResponseWriter, r *http.Request) {
	f, ok := p.getFilm(w, r) // it may have been deleted since the page was opened
	if !ok {
		return
	}
	text := strings.TrimSpace(strings.ReplaceAll(r.FormValue("text"), "\r\n", "\n"))
	if r.FormValue("later") != "" {
		p.tellLater(w, r, f, text)
		return
	}
	if !f.Here() { // the link in the text wouldn't lead anywhere
		p.bad("%s can't be watched right now, so nothing was sent. You can save a message for when it's here", f.Name)
		back(w, r, fmt.Sprint("/movies/", f.TMDB))
		return
	}
	keys := ticked(r)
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

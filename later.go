package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
)

// A movie that isn't here yet: the admin ticks who should hear about it, and the message goes out by itself, once, as
// soon as the movie can be watched in Jellyfin. It makes no difference whether anybody requested it.

// wait is one ticked number. Number 0 is somebody without one, who gets it by email.
type wait struct {
	TMDB, Person, Number, Created int64
	Name, Text, Who               string // the movie, the message, and the person's name
}

// is says whether this is the line of one number, as askable gives them.
func (x wait) is(p Person) bool {
	return x.Person == p.ID && (x.Number == 0 || len(p.Numbers) > 0 && p.Numbers[0].ID == x.Number)
}

type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func waits(ctx context.Context, q querier, where string, args ...any) ([]wait, error) {
	rows, err := q.QueryContext(ctx, `SELECT w.tmdb,w.person_id,w.number_id,w.created,w.name,w.text,p.name FROM waits w JOIN people p ON p.id=w.person_id `+where+`
		ORDER BY w.created DESC, w.tmdb, p.name COLLATE NOCASE, w.number_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []wait
	for rows.Next() {
		var x wait
		if err := rows.Scan(&x.TMDB, &x.Person, &x.Number, &x.Created, &x.Name, &x.Text, &x.Who); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// whoWaits puts the ticked numbers back together, one entry per person. Somebody who can't be reached any more, for
// example after STOP, is still listed, without a number.
func whoWaits(l []wait, lines []Person) []Person {
	keys := map[string]bool{}
	var lost []Person
	for _, x := range l {
		found := false
		for _, p := range lines {
			if x.is(p) {
				keys[askKey(p)], found = true, true
			}
		}
		if !found {
			lost = append(lost, Person{ID: x.Person, Name: x.Who, EmailMode: "off"})
		}
	}
	out, _ := onlyTicked(lines, keys)
	for _, p := range lost {
		if !slices.ContainsFunc(out, func(q Person) bool { return q.ID == p.ID }) {
			out = append(out, p)
		}
	}
	return out
}

func whoText(to []Person) string {
	var l []string
	for _, p := range to {
		if canReach(p) {
			l = append(l, p.Name+", "+targets(p))
		} else {
			l = append(l, p.Name+", who can't be reached any more")
		}
	}
	return strings.Join(l, "; ")
}

// waitFor saves who hears about a movie once it is here: exactly the ticked numbers, nobody else.
func (a *App) waitFor(ctx context.Context, f film, text string, keys map[string]bool) ([]Person, error) {
	if len(text) > 3000 {
		return nil, errors.New("the message is too long")
	}
	if err := checkText("text_movie", text); err != nil {
		return nil, err
	}
	all, err := a.askable(ctx, Vote{})
	if err != nil {
		return nil, err
	}
	to, _ := onlyTicked(all, keys)
	if len(to) == 0 {
		return nil, errors.New("tick at least one number")
	}
	return to, a.st.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM waits WHERE tmdb=?`, f.TMDB); err != nil {
			return err
		}
		at := now()
		add := func(person, number int64) error {
			_, err := tx.Exec(`INSERT INTO waits(tmdb,person_id,number_id,name,text,created) VALUES(?,?,?,?,?,?)`, f.TMDB, person, number, f.Name, text, at)
			return err
		}
		for _, p := range to {
			if len(p.Numbers) == 0 {
				if err := add(p.ID, 0); err != nil {
					return err
				}
			}
			for _, n := range p.Numbers {
				if err := add(p.ID, n.ID); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (a *App) forgetWaits(ctx context.Context, tmdb int64) error {
	_, err := a.st.db.ExecContext(ctx, `DELETE FROM waits WHERE tmdb=?`, tmdb)
	return err
}

// tellWaiting sends the saved messages about movies that can be watched now.
func (a *App) tellWaiting(ctx context.Context, lib Library) error {
	l, err := waits(ctx, a.st.db, "")
	if err != nil || len(l) == 0 {
		return err
	}
	lines, err := a.askable(ctx, Vote{})
	if err != nil {
		return err
	}
	seen := map[int64]bool{}
	for _, x := range l {
		id := lib.Movie[fmt.Sprint("tmdb:", x.TMDB)]
		if id == "" || seen[x.TMDB] {
			continue
		}
		seen[x.TMDB] = true
		if err := a.itIsHere(ctx, x, id, lines); err != nil {
			return err
		}
	}
	return nil
}

// itIsHere queues the messages about one movie and forgets who was waiting for it in one step, so nobody hears twice or never.
func (a *App) itIsHere(ctx context.Context, x wait, jellyfinID string, lines []Person) error {
	link, err := a.st.Link(a.cfg.PublicURL, jellyfinID, x.Name)
	if err != nil {
		return err
	}
	admin, _ := a.st.Admin()
	var to []Person
	err = a.st.tx(ctx, func(tx *sql.Tx) error {
		l, err := waits(ctx, tx, `WHERE w.tmdb=?`, x.TMDB) // read again, it may have been changed in the panel just now
		if err != nil {
			return err
		}
		var left []wait
		for _, y := range l {
			if had, err := heard(ctx, tx, y); err != nil {
				return err
			} else if !had {
				left = append(left, y)
			}
		}
		to = whoWaits(left, lines)
		for _, p := range to {
			n := note{Kind: "manual", Subject: x.Name + " is ready", Body: fill(left[0].Text, map[string]string{"title": x.Name, "link": link}),
				Ref: fmt.Sprint("movie:", x.TMDB), Dedupe: fmt.Sprintf("later,%d,%d", x.TMDB, left[0].Created)}
			if err := a.post(tx, admin, p, n); err != nil {
				return err
			}
		}
		_, err = tx.Exec(`DELETE FROM waits WHERE tmdb=?`, x.TMDB)
		return err
	})
	if err != nil {
		return err
	}
	log.Printf("a movie is here that %d people were to hear about", len(to))
	a.nudge()
	return nil
}

// heard says whether this number got a message about the movie since it was ticked, or in the last hour: because the
// person requested the movie too, or the admin was quicker.
func heard(ctx context.Context, q querier, x wait) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM outbox o WHERE kind IN ('ready','manual') AND status NOT IN ('failed','cancelled') AND created>=?1
		AND (test=0 AND person_id=?2 AND (?3=0 OR number_id=?3) OR test=1 AND intended=?4)
		AND (item_ids=?5 OR EXISTS(SELECT 1 FROM items i WHERE i.kind='movie' AND i.tmdb=?6 AND o.item_ids LIKE '%,'||i.id||',%'))`,
		min(x.Created, now()-3600), x.Person, x.Number, x.Who, fmt.Sprint(",movie:", x.TMDB, ","), x.TMDB).Scan(&n)
	return n > 0, err
}

// ---- The panel ----

// tellLater saves the form of a movie that wasn't here when the page was opened.
func (p *Panel) tellLater(w http.ResponseWriter, r *http.Request, f film, text string) {
	keys := ticked(r)
	if len(keys) == 0 { // everybody unticked: the same as Cancel
		if l, err := waits(r.Context(), p.a.st.db, `WHERE w.tmdb=?`, f.TMDB); err == nil && len(l) > 0 {
			p.cancelWait(w, r)
			return
		}
	}
	to, err := p.a.waitFor(r.Context(), f, text, keys)
	if err != nil { // keep what was typed and ticked
		p.bad("%v", err)
		p.whoToTell(w, r, f, text, randomCode(12), keys)
		return
	}
	if !f.Here() {
		p.say("as soon as %s can be watched, the message goes to %s", f.Name, whoText(to))
	} else if err := p.a.tellWaiting(r.Context(), Library{Movie: map[string]string{fmt.Sprint("tmdb:", f.TMDB): f.JellyfinID}}); err != nil {
		p.bad("%s is here already. The message goes out at the next check: %v", f.Name, err)
	} else {
		p.say("%s is here already, so the message goes out now", f.Name)
	}
	if p.a.st.Bool("test_mode", true) {
		p.say("test mode is on. As long as it is, that message goes to you instead")
	}
	back(w, r, "/movies")
}

func (p *Panel) cancelWait(w http.ResponseWriter, r *http.Request) {
	if err := p.a.forgetWaits(r.Context(), id(r)); err != nil {
		p.bad("%v", err)
	} else {
		p.say("cancelled, nobody waits for that movie any more")
	}
	back(w, r, "/movies")
}

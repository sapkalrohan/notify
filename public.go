package main

import (
	"bytes"
	"context"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

var publicPages = template.Must(template.New("").Funcs(template.FuncMap{"gb": gb, "day": day, "ago": ago, "date": func(t int64) string { return time.Unix(t, 0).Format("2 Jan") }}).ParseFS(webFiles, "web/ballot.html", "web/visitors.html"))

// publicHandler is everything the public address can do. It knows nothing about the panel.
func (a *App) publicHandler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	m.HandleFunc("GET /t/{code}", func(w http.ResponseWriter, r *http.Request) {
		var id string
		if a.st.db.QueryRow(`SELECT jellyfin_id FROM links WHERE code=?`, r.PathValue("code")).Scan(&id) != nil {
			nothing(w)
			return
		}
		q := "id=" + url.QueryEscape(id)
		if s := a.st.Get("jellyfin_server"); s != "" {
			q += "&serverId=" + url.QueryEscape(s)
		}
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, a.cfg.WatchURL+"/web/#/details?"+q, http.StatusFound)
	})
	m.HandleFunc("GET /v/{code}", a.ballot)
	guard := http.NewCrossOriginProtection()
	post := func(path string, f http.HandlerFunc) { m.Handle("POST "+path, guard.Handler(f)) }
	post("/v/{code}", a.answer)
	// The next two are also reached as /votes on Jellyfin's own address, everything else only on this address.
	m.HandleFunc("GET /votes", a.atTheDoor)
	post("/votes", a.passOn)
	m.HandleFunc("GET /in/{code}", a.comeIn)
	m.HandleFunc("GET /login", a.signInPage)
	post("/login", a.signInHere)
	post("/logout", a.signOut)
	m.HandleFunc("GET /{$}", a.in(a.allVotes))
	m.HandleFunc("GET /new", a.in(a.pickHere))
	m.HandleFunc("GET /check", a.in(a.checkHere))
	post("/start", a.in(a.startHere))
	post("/answer", a.in(a.answerHere))
	post("/stop", a.in(a.stopOwn))
	m.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { nothing(w) })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Robots-Tag", "noindex, nofollow")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", policy("", "form-action 'self'; img-src "+a.cfg.WatchURL))
		if strings.EqualFold("https://"+r.Host, a.cfg.VoteURL) { // browsers then stay with https. Not on Jellyfin's address, that isn't ours
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		if to := a.withHTTPS(r); to != "" {
			h.Set("Cache-Control", "no-store")
			http.Redirect(w, r, to, http.StatusPermanentRedirect)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		m.ServeHTTP(w, r)
	})
}

// withHTTPS is where to send somebody who came without https, so that no password and no private link travels
// unprotected. Empty: they can stay. Whatever stands in front of this app says how they came.
func (a *App) withHTTPS(r *http.Request) string {
	plain := r.Header.Get("X-Forwarded-Proto") == "http"
	if v := r.Header.Get("Cf-Visitor"); v != "" { // Cloudflare knows it, a proxy behind it only knows its own hop
		plain = strings.Contains(v, `"scheme":"http"`)
	}
	for _, base := range []string{a.cfg.VoteURL, a.cfg.PublicURL} {
		if plain && strings.EqualFold("https://"+r.Host, base) {
			return base + r.URL.RequestURI()
		}
	}
	return ""
}

func nothing(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(`<!doctype html><meta name=viewport content="width=device-width"><title>Sapkalflix</title><body style="background:#101418;color:#e6ebf0;font:18px/1.5 system-ui,sans-serif;text-align:center;padding:20vh 20px">This link doesn't work any more.`))
}

// ballot shows one number's own vote page. Opening it never counts as an answer, because link previews
// and mail scanners open links too.
func (a *App) ballot(w http.ResponseWriter, r *http.Request) {
	c, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	l, err := a.votes(c, `WHERE id=(SELECT vote_id FROM ballots WHERE code=?)`, r.PathValue("code"))
	if err != nil || len(l) == 0 {
		nothing(w)
		return
	}
	v := l[0]
	type row struct {
		VoteTitle
		Said, Keep    bool
		Poster, Tally string
		Reason, Seen  string // why they are asked, when anybody last watched it
		Mine          bool   // they requested it
	}
	d := struct {
		Vote
		Who            string
		Rows           []row
		Answered, Days int
		One            bool
		Said, Asked    int
		Boss, All      string
	}{Vote: v, One: a.voteRule() == "one", Days: a.keepDays(), Said: v.AnsweredCount(), Asked: len(v.Ballots), Boss: a.boss(), All: a.cfg.VoteURL}
	for _, b := range v.Ballots {
		if b.Code != r.PathValue("code") {
			continue
		}
		d.Who = b.Who
		wanted, _ := a.requestedBy(b.PersonID)
		for _, t := range v.Titles {
			keep, said := b.Choices[t.ID]
			if !b.About[t.ID] && !said { // it is in the vote, but nothing to do with them
				continue
			}
			x := row{VoteTitle: t, Said: said, Keep: keep, Tally: tally(t), Mine: wanted[t.Key]}
			x.Poster = a.poster(t.JellyfinID)
			if x.Reason = t.Cares[b.PersonID]; x.Reason == "" && x.Mine {
				x.Reason = "requested it"
			}
			if t.LastWatched == 0 {
				x.Seen = "nobody has watched it"
			} else if !strings.Contains(x.Reason, "watched it") {
				x.Seen = "last watched " + ago(t.LastWatched)
			}
			if said {
				d.Answered++
			}
			d.Rows = append(d.Rows, x)
		}
		sort.SliceStable(d.Rows, func(x, y int) bool { return d.Rows[x].Mine && !d.Rows[y].Mine })
	}
	var b bytes.Buffer
	if err := publicPages.ExecuteTemplate(&b, "ballot", d); err != nil {
		log.Printf("vote page: %v", err)
		http.Error(w, "This page couldn't be shown.", 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b.Bytes())
}

func (a *App) answer(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	title, _ := strconv.ParseInt(r.FormValue("title"), 10, 64)
	to := "/v/" + url.PathEscape(code)
	if c := r.FormValue("choice"); c == "keep" || c == "go" {
		if err := a.choose(r.Context(), code, title, c == "keep"); err == nil {
			to += "#t" + strconv.FormatInt(title, 10)
		}
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The vote pages for everybody, on the public address. People see what takes up space, start a delete vote
// and answer running ones. They never see who watched, asked for or answered something. Nothing here can
// delete anything, and a sign-in here never opens the panel: it has its own table and its own cookie.

const (
	visitorCookie = "__Host-votes"
	visitorDays   = 180
	maxTitles     = 5  // in one vote started here
	hintDays      = 90 // for "2 others watched this"
	resultDays    = 30
)

// ---- Getting in ----

// Door keeps what is only needed for a moment: codes that pass somebody on from Jellyfin's address to this
// one, and wrong tries.
type Door struct {
	mu      sync.Mutex
	tickets map[string]ticket
	fails   map[string][]time.Time
}

type ticket struct {
	person int64
	until  time.Time
}

func (d *Door) ticket(person int64) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.tickets == nil {
		d.tickets = map[string]ticket{}
	}
	for k, t := range d.tickets {
		if time.Now().After(t.until) {
			delete(d.tickets, k)
		}
	}
	c := randomCode(32)
	d.tickets[c] = ticket{person, time.Now().Add(time.Minute)}
	return c
}

func (d *Door) use(code string) (int64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	t, ok := d.tickets[code]
	delete(d.tickets, code)
	return t.person, ok && time.Now().Before(t.until)
}

const failWindow = 15 * time.Minute

func (d *Door) failed(keys ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fails == nil || len(d.fails) > 5000 {
		d.fails = map[string][]time.Time{}
	}
	for _, k := range keys {
		d.fails[k] = append(d.fails[k], time.Now())
	}
}

func (d *Door) blocked(key string, most int) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	var l []time.Time
	for _, t := range d.fails[key] {
		if time.Since(t) < failWindow {
			l = append(l, t)
		}
	}
	if len(l) == 0 {
		delete(d.fails, key)
	} else {
		d.fails[key] = l
	}
	return len(l) >= most
}

func from(r *http.Request) string { // everything comes through Cloudflare, which names the visitor
	if ip := net.ParseIP(r.Header.Get("Cf-Connecting-Ip")); ip != nil {
		return "ip " + ip.String()
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return "ip " + host
}

func policy(script, more string) string {
	s := "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'; " + more
	if script != "" {
		h := sha256.Sum256([]byte(script))
		s += "; script-src 'sha256-" + base64.StdEncoding.EncodeToString(h[:]) + "'"
	}
	return s
}

func (a *App) page(w http.ResponseWriter, code int, name string, data any) {
	var b bytes.Buffer
	if err := publicPages.ExecuteTemplate(&b, name, data); err != nil {
		log.Printf("page %s: %v", name, err)
		http.Error(w, "This page couldn't be shown.", 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write(b.Bytes())
}

// doorScript runs on Jellyfin's own address, where the browser keeps the sign-in. It shows that to this app
// once and gets a code back that works once.
const doorScript = `(async function () {
  var vote = document.body.dataset.vote, l = [];
  try {
    l = (JSON.parse(localStorage.getItem('jellyfin_credentials') || '{}').Servers || []).filter(function (s) { return s.AccessToken && s.UserId; });
    l.sort(function (a, b) { return (b.DateLastAccessed || 0) - (a.DateLastAccessed || 0); });
    for (var i = 0; i < l.length && i < 3; i++) {
      var r = await fetch('/votes', { method: 'POST', body: l[i].AccessToken, credentials: 'omit', cache: 'no-store' });
      if (r.ok) { location.replace(vote + '/in/' + (await r.json()).code); return; }
    }
  } catch (e) {}
  location.replace(vote + '/login');
})();`

// atTheDoor is the page behind "Votes" in Jellyfin's menu. It only passes people on.
func (a *App) atTheDoor(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Security-Policy", policy(doorScript, "connect-src 'self'; form-action 'none'"))
	a.page(w, 200, "v-door", map[string]any{"Vote": a.cfg.VoteURL, "Script": template.JS(doorScript)})
}

var tokenShape = regexp.MustCompile(`^[0-9A-Za-z]{16,128}$`)

// passOn asks Jellyfin who a sign-in belongs to. The sign-in is not kept.
func (a *App) passOn(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	tok := string(b)
	if !tokenShape.MatchString(tok) || a.door.blocked(from(r), 12) {
		http.Error(w, "no", http.StatusForbidden)
		return
	}
	id, err := a.jellyfin().Who(r.Context(), tok)
	if err != nil {
		var he httpError
		if errors.As(err, &he) && he.Code < 500 {
			a.door.failed(from(r))
		}
		http.Error(w, "no", http.StatusForbidden)
		return
	}
	p, ok := a.member(id)
	if !ok {
		http.Error(w, "no", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]string{"code": a.door.ticket(p.ID)})
}

// member finds the person behind a Jellyfin account.
func (a *App) member(jellyfin string) (Person, bool) {
	if jellyfin == "" {
		return Person{}, false
	}
	l, err := a.st.People(`WHERE jellyfin_id=? AND hidden=0`, jellyfin)
	if err != nil || len(l) == 0 {
		return Person{}, false
	}
	return l[0], true
}

func (a *App) comeIn(w http.ResponseWriter, r *http.Request) {
	id, ok := a.door.use(r.PathValue("code"))
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	a.remember(w, r, id)
}

func (a *App) remember(w http.ResponseWriter, r *http.Request, person int64) {
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	tok := base64.RawURLEncoding.EncodeToString(raw)
	exp := time.Now().AddDate(0, 0, visitorDays)
	_, _ = a.st.db.Exec(`DELETE FROM visitors WHERE expires<?`, now())
	if _, err := a.st.db.Exec(`INSERT INTO visitors(hash,person_id,expires) VALUES(?,?,?)`, hashToken(tok), person, exp.Unix()); err != nil {
		http.Error(w, "Couldn't save the sign-in.", 500)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: visitorCookie, Value: tok, Path: "/", Expires: exp, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/?in=1", http.StatusSeeOther)
}

func (a *App) visitor(r *http.Request) (Person, bool) {
	c, err := r.Cookie(visitorCookie)
	if err != nil {
		return Person{}, false
	}
	l, err := a.st.People(`WHERE hidden=0 AND jellyfin_id IS NOT NULL AND id=(SELECT person_id FROM visitors WHERE hash=? AND expires>?)`, hashToken(c.Value), now())
	if err != nil || len(l) == 0 {
		return Person{}, false
	}
	return l[0], true
}

// in lets only people through who are signed in. Everybody else goes past Jellyfin's address first.
func (a *App) in(f func(http.ResponseWriter, *http.Request, Person)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := a.visitor(r)
		switch {
		case ok && r.Method == "GET" && r.URL.Query().Has("in"): // it worked, so the address can be a clean one
			http.Redirect(w, r, "/", http.StatusSeeOther)
		case ok:
			w.Header().Set("Cache-Control", "no-store")
			f(w, r, p)
		case r.FormValue("in") != "": // just signed in, but the browser didn't keep it
			http.Redirect(w, r, "/login?cookies=no", http.StatusSeeOther)
		case r.Method == "GET":
			http.Redirect(w, r, a.cfg.PublicURL+"/votes", http.StatusSeeOther)
		default:
			http.Redirect(w, r, "/login", http.StatusSeeOther)
		}
	}
}

func (a *App) signInPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.visitor(r); ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	msg := ""
	if r.FormValue("cookies") == "no" {
		msg = "Your browser didn't keep the sign-in. Allow cookies for this page, or open it in another browser."
	}
	a.page(w, 200, "v-login", map[string]any{"Error": msg})
}

func (a *App) signInHere(w http.ResponseWriter, r *http.Request) {
	user, pass := strings.TrimSpace(r.FormValue("user")), r.FormValue("pass")
	oops := func(code int, msg string) { a.page(w, code, "v-login", map[string]any{"Error": msg, "User": user}) }
	name := "user " + strings.ToLower(user)
	if a.door.blocked(name, 6) || a.door.blocked(from(r), 12) || a.door.blocked("all", 60) {
		oops(429, "Too many wrong tries. Wait 15 minutes.")
		return
	}
	jf := a.jellyfin()
	l, err := jf.Login(r.Context(), user, pass)
	var he httpError
	if errors.As(err, &he) && (he.Code == 401 || he.Code == 403 || he.Code == 400) {
		a.door.failed(name, from(r), "all")
		oops(401, "That name or password isn't right.")
		return
	}
	if err != nil {
		oops(502, "Can't sign you in right now. Try again in a few minutes.")
		return
	}
	defer jf.Logout(context.WithoutCancel(r.Context()), l.AccessToken)
	p, ok := a.member(l.User.ID)
	if !ok {
		oops(403, "You aren't on the list yet. New accounts can take a few minutes.")
		return
	}
	a.remember(w, r, p.ID)
}

func (a *App) signOut(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(visitorCookie); err == nil {
		_, _ = a.st.db.Exec(`DELETE FROM visitors WHERE hash=?`, hashToken(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: visitorCookie, Path: "/", MaxAge: -1, Secure: true, HttpOnly: true})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---- Votes ----

func (a *App) boss() string {
	if s := a.cfg.AdminUser; s != "" {
		return strings.ToUpper(s[:1]) + s[1:]
	}
	return "the admin"
}

// mayStart says why somebody can't start a vote right now. Empty means they can.
func (a *App) mayStart(p Person) string {
	if !a.st.Bool("people_votes", true) || a.st.Bool("test_mode", true) || p.NoVotes {
		return "Starting votes is switched off right now."
	}
	var running int
	if err := a.st.db.QueryRow(`SELECT count(*) FROM votes WHERE started_by=? AND state IN ('open','waiting')`, p.ID).Scan(&running); err != nil {
		return "That doesn't work right now."
	}
	if running >= maxRunning {
		return strings.ToUpper(enoughRunning[:1]) + enoughRunning[1:] + "."
	}
	return ""
}

func (a *App) poster(id string) string {
	if id == "" {
		return ""
	}
	return a.cfg.WatchURL + "/Items/" + url.PathEscape(id) + "/Images/Primary?maxWidth=200&quality=80"
}

type voteRow struct {
	VoteTitle
	Said, KeepIt    bool
	Poster          string
	Tally           string // "1 keep, 2 can go"
	Invited         bool   // was asked about this title, or started the vote
	Answered, Asked int    // about this title
}

type voteCard struct {
	ID, Deadline, ClosedAt, Size int64
	State                        string
	Mine                         bool // started it
	Answered, Asked              int
	Rows                         []voteRow
}

// tally is a result in numbers, because names would give away who watched it.
func tally(t VoteTitle) string {
	var s []string
	if n := len(t.Keep); n > 0 {
		s = append(s, fmt.Sprint(n, " keep"))
	}
	if n := len(t.Go); n > 0 {
		s = append(s, fmt.Sprint(n, " can go"))
	}
	return strings.Join(s, ", ")
}

// card is what one person may know about a vote: numbers, and their own answers.
func (a *App) card(v Vote, p Person) voteCard {
	c := voteCard{ID: v.ID, Deadline: v.Deadline, ClosedAt: v.ClosedAt, Size: v.Size(), State: v.State, Mine: v.StartedBy == p.ID, Answered: v.AnsweredCount(), Asked: len(v.Ballots)}
	for _, t := range v.Titles {
		x := voteRow{Poster: a.poster(t.JellyfinID), Invited: c.Mine}
		for _, b := range v.Ballots {
			keep, said := b.Choices[t.ID]
			if said {
				x.Answered++
			}
			if said || b.About[t.ID] {
				x.Asked++
			}
			if b.PersonID == p.ID {
				x.Said, x.KeepIt = x.Said || said, x.KeepIt || keep
				x.Invited = x.Invited || b.About[t.ID] || (said && !keep)
			}
		}
		if v.State == "closed" {
			x.Tally = tally(t)
		}
		t.Keep, t.Go, t.Silent, t.Cares, t.Why = nil, nil, nil, nil, "" // names stay in the panel
		x.VoteTitle = t
		c.Rows = append(c.Rows, x)
	}
	return c
}

func (a *App) allVotes(w http.ResponseWriter, r *http.Request, p Person) {
	l, err := a.votes(r.Context(), `WHERE test=0 AND ((state='open' AND deadline>?1) OR (state='waiting' AND started_by=?2) OR (closed_at>?3 AND (started_by=?2
		OR (state='closed' AND id IN (SELECT vote_id FROM ballots WHERE person_id=?2))))) ORDER BY state='open' DESC, CASE state WHEN 'open' THEN deadline ELSE -closed_at END`, now(), p.ID, now()-resultDays*86400)
	if err != nil {
		log.Printf("vote pages: %v", err)
		a.note(w, 500, "This doesn't work right now", "Try again in a few minutes.")
		return
	}
	wanted, err := a.requestedBy(p.ID)
	if err != nil {
		log.Printf("vote pages: %v", err)
	}
	var mine, others []liveRow
	var own, over []voteCard
	running, missing := 0, 0
	for _, v := range l {
		c := a.card(v, p)
		if c.Mine && (c.State == "open" || c.State == "waiting") {
			own = append(own, c)
		}
		if c.State == "closed" || c.State == "cancelled" {
			over = append(over, c)
		}
		if c.State != "open" {
			continue
		}
		for _, x := range c.Rows { // the order never depends on the answers, so nothing jumps around after a tap
			r := liveRow{voteRow: x, Deadline: c.Deadline, Missing: x.Invited && !x.Said}
			running++
			if r.Missing {
				missing++
			}
			if wanted[x.Key] {
				mine = append(mine, r)
			} else {
				others = append(others, r)
			}
		}
	}
	for _, l := range [][]liveRow{mine, others} { // what they were asked about comes before what they can only keep
		sort.SliceStable(l, func(x, y int) bool { return l[x].Invited && !l[y].Invited })
	}
	a.page(w, 200, "v-home", map[string]any{"Me": p.Name, "Boss": a.boss(), "Wanted": mine, "Others": others, "Own": own, "Over": over, "Running": running, "Missing": missing, "Cant": a.mayStart(p), "One": a.voteRule() == "one"})
}

// liveRow is one title in a running vote.
type liveRow struct {
	voteRow
	Deadline int64
	Missing  bool
}

// requestedBy lists what somebody asked for on Seerr, by the same keys as the titles in a vote.
func (a *App) requestedBy(person int64) (map[string]bool, error) {
	out := map[string]bool{}
	rows, err := a.st.db.Query(`SELECT CASE i.kind WHEN 'movie' THEN 'movie:'||i.tmdb ELSE 'season:'||i.tvdb||':'||i.season END
		FROM items i JOIN people p ON p.seerr_id=i.seerr_user WHERE p.id=? AND i.state NOT IN ('declined','gone')`, person)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return out, err
		}
		out[k] = true
	}
	return out, rows.Err()
}

func (a *App) note(w http.ResponseWriter, code int, title, text string) {
	a.page(w, code, "v-note", map[string]any{"Title": title, "Text": text})
}

func (a *App) answerHere(w http.ResponseWriter, r *http.Request, p Person) {
	title, _ := strconv.ParseInt(r.FormValue("title"), 10, 64)
	to := "/"
	if err := a.chooseHere(r.Context(), p, title, r.FormValue("choice")); err == nil {
		to = fmt.Sprint("/#t", title)
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (a *App) stopOwn(w http.ResponseWriter, r *http.Request, p Person) {
	id, _ := strconv.ParseInt(r.FormValue("vote"), 10, 64)
	if v, err := a.vote(r.Context(), id); err == nil && v.StartedBy == p.ID && (v.State == "open" || v.State == "waiting") {
		if err := a.cancelVote(r.Context(), v); err == nil {
			log.Printf("vote %d was cancelled by the person who started it", v.ID)
		}
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// ---- Starting one ----

// hint says how much a title is watched, without saying by whom. "Recently" is explained on the page.
func hint(t Title, me int64) (others, mine string) {
	n := 0
	for _, s := range t.Watched {
		switch {
		case s.Person == me:
			mine = "you saw it " + ago(s.At)
			if x := time.Unix(s.At, 0); time.Since(x) >= 60*24*time.Hour {
				mine = "you saw it in " + x.Format("Jan 2006")
			}
		case s.At > now()-hintDays*86400:
			n++
		}
	}
	if n == 1 {
		others = "1 other watched it recently"
	} else if n > 1 {
		others = fmt.Sprint(n, " others watched it recently")
	}
	return
}

// taken says why a title can't be put to a vote here. Empty means it can.
func (a *App) taken(t Title) string {
	switch {
	case t.InVote > 0:
		return "in a vote now"
	case t.KeptUntil > now():
		return "kept until " + time.Unix(t.KeptUntil, 0).Format("2 January")
	case t.Decided > 0:
		return "already voted on, " + a.boss() + " decides"
	}
	return ""
}

func (a *App) library(w http.ResponseWriter, r *http.Request) *Shelf {
	c, cancel := context.WithTimeout(r.Context(), 100*time.Second)
	defer cancel()
	sh, err := a.shelf(c, false)
	if err != nil {
		log.Printf("vote pages: %v", err)
		a.note(w, 503, "The library isn't answering", "Try again in a few minutes.")
		return nil
	}
	return sh
}

const pickScript = `(function () {
  var f = document.getElementById('pick'), out = document.getElementById('sum'), most = +f.dataset.most, find = document.getElementById('find'), none = document.getElementById('none');
  function plain(s) { return s.normalize('NFD').replace(/[\u0300-\u036f]/g, '').toLowerCase(); }
  function filter() { // every word has to be in the title. What is ticked stays ticked, also while it is hidden
    var words = plain(find.value).split(/\s+/).filter(Boolean), all = 0;
    f.querySelectorAll('[data-part]').forEach(function (part) {
      var n = 0;
      part.querySelectorAll('label').forEach(function (l) {
        var name = plain(l.querySelector('b').textContent);
        l.hidden = !words.every(function (w) { return name.indexOf(w) >= 0; });
        if (!l.hidden) n++;
      });
      part.hidden = !n;
      if (part.tagName === 'DETAILS') part.open = n > 0 && words.length > 0;
      all += n;
    });
    none.hidden = all > 0;
  }
  function add() {
    var l = f.querySelectorAll('input[name=t]:checked'), s = 0;
    l.forEach(function (b) { s += +b.dataset.size; });
    f.querySelectorAll('input[name=t]:not([data-taken])').forEach(function (b) { b.disabled = !b.checked && l.length >= most; });
    out.textContent = l.length ? l.length + (l.length === 1 ? ' title, ' : ' titles, ') + (s / 1e9).toFixed(1) + ' GB' + (l.length >= most ? '. That is the most for one vote' : '') : 'Nothing ticked';
    f.querySelector('button').disabled = !l.length;
  }
  f.addEventListener('change', add);
  find.addEventListener('input', filter);
  window.addEventListener('pageshow', function () { add(); filter(); });
  find.parentNode.hidden = false;
  add();
})();`

func (a *App) pickHere(w http.ResponseWriter, r *http.Request, p Person) {
	if why := a.mayStart(p); why != "" {
		a.note(w, 200, "Not right now", why)
		return
	}
	sh := a.library(w, r)
	if sh == nil {
		return
	}
	type row struct {
		Key, Name, Poster, Others, Mine, Taken string
		Size                                   int64
	}
	by := r.FormValue("sort")
	switch by {
	case "watched": // never watched counts from the day it was added
		sort.SliceStable(sh.Titles, func(x, y int) bool {
			s, t := sh.Titles[x], sh.Titles[y]
			return max(s.LastWatched(), s.Added) < max(t.LastWatched(), t.Added)
		})
	case "name":
		sort.SliceStable(sh.Titles, func(x, y int) bool {
			return strings.ToLower(sh.Titles[x].Name) < strings.ToLower(sh.Titles[y].Name)
		})
	default:
		by = "size"
		sort.SliceStable(sh.Titles, func(x, y int) bool { return sh.Titles[x].Size > sh.Titles[y].Size })
	}
	var wanted, others, taken []row
	for _, t := range sh.Titles {
		if !t.Visible() { // on a drive that isn't open
			continue
		}
		x := row{Key: t.Key, Name: t.Name, Poster: a.poster(t.JellyfinID), Size: t.Size, Taken: a.taken(t)}
		x.Others, x.Mine = hint(t, p.ID)
		switch {
		case x.Taken != "":
			taken = append(taken, x)
		case slices.ContainsFunc(t.Requested, func(s Seen) bool { return s.Person == p.ID }):
			wanted = append(wanted, x)
		default:
			others = append(others, x)
		}
	}
	w.Header().Set("Content-Security-Policy", policy(pickScript, "form-action 'self'; img-src "+a.cfg.WatchURL))
	a.page(w, 200, "v-pick", map[string]any{"Wanted": wanted, "Others": others, "Taken": taken, "Recent": hintDays, "Free": sh.Free, "Total": sh.Total, "Sort": by, "Most": maxTitles, "Script": template.JS(pickScript)})
}

// picked checks what somebody ticked. A nil list means the answer was already written.
func (a *App) picked(w http.ResponseWriter, p Person, sh *Shelf, keys []string) []Title {
	no := func(text string) []Title { a.note(w, 422, "That didn't work", text); return nil }
	if why := a.mayStart(p); why != "" {
		return no(why)
	}
	l := a.panel.chosen(sh, keys)
	if len(l) == 0 {
		return no("Tick at least one title.")
	}
	if len(l) > maxTitles {
		return no(fmt.Sprintf("Pick at most %d titles for one vote.", maxTitles))
	}
	for _, t := range l {
		if why := a.taken(t); why != "" {
			return no(t.Name + ": " + why + ".")
		}
		if !t.Visible() {
			return no(t.Name + " can't be picked right now.")
		}
	}
	return l
}

// concerned are the people a vote started here asks: whoever requested or watched a title, and the admin.
func (a *App) concerned(titles []Title) ([]Person, error) {
	all, err := a.st.People(`WHERE hidden=0 ORDER BY id`)
	var out []Person
	for _, x := range all {
		on := x.IsAdmin
		for _, t := range titles {
			on = on || cares(t, x.ID) != ""
		}
		if on {
			out = append(out, x)
		}
	}
	return out, err
}

func (a *App) mustWait(p Person) bool { return a.st.Bool("votes_wait", false) && !p.IsAdmin }

func (a *App) checkHere(w http.ResponseWriter, r *http.Request, p Person) {
	sh := a.library(w, r)
	if sh == nil {
		return
	}
	titles := a.picked(w, p, sh, r.URL.Query()["t"])
	if titles == nil {
		return
	}
	people, err := a.concerned(titles)
	if err != nil {
		a.note(w, 500, "This doesn't work right now", "Try again in a few minutes.")
		return
	}
	others, boss, size := 0, false, int64(0)
	for _, x := range people {
		if x.ID == p.ID || !canReach(x) {
			continue
		}
		if x.IsAdmin {
			boss = true
		} else {
			others++
		}
	}
	for _, t := range titles {
		size += t.Size
	}
	who := ""
	switch {
	case boss && others == 1:
		who = a.boss() + " and 1 other person"
	case boss && others > 1:
		who = fmt.Sprint(a.boss(), " and ", others, " others")
	case boss:
		who = a.boss()
	case others == 1:
		who = "1 person"
	case others > 1:
		who = fmt.Sprint(others, " people")
	}
	a.page(w, 200, "v-check", map[string]any{"Titles": titles, "Size": size, "Who": who, "Until": now() + int64(a.voteDays())*86400, "Wait": a.mustWait(p), "Boss": a.boss(), "One": a.voteRule() == "one"})
}

func (a *App) startHere(w http.ResponseWriter, r *http.Request, p Person) {
	sh := a.library(w, r)
	if sh == nil {
		return
	}
	_ = r.ParseForm()
	titles := a.picked(w, p, sh, r.PostForm["t"])
	if titles == nil {
		return
	}
	people, err := a.concerned(titles)
	if err == nil {
		_, err = a.launch(r.Context(), launch{Titles: titles, People: people, Days: a.voteDays(), By: p, Wait: a.mustWait(p)})
	}
	if err != nil {
		s := err.Error()
		a.note(w, 422, "That didn't work", strings.ToUpper(s[:1])+s[1:]+".")
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

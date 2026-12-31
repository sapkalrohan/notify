package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func played(id string, days int, done bool, percent float64) map[string]any {
	return map[string]any{"Id": id, "Type": "Movie", "UserData": map[string]any{"LastPlayedDate": time.Now().Add(-time.Duration(days) * 24 * time.Hour).UTC().Format(time.RFC3339), "Played": done, "PlayedPercentage": percent}}
}

// enter signs somebody in the way Jellyfin's menu does.
func enter(t *testing.T, a *App, token string) *browser {
	t.Helper()
	b := &browser{t: t, h: a.publicHandler()}
	r := httptest.NewRequest("POST", "https://watch.example/votes", strings.NewReader(token))
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	w := httptest.NewRecorder()
	b.h.ServeHTTP(w, r)
	var x struct{ Code string }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &x) != nil || len(x.Code) != 32 {
		t.Fatal(w.Code, w.Body)
	}
	in := b.do("GET", "/in/"+x.Code, nil)
	b.cookie = strings.Split(in.Header().Get("Set-Cookie"), ";")[0]
	if in.Code != 303 || !strings.HasPrefix(b.cookie, visitorCookie+"=") {
		t.Fatal(in.Code, in.Header())
	}
	if again := b.do("GET", "/in/"+x.Code, nil); again.Header().Get("Set-Cookie") != "" {
		t.Fatal("the code works twice")
	}
	return b
}

func has(t *testing.T, page string, yes []string, no ...string) {
	t.Helper()
	for _, s := range yes {
		if !strings.Contains(page, s) {
			t.Errorf("missing %q in:\n%s", s, page)
		}
	}
	for _, s := range no {
		if strings.Contains(page, s) {
			t.Errorf("tells too much, %q in:\n%s", s, page)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}

func TestGettingIn(t *testing.T) {
	a, w := setup(t)
	live(t, a)
	b := &browser{t: t, h: a.publicHandler()}
	for _, p := range []string{"/", "/new", "/check?t=movie:1"} {
		if r := b.do("GET", p, nil); r.Code != 303 || r.Header().Get("Location") != "https://vote.example/votes" {
			t.Fatal(p, r.Code, r.Header())
		}
	}
	for _, p := range []string{"/start", "/answer", "/stop"} {
		if r := b.do("POST", p, url.Values{"t": {"movie:1"}}); r.Code != 303 || r.Header().Get("Location") != "/login" {
			t.Fatal(p, r.Code, r.Header())
		}
	}
	if r := b.do("GET", "/?in=1", nil); r.Header().Get("Location") != "/login?cookies=no" { // no endless loop without cookies
		t.Fatal(r.Header())
	}
	// the page on Jellyfin's address allows its own script and nothing else
	r := b.do("GET", "/votes", nil)
	if csp := r.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'sha256-") || strings.Contains(csp, "script-src 'unsafe") || !strings.Contains(r.Body.String(), "<script>"+doorScript+"</script>") {
		t.Fatal(csp, r.Body)
	}
	n := enter(t, a, "noraTokenNoraToken")
	if s := n.do("GET", "/", nil); s.Code != 200 || !strings.Contains(s.Body.String(), "You are nora.") {
		t.Fatal(s.Code, s.Body)
	}
	if r := n.do("GET", "/?in=1", nil); r.Code != 303 || r.Header().Get("Location") != "/" {
		t.Fatal(r.Code, r.Header())
	}
	w.set(func() {
		for _, h := range w.heads {
			if h != `MediaBrowser Token="noraTokenNoraToken"` {
				t.Error("Jellyfin would rename the person's device:", h)
			}
		}
	})
	var kept int
	_ = a.st.db.QueryRow(`SELECT count(*) FROM settings WHERE value LIKE '%noraToken%'`).Scan(&kept)
	if kept > 0 {
		t.Fatal("the sign-in was kept")
	}
	// neither sign-in opens the other side
	p := &browser{t: t, h: a.panel.handler(), cookie: cookieName + "=" + strings.SplitN(n.cookie, "=", 2)[1]}
	if r := p.do("GET", "/people", nil); r.Code != 303 {
		t.Fatal("a sign-in on the vote pages opens the panel:", r.Code)
	}
	n2 := &browser{t: t, h: a.publicHandler(), cookie: visitorCookie + "=" + strings.SplitN(signIn(t, a).cookie, "=", 2)[1]}
	if r := n2.do("GET", "/", nil); r.Code != 303 {
		t.Fatal(r.Code)
	}
	// hidden people, strangers and other websites stay out
	send := func(tok, site string) int {
		return b.do("POST", "/votes", url.Values{}, "Sec-Fetch-Site", site, "X", tok).Code
	}
	if c := send("", "cross-site"); c != 403 {
		t.Fatal(c)
	}
	for _, tok := range []string{"strangerTokenStranger", "wrongwrongwrongwrong", "", "x y", strings.Repeat("a", 3000)} {
		q := httptest.NewRequest("POST", "https://watch.example/votes", strings.NewReader(tok))
		q.Header.Set("Sec-Fetch-Site", "same-origin")
		x := httptest.NewRecorder()
		b.h.ServeHTTP(x, q)
		if x.Code != 403 {
			t.Fatal(tok, x.Code)
		}
	}
	_, _ = a.st.db.Exec(`UPDATE people SET hidden=1 WHERE name='nora'`)
	if r := n.do("GET", "/", nil); r.Code != 303 {
		t.Fatal("a hidden person is still in:", r.Code)
	}
	_, _ = a.st.db.Exec(`UPDATE people SET hidden=0 WHERE name='nora'`)
	n.do("POST", "/logout", url.Values{})
	if r := n.do("GET", "/", nil); r.Code != 303 {
		t.Fatal("still in after signing out:", r.Code)
	}
	// a code only works for a minute
	c := a.door.ticket(1)
	a.door.tickets[c] = ticket{1, time.Now().Add(-time.Second)}
	if _, ok := a.door.use(c); ok {
		t.Fatal("an old code works")
	}
}

func TestSignInWithPassword(t *testing.T) {
	a, _ := setup(t)
	live(t, a)
	b := &browser{t: t, h: a.publicHandler()}
	try := func(user, pass, ip string) *httptest.ResponseRecorder {
		return b.do("POST", "/login", url.Values{"user": {user}, "pass": {pass}}, "Cf-Connecting-Ip", ip)
	}
	if r := try("kevin", "kevinpass", "10.0.0.1"); r.Code != 303 || !strings.Contains(r.Header().Get("Set-Cookie"), "HttpOnly; Secure; SameSite=Lax") {
		t.Fatal(r.Code, r.Header())
	}
	if r := try("stranger", "strangerpass", "10.0.0.1"); r.Code != 403 || r.Header().Get("Set-Cookie") != "" {
		t.Fatal(r.Code)
	}
	for i := 0; i < 6; i++ {
		if r := try("Nora", "guess", fmt.Sprint("10.0.1.", i)); r.Code != 401 {
			t.Fatal(i, r.Code)
		}
	}
	if r := try("nora", "norapass", "10.0.9.9"); r.Code != 429 { // one name, many addresses
		t.Fatal(r.Code)
	}
	for i := 0; i < 12; i++ {
		try(fmt.Sprint("name", i), "guess", "10.0.2.2")
	}
	if r := try("kevin", "kevinpass", "10.0.2.2"); r.Code != 429 { // one address, many names
		t.Fatal(r.Code)
	}
	if r := try("kevin", "kevinpass", "10.0.2.3"); r.Code != 303 {
		t.Fatal("somebody else is locked out:", r.Code)
	}
}

func TestOnlyWithHTTPS(t *testing.T) {
	a, w := setup(t)
	live(t, a)
	a.cfg.PublicURL = "https://watch.example" // title links and /votes are on Jellyfin's address
	asked := 0
	w.set(func() {
		w.extra = func(_ http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/jf/Users/AuthenticateByName" {
				asked++
			}
			return false
		}
	})
	const plain, safe = `{"scheme":"http"}`, `{"scheme":"https"}`
	for _, x := range []struct{ method, host, path, proto, cf, to string }{
		{"GET", "vote.example", "/login", "http", "", "https://vote.example/login"},
		{"GET", "vote.example", "/login", "http", plain, "https://vote.example/login"},
		{"GET", "vote.example", "/new?sort=name&x=a%20b", "http", plain, "https://vote.example/new?sort=name&x=a%20b"},
		{"GET", "vote.example", "/v/abcdefgh23456789", "", plain, "https://vote.example/v/abcdefgh23456789"},
		{"GET", "vote.example", "//evil.example/x", "http", plain, "https://vote.example//evil.example/x"},
		{"GET", "watch.example", "/votes", "http", plain, "https://watch.example/votes"},
		{"GET", "watch.example", "/t/abc2345", "http", plain, "https://watch.example/t/abc2345"},
		{"POST", "vote.example", "/login", "http", plain, "https://vote.example/login"},
		{"GET", "vote.example", "/login", "https", safe, ""},
		{"GET", "vote.example", "/login", "http", safe, ""}, // a proxy between Cloudflare and this app. It must not go round in circles
		{"GET", "vote.example", "/login", "", "", ""},
		{"GET", "watch.example", "/votes", "https", safe, ""},
		{"GET", "127.0.0.1:5262", "/healthz", "", "", ""},
		{"GET", "somewhere.example", "/login", "http", plain, ""}, // not one of our addresses
	} {
		r := httptest.NewRequest(x.method, "http://"+x.host+"/", strings.NewReader("user=kevin&pass=kevinpass"))
		r.URL, _ = url.ParseRequestURI(x.path)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for k, v := range map[string]string{"X-Forwarded-Proto": x.proto, "Cf-Visitor": x.cf} {
			if v != "" {
				r.Header.Set(k, v)
			}
		}
		g := httptest.NewRecorder()
		a.publicHandler().ServeHTTP(g, r)
		if x.to == "" && g.Code != 200 || x.to != "" && (g.Code != 308 || g.Header().Get("Location") != x.to || g.Header().Get("Set-Cookie") != "" || strings.Contains(g.Body.String(), "<form")) {
			t.Errorf("%+v: %d %q", x, g.Code, g.Header().Get("Location"))
		}
		if got := g.Header().Get("Strict-Transport-Security"); (got != "") != (x.host == "vote.example") {
			t.Errorf("%+v: %q", x, got)
		}
	}
	if asked != 0 {
		t.Error("a password that came without https was used")
	}
}

func TestHint(t *testing.T) {
	ago := func(d int64) int64 { return now() - d*86400 }
	x := Title{Watched: []Seen{{Person: 1, At: ago(1)}, {Person: 2, At: ago(2)}, {Person: 4, At: ago(89)}, {Person: 5, At: ago(200)}}}
	for me, w := range map[int64][2]string{
		9: {"3 others watched it recently", ""},
		1: {"2 others watched it recently", "you saw it 24 hours ago"},
	} {
		if o, m := hint(x, me); o != w[0] || m != w[1] {
			t.Error(me, o, m)
		}
	}
	if o, _ := hint(Title{Watched: x.Watched[:2]}, 1); o != "1 other watched it recently" {
		t.Error(o)
	}
	for _, w := range [][]Seen{x.Watched[3:], nil} { // long ago, never
		if o, m := hint(Title{Watched: w}, 1); o != "" || m != "" {
			t.Error(o, m)
		}
	}
	if _, m := hint(x, 5); m != "you saw it in "+time.Unix(ago(200), 0).Format("Jan 2006") {
		t.Error(m)
	}
}

// party is the library with three people who watched things: nora, kevin and rohan.
func party(t *testing.T) (*App, *disk) {
	a, w, d := library(t)
	number(t, a, "kevin", "919222222222")
	w.set(func() {
		d.plays = []map[string]any{played("m1", 3, true, 0), played("m2", 100, false, 40)}
		d.others = map[string][]map[string]any{"k1": {played("m1", 10, false, 55), played("m4", 2, false, 1)}, jfAdmin: {played("m2", 1, true, 0)}}
	})
	a.forgetShelf()
	return a, d
}

func ids(page string) (l []string) {
	for _, m := range regexp.MustCompile(`id="t(\d+)"`).FindAllStringSubmatch(page, -1) {
		l = append(l, m[1])
	}
	return
}

func TestPeopleStartVotes(t *testing.T) {
	a, d := party(t)
	n, k := enter(t, a, "noraTokenNoraToken"), enter(t, a, "kevinTokenKevinToken")
	get := func(b *browser, p string) string { t.Helper(); return b.do("GET", p, nil).Body.String() }
	names := []string{"kevin", "rohan", "9222", "98765", "@example"}
	s := get(n, "/new")
	has(t, s, []string{"Movie 1", "<i>1 other watched it recently</i> · you saw it 3 days ago", "means the past 90 days", "80.0 GB free of 998 GB", "The Young Offenders season 4", `id="find" type="search"`, "<script>" + pickScript + "</script>"}, names...)
	if !strings.Contains(n.do("GET", "/new", nil).Header().Get("Content-Security-Policy"), "script-src 'sha256-") {
		t.Fatal("the script on this page wouldn't run")
	}
	s = get(n, "/check?t=movie:1&t=movie:3")
	has(t, s, []string{"Movie 1", "Movie 3", "<b>Rohan and 1 other person</b> will be asked", "Start the vote"}, "kevin")
	if len(box(t, a)) != 0 {
		t.Fatal("looking sent something")
	}
	form := url.Values{"t": {"movie:1", "movie:3"}}
	if r := n.do("POST", "/start", form, "Sec-Fetch-Site", "cross-site"); r.Code != 403 {
		t.Fatal(r.Code)
	}
	if r := n.do("POST", "/start", form); r.Code != 303 {
		t.Fatal(r.Code, r.Body)
	}
	want(t, box(t, a),
		`rohan\|whatsapp\|queued\|nora started a delete vote: Movie 1 and Movie 3 \(209 MB\), until \w+ \d+ \w+\. 1 other person was asked\.\nYour answer: https://vote\.example/v/[a-z2-9]{16}\nSee or cancel it: https://notify\.example/votes/1`,
		`kevin\|whatsapp\|queued\|Do you still want Movie 1\? You watched it on \d+ \w+ \d{4}\.\nPlease answer by \w+ \d+ \w+\. No answer means it can go\.\nhttps://vote\.example/v/[a-z2-9]{16}`)
	v := getVote(t, a, 1)
	if v.By != "nora" || v.AnsweredCount() != 1 || len(v.Ballots) != 3 || strings.Join(v.Titles[0].Go, "") != "nora" {
		t.Fatalf("%+v", v)
	}
	// the same title can't be put up twice, for example by pressing twice
	if r := n.do("POST", "/start", form); r.Code != 422 || !strings.Contains(r.Body.String(), "Movie 1: in a vote now.") {
		t.Fatal(r.Code, r.Body)
	}
	sh, _ := a.shelf(context.Background(), false)
	m2, _ := sh.find("movie:2")
	all, _ := a.concerned([]Title{m2})
	m1b, _ := sh.find("movie:1") // looked up before somebody else's vote about it started
	m1b.InVote = 0
	if _, err := a.launch(context.Background(), launch{Titles: []Title{m1b}, People: all, Days: 7}); err == nil || err.Error() != "Movie 1 is already in a running vote" {
		t.Fatal(err)
	}
	has(t, get(n, "/"), []string{"Movie 1", "1 of 3 answered", "Votes you started", "Cancel this vote", "Start a vote"}, append(names, "waiting for your answer")...)
	s = get(k, "/")
	has(t, s, []string{"1 title is waiting for your answer.", "seg need", "It can go", "Start a vote"}, "nora", "rohan", "Cancel this vote", "Votes you started")
	m1, m3 := ids(s)[0], ids(s)[1]
	k.do("POST", "/answer", url.Values{"title": {m1}, "choice": {"go"}})
	k.do("POST", "/answer", url.Values{"title": {m1}, "choice": {"keep"}})
	k.do("POST", "/answer", url.Values{"title": {m3}, "choice": {"go"}})
	k.do("POST", "/stop", url.Values{"vote": {"1"}}) // somebody else's
	if v = getVote(t, a, 1); v.State != "open" || strings.Join(v.Titles[0].Keep, "") != "kevin" || len(v.Titles[1].Go) != 1 || len(v.Ballots) != 3 {
		t.Fatalf("%+v", v)
	}
	kevin, _ := a.st.People(`WHERE name='kevin'`)
	for _, x := range a.card(v, kevin[0]).Rows {
		if x.Tally != "" || x.Why != "" || len(x.VoteTitle.Keep)+len(x.Go)+len(x.Silent)+len(x.Cares) > 0 {
			t.Fatalf("the page is handed more than it may show: %+v", x)
		}
	}
	has(t, get(n, "/"), []string{"2 of 3 answered"}, "1 keep", "1 can go", "kevin") // no numbers per title while it runs
	v = finish(t, a, v)
	if s := outcomes(v); s != "Movie 1=keep (kevin wants to keep it);Movie 3=go (nora said it can go);" {
		t.Fatal(s)
	}
	for _, b := range []*browser{n, k} {
		has(t, get(b, "/"), []string{"Results", "Stays", "1 keep, 1 can go", "small\">1 can go", "No votes are running right now."}, "nora and", "kevin and", "kevin wants", "nora said")
	}
	// the link in the message shows the result too
	for _, x := range v.Ballots {
		if x.Channel == "whatsapp" && x.Who == "kevin" {
			has(t, public(a, "GET", "/v/"+x.Code, nil).Body.String(), []string{"This vote is over", "2 of 3 answered", "It stays</span><small>1 keep, 1 can go · you said Keep"}, "Movie 3", "nora", "kevin", "rohan", "<button")
		}
	}
	// kept or already decided: not again
	s = get(k, "/new")
	has(t, s, []string{"kept until", "already voted on, Rohan decides"})
	for _, x := range []string{"movie:1", "movie:3"} {
		if r := k.do("POST", "/start", url.Values{"t": {x}}); r.Code != 422 {
			t.Fatal(x, r.Code)
		}
	}
	if len(d.changes) != 0 {
		t.Fatal("something was changed:", d.changes)
	}
}

func TestKeepWithoutBeingAsked(t *testing.T) {
	a, _ := party(t)
	v := begin(t, a, []string{"nora"}, "movie:2", "movie:3")
	k := enter(t, a, "kevinTokenKevinToken")
	s := k.do("GET", "/", nil).Body.String()
	has(t, s, []string{"Movie 2", "0 of 1 answered", "Keep it"}, "It can go", "nora", "waiting for your answer")
	m2, m3 := ids(s)[0], ids(s)[1]
	say := func(title, what string) { k.do("POST", "/answer", url.Values{"title": {title}, "choice": {what}}) }
	for _, x := range [][2]string{{m2, "go"}, {m2, "none"}, {m2, "anything"}, {"999", "keep"}} {
		say(x[0], x[1])
		if v = getVote(t, a, v.ID); len(v.Ballots) != 1 {
			t.Fatalf("somebody who wasn't asked said %s: %+v", x[1], v.Ballots)
		}
	}
	say(m2, "keep")
	say(m3, "keep")
	say(m3, "none")
	if v = getVote(t, a, v.ID); len(v.Ballots) != 2 || len(v.Titles[0].Keep) != 1 || len(v.Titles[1].Keep) != 0 {
		t.Fatalf("%+v", v)
	}
	has(t, k.do("GET", "/", nil).Body.String(), []string{"1 of 2 answered", "Keep it ✓"}, "It can go")
	say(m2, "none")
	if v = getVote(t, a, v.ID); len(v.Ballots) != 1 {
		t.Fatal("an empty answer is left")
	}
	say(m2, "keep")
	v = finish(t, a, v)
	if s := outcomes(v); s != "Movie 2=keep (kevin wants to keep it);Movie 3=go (nobody objected);" {
		t.Fatal(s)
	}
	say(m3, "keep")
	if len(getVote(t, a, v.ID).Titles[1].Keep) != 0 {
		t.Fatal("answered after the end")
	}
	// the result of a vote somebody had nothing to do with is not theirs to see
	begin(t, a, []string{"nora"}, "movie:4")
	finish(t, a, getVote(t, a, 2))
	has(t, k.do("GET", "/", nil).Body.String(), []string{"Movie 2"}, "Movie 4")
	// a test vote is nobody else's business
	_ = a.st.SetBool("test_mode", true)
	x := begin(t, a, []string{"nora"}, "movie:4")
	has(t, k.do("GET", "/", nil).Body.String(), nil, "Movie 4")
	say(fmt.Sprint(x.Titles[0].ID), "keep")
	if len(getVote(t, a, x.ID).Ballots) != 1 {
		t.Fatal("answered a test vote")
	}
}

func TestVoteThatWaitsForTheAdmin(t *testing.T) {
	a, _ := party(t)
	_ = a.st.SetBool("votes_wait", true)
	n, k, b := enter(t, a, "noraTokenNoraToken"), enter(t, a, "kevinTokenKevinToken"), signIn(t, a)
	has(t, n.do("GET", "/check?t=movie:1", nil).Body.String(), []string{"once Rohan says yes", "Ask Rohan to start it"})
	n.do("POST", "/start", url.Values{"t": {"movie:1"}})
	want(t, box(t, a), `rohan\|whatsapp\|queued\|nora wants to start a delete vote: Movie 1 \(104 MB\)\.\nLet it go out or cancel it: https://notify\.example/votes/1`)
	has(t, n.do("GET", "/", nil).Body.String(), []string{"Waiting for Rohan to say yes", "Movie 1"}, "Keep it")
	has(t, k.do("GET", "/", nil).Body.String(), nil, "Movie 1")
	if r := k.do("POST", "/start", url.Values{"t": {"movie:1"}}); r.Code != 422 {
		t.Fatal("two votes about one title:", r.Code)
	}
	k.do("POST", "/answer", url.Values{"title": {"1"}, "choice": {"keep"}})
	if v := getVote(t, a, 1); v.State != "waiting" || len(v.Ballots) != 0 {
		t.Fatalf("%+v", v)
	}
	_, _ = a.st.db.Exec(`UPDATE votes SET created=created-20*86400,deadline=deadline-20*86400`) // it waited for weeks
	if err := a.closeDue(context.Background()); err != nil || getVote(t, a, 1).State != "waiting" {
		t.Fatal("a vote ended that never went out")
	}
	has(t, b.do("GET", "/votes", nil).Body.String(), []string{"Started by nora", "Waiting for your OK"})
	has(t, b.do("GET", "/votes/1", nil).Body.String(), []string{"nora wants to start this vote", "Let it go out"}, "End now", "Who was asked")
	b.do("POST", "/votes/1/approve", url.Values{})
	b.do("POST", "/votes/1/approve", url.Values{})
	v := getVote(t, a, 1)
	if v.State != "open" || v.Deadline < now()+7*86400-5 || len(v.Ballots) != 3 {
		t.Fatalf("%+v", v)
	}
	want(t, box(t, a)[1:], `rohan\|whatsapp\|queued\|nora started a delete vote.*`, `kevin\|whatsapp\|queued\|Do you still want Movie 1\?.*`)
	has(t, b.do("GET", "/votes/1", nil).Body.String(), []string{"Started by nora", "answered on the vote page 1 of 1"})
	// the person who started it can cancel it, and the messages that are still waiting stay here
	n.do("POST", "/stop", url.Values{"vote": {"1"}})
	want(t, box(t, a)[1:], `rohan\|whatsapp\|cancelled\|.*`, `kevin\|whatsapp\|cancelled\|.*`)
	has(t, n.do("GET", "/", nil).Body.String(), []string{"Cancelled"}, "Stays", "Can go")
}

func TestWhoMayStartVotes(t *testing.T) {
	a, _ := party(t)
	n := enter(t, a, "noraTokenNoraToken")
	start := func(keys ...string) int { return n.do("POST", "/start", url.Values{"t": keys}).Code }
	closed := func(what string) {
		t.Helper()
		if start("movie:1") == 303 {
			t.Fatal(what, "but a vote started")
		}
		has(t, n.do("GET", "/", nil).Body.String(), nil, "Start a vote")
		has(t, n.do("GET", "/new", nil).Body.String(), []string{"Not right now"}, "Movie 1")
	}
	_ = a.st.SetBool("people_votes", false)
	closed("switched off for everybody")
	_ = a.st.SetBool("people_votes", true)
	_ = a.st.SetBool("test_mode", true)
	closed("in test mode")
	_ = a.st.SetBool("test_mode", false)
	b := signIn(t, a)
	nora, _ := a.st.People(`WHERE name='nora'`)
	save := func(v string) {
		b.do("POST", fmt.Sprint("/people/", nora[0].ID), url.Values{"mode": {"backup"}, "no_votes": {v}})
	}
	save("1")
	closed("switched off for nora")
	has(t, b.do("GET", "/people", nil).Body.String(), []string{`name="no_votes" value="1" checked`})
	save("")
	if c := start("movie:1", "movie:2", "movie:3", "movie:4", "season:900:4", "season:900:5"); c != 422 {
		t.Fatal("six titles:", c)
	}
	if c := start(); c != 422 {
		t.Fatal("nothing ticked:", c)
	}
	if c := start("movie:12345"); c != 422 {
		t.Fatal("not in the library:", c)
	}
	for i := 1; i <= 25; i++ { // there is no limit per day
		if c := start(fmt.Sprint("movie:", i%4+1)); c != 303 {
			t.Fatal(i, c)
		}
		n.do("POST", "/stop", url.Values{"vote": {fmt.Sprint(i)}})
	}
	o := b.do("GET", "/setup", nil).Body.String()
	has(t, o, []string{`name="people_votes" value="1" checked`, `name="votes_wait" value="1">`})
}

func TestTenRunningVotes(t *testing.T) {
	a, _ := party(t)
	n := enter(t, a, "noraTokenNoraToken")
	start := func(key string) *httptest.ResponseRecorder { return n.do("POST", "/start", url.Values{"t": {key}}) }
	for _, k := range []string{"movie:1", "movie:2", "movie:3"} { // one after the other, each with its own messages
		if r := start(k); r.Code != 303 {
			t.Fatal(k, r.Code, r.Body)
		}
	}
	nora, _ := a.st.People(`WHERE name='nora'`)
	kevin, _ := a.st.People(`WHERE name='kevin'`)
	for i := 0; i < 6; i++ {
		_, _ = a.st.db.Exec(`INSERT INTO votes(created,deadline,state,started_by) VALUES(?,?,?,?)`, now(), now()+86400, []string{"open", "waiting"}[i%2], nora[0].ID)
		_, _ = a.st.db.Exec(`INSERT INTO votes(created,deadline,state,started_by) VALUES(?,?,'open',?)`, now(), now()+86400, kevin[0].ID) // somebody else's don't count
	}
	if r := start("movie:4"); r.Code != 303 {
		t.Fatal("the tenth:", r.Code, r.Body)
	}
	if r := start("season:900:4"); r.Code != 422 || !strings.Contains(r.Body.String(), "You already have 10 running votes. You can start the next one when one of them is over.") {
		t.Fatal("the eleventh:", r.Code, r.Body)
	}
	has(t, n.do("GET", "/", nil).Body.String(), []string{"You already have 10 running votes."}, "Start a vote")
	sh, _ := a.shelf(context.Background(), false) // also when two are sent at the same moment
	s4, _ := sh.find("season:900:4")
	if _, err := a.launch(context.Background(), launch{Titles: []Title{s4}, People: nora, Days: 7, By: nora[0]}); err == nil || err.Error() != enoughRunning {
		t.Fatal(err)
	}
	finish(t, a, getVote(t, a, 1))
	if r := start("season:900:4"); r.Code != 303 {
		t.Fatal("one is over, so there is room again:", r.Code, r.Body)
	}
}

func TestSharedAccountStartsAVote(t *testing.T) {
	a, _ := party(t)
	number(t, a, "nora", "919333333333")
	n := enter(t, a, "noraTokenNoraToken")
	if r := n.do("POST", "/start", url.Values{"t": {"movie:1"}}); r.Code != 303 {
		t.Fatal(r.Code, r.Body)
	}
	v := getVote(t, a, 1) // the other person with this account hears about it, and their Keep counts
	var link string
	for _, b := range v.Ballots {
		if strings.HasSuffix(b.Who, "3333)") {
			link = b.Code
		}
	}
	if link == "" {
		t.Fatalf("%+v", v.Ballots)
	}
	public(a, "POST", "/v/"+link, url.Values{"title": {fmt.Sprint(v.Titles[0].ID)}, "choice": {"keep"}})
	if s := outcomes(finish(t, a, v)); !strings.HasPrefix(s, "Movie 1=keep") {
		t.Fatal(s)
	}
}

func TestOlderDatabase(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "notify.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`CREATE TABLE people (id INTEGER PRIMARY KEY, name TEXT NOT NULL, seerr_id INTEGER UNIQUE, jellyfin_id TEXT UNIQUE, email TEXT NOT NULL DEFAULT '', email_mode TEXT NOT NULL DEFAULT 'backup',
		is_admin INTEGER NOT NULL DEFAULT 0, hidden INTEGER NOT NULL DEFAULT 0, requests INTEGER NOT NULL DEFAULT 0, email_edited INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE votes (id INTEGER PRIMARY KEY, created INTEGER NOT NULL, deadline INTEGER NOT NULL, closed_at INTEGER NOT NULL DEFAULT 0, state TEXT NOT NULL DEFAULT 'open', test INTEGER NOT NULL DEFAULT 0)`,
		`INSERT INTO people(name) VALUES('nora')`, `INSERT INTO votes(created,deadline) VALUES(1,2)`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	for i := 0; i < 2; i++ { // the second time there is nothing left to add
		st, err := openStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		l, err := st.People(``)
		v, err2 := (&App{st: st}).votes(context.Background(), ``)
		if err != nil || err2 != nil || len(l) != 1 || l[0].NoVotes || len(v) != 1 || v[0].StartedBy != 0 || v[0].By != "" {
			t.Fatal(l, v, err, err2)
		}
		st.db.Close()
	}
}

// Nobody requested or watched movie 3, and the person who starts the vote is the admin.
func TestVoteWithNobodyToAsk(t *testing.T) {
	a, _ := party(t)
	_ = a.st.SetBool("votes_wait", true) // the admin doesn't wait for their own OK
	r := enter(t, a, "adminTokenAdminToken")
	has(t, r.do("GET", "/check?t=movie:3", nil).Body.String(), []string{"Nobody gets a message", "say Keep", "Start the vote"}, "will be asked", "0 people")
	if x := r.do("POST", "/start", url.Values{"t": {"movie:3"}}); x.Code != 303 {
		t.Fatal(x.Code, x.Body)
	}
	if l := box(t, a); len(l) != 0 {
		t.Fatal("somebody got a message:", l)
	}
	v := getVote(t, a, 1)
	if v.State != "open" || v.By != "rohan" || len(v.Ballots) != 1 {
		t.Fatalf("%+v", v)
	}
	k := enter(t, a, "kevinTokenKevinToken") // everybody still sees it and can save it
	s := k.do("GET", "/", nil).Body.String()
	has(t, s, []string{"Movie 3", "1 of 1 answered", "Keep it"}, "rohan")
	k.do("POST", "/answer", url.Values{"title": {ids(s)[0]}, "choice": {"keep"}})
	if s := outcomes(finish(t, a, v)); s != "Movie 3=keep (kevin wants to keep it);" {
		t.Fatal(s)
	}
	// without a Keep it can go
	r.do("POST", "/start", url.Values{"t": {"season:900:5"}})
	if s := outcomes(finish(t, a, getVote(t, a, 2))); s != "The Young Offenders season 5=go (rohan said it can go);" {
		t.Fatal(s)
	}
	// somebody who should be asked but can't be reached still means: the admin decides
	_, _ = a.st.db.Exec(`DELETE FROM numbers WHERE person_id=(SELECT id FROM people WHERE name='nora')`)
	_, _ = a.st.db.Exec(`UPDATE people SET email='' WHERE name='nora'`)
	has(t, r.do("GET", "/check?t=movie:2", nil).Body.String(), []string{"Nobody gets a message"})
	if x := r.do("POST", "/start", url.Values{"t": {"movie:2"}}); x.Code != 303 {
		t.Fatal(x.Code, x.Body)
	}
	if s := outcomes(finish(t, a, getVote(t, a, 3))); s != "Movie 2=ask (nora couldn't be reached);" {
		t.Fatal(s)
	}
}

// What somebody requested comes first, on every page, in the order they chose.
func TestOwnRequestsFirst(t *testing.T) {
	a, _ := party(t) // nora requested movie 1, movie 2 and seasons 4 and 5
	n, k := enter(t, a, "noraTokenNoraToken"), enter(t, a, "kevinTokenKevinToken")
	order := func(page string, marks ...string) {
		t.Helper()
		at := -1
		for _, m := range marks {
			i := strings.Index(page[at+1:], m)
			if i < 0 {
				t.Fatalf("%q isn't there, or not after the one before it:\n%s", m, page)
			}
			at += 1 + i
		}
	}
	get := func(b *browser, p string) string { return b.do("GET", p, nil).Body.String() }
	order(get(n, "/new"), "You requested these <span>(4)", "<b>The Young Offenders season 5", "<b>Movie 2", "<b>Movie 1", "Everything else <span>(2)", "<b>Movie 4", "<b>Movie 3")
	order(get(n, "/new?sort=name"), "You requested these", "<b>Movie 1", "<b>Movie 2", "<b>The Young", "Everything else", "<b>Movie 3", "<b>Movie 4")
	has(t, get(k, "/new"), []string{"All titles <span>(6)"}, "You requested", "Everything else")
	v := begin(t, a, []string{"nora"}, "movie:3", "movie:2")
	order(get(n, "/"), "1 title is waiting", "You requested this", "<b>Movie 2", "Everything else", "<b>Movie 3")
	has(t, get(n, "/v/"+v.Ballots[0].Code), []string{"<b>Movie 2", "you requested it"}, "Movie 3")
	has(t, get(k, "/"), []string{"Running now"}, "You requested")
	// asked about comes before what they can only keep
	begin(t, a, []string{"kevin"}, "movie:4")
	_, _ = a.st.db.Exec(`UPDATE votes SET deadline=deadline+86400 WHERE id=2`)
	order(get(k, "/"), "1 title is waiting", "Running now", "<b>Movie 4", "<b>Movie 3", "<b>Movie 2")
	order(get(n, "/"), "<b>Movie 2", "Everything else", "<b>Movie 3", "<b>Movie 4")
	_ = a.cancelVote(context.Background(), getVote(t, a, 2))
	// what can't be picked now is at the end, also what they requested
	order(get(n, "/new"), "You requested these <span>(3)", "<b>Movie 1", "Everything else <span>(1)", "<b>Movie 4", "Can't be picked now <span>(2)", "<b>Movie 3", "<b>Movie 2")
	// answering doesn't move anything around
	s := get(n, "/")
	n.do("POST", "/answer", url.Values{"title": {ids(s)[0]}, "choice": {"keep"}})
	if x := get(n, "/"); strings.Join(ids(x), ",") != strings.Join(ids(s), ",") || strings.Contains(x, "waiting for your answer") {
		t.Fatal(ids(s), ids(x), x)
	}
}

// Everybody only hears about what they requested or watched themselves, and why.
func TestOnlyWhatConcernsThem(t *testing.T) {
	a, _ := party(t) // kevin watched movie 1 for a while and movie 4 for a moment, nora requested movie 1, movie 2 and two seasons
	date := func(days int) string { return time.Now().AddDate(0, 0, -days).Format("2 Jan 2006") }
	v := begin(t, a, []string{"kevin", "nora", "rohan"}, "movie:1", "movie:2", "movie:3", "movie:4")
	text := func(who string) (s string) {
		_ = a.st.db.QueryRow(`SELECT body FROM outbox WHERE intended=? AND kind='vote' ORDER BY id DESC LIMIT 1`, who).Scan(&s)
		return
	}
	has(t, text("kevin"), []string{"still want these 2 titles?\n• ", "• Movie 1: you watched it on " + date(10) + "\n", "• Movie 4: you watched it on " + date(2) + "\n", "they can go"}, "Movie 2", "Movie 3", "requested", " \n")
	has(t, text("nora"), []string{"these 2 titles?\n• ", "• Movie 1: you requested it and watched it on " + date(3) + "\n", "• Movie 2: you requested it and watched it on " + date(100) + "\n"}, "Movie 3", "Movie 4")
	has(t, text("rohan"), []string{"these 4 titles?\n• ", "• Movie 2: you watched it on " + date(1) + "\n", "• Movie 3\n", "• Movie 4\n"})
	link := func(who string) string {
		for _, b := range getVote(t, a, v.ID).Ballots {
			if b.Who == who {
				return "/v/" + b.Code
			}
		}
		t.Fatal(who, "has no link")
		return ""
	}
	page := func(who string) string { return public(a, "GET", link(who), nil).Body.String() }
	has(t, page("kevin"), []string{"Movie 1", "<i>you watched it on " + date(10) + "</i>", "Movie 4"}, "Movie 2", "Movie 3", "requested")
	has(t, page("rohan"), []string{"Movie 1", "Movie 2", "Movie 3", "Movie 4"})
	// the vote pages: everything is there, but only their own titles wait for an answer
	k := enter(t, a, "kevinTokenKevinToken")
	home := func() string { return k.do("GET", "/", nil).Body.String() }
	has(t, home(), []string{"2 titles are waiting for your answer", "Movie 2", "Movie 3", "0 of 3 answered", "0 of 2 answered", "0 of 1 answered"})
	id := map[string]string{}
	for _, x := range getVote(t, a, v.ID).Titles {
		id[x.Name] = fmt.Sprint(x.ID)
	}
	say := func(title, what string) Ballot {
		k.do("POST", "/answer", url.Values{"title": {id[title]}, "choice": {what}})
		for _, b := range getVote(t, a, v.ID).Ballots {
			if b.Who == "kevin" {
				return b
			}
		}
		return Ballot{}
	}
	if b := say("Movie 3", "go"); len(b.Choices) != 0 || b.Asked() != 2 {
		t.Fatalf("said can go about something they weren't asked about: %+v", b)
	}
	if b := say("Movie 3", "keep"); len(b.Choices) != 1 || b.Asked() != 3 {
		t.Fatalf("%+v", b)
	}
	has(t, home(), []string{"Keep it ✓", "2 titles are waiting for your answer", "1 of 2 answered"})
	has(t, page("kevin"), []string{"Movie 3", "Saved: 1 of 3 answered"}, "Movie 2") // what they answered stays visible
	if b := say("Movie 3", "none"); len(b.Choices) != 0 || b.AnsweredAt != 0 {
		t.Fatalf("took it back, but still counts as answered: %+v", b)
	}
	if b := say("Movie 1", "none"); len(b.Choices) != 0 {
		t.Fatalf("%+v", b)
	}
	if b := say("Movie 1", "go"); len(b.Choices) != 1 || b.AnsweredAt == 0 {
		t.Fatalf("%+v", b)
	}
	has(t, home(), []string{"1 title is waiting for your answer"})
	has(t, signIn(t, a).do("GET", "/votes/1", nil).Body.String(), []string{"1 of 2</span>"})
	// silence only counts for what somebody was asked about
	v = finish(t, a, v)
	for _, x := range v.Titles {
		if on := slices.Contains(x.Silent, "kevin"); on != (x.Name == "Movie 4") {
			t.Errorf("%s: silent %v", x.Name, x.Silent)
		}
	}
	has(t, page("kevin"), []string{"This vote is over", "Movie 1", "Movie 4", "you said it can go"}, "Movie 2", "Movie 3")
}

func TestVoteText(t *testing.T) {
	std := func(string) string { return defaultTexts["text_vote"] }
	old := func(string) string { return "Keep {what}? {link} {it}" } // a text of their own without {why}
	many := make([]asked, 12)
	for i := range many {
		many[i] = asked{Name: fmt.Sprint("T", i+1)}
	}
	for _, c := range []struct {
		f    func(string) string
		l    []asked
		want string
	}{
		{std, []asked{{"Hoppers", "watched it on 12 Apr 2026"}}, "Do you still want Hoppers? You watched it on 12 Apr 2026.\nPlease answer by "},
		{std, []asked{{"Hoppers", ""}}, "Do you still want Hoppers?\nPlease answer by "},
		{std, []asked{{"A", ""}, {"B", ""}}, "Do you still want A and B?\nPlease answer by "},
		{std, []asked{{"A", "requested it"}, {"B", ""}}, "Do you still want these 2 titles?\n• A: you requested it\n• B\nPlease answer by "},
		{std, many, "these 12 titles?\n• T1\n• T2\n• T3\n• T4\n• T5\n• T6\n• T7\n• T8\n• T9\n• T10\n• and 2 more\nPlease"},
		{old, []asked{{"A", "requested it"}, {"B", ""}}, "Keep A and B? LINK they"},
		{old, many, "Keep these 12 titles? LINK they"},
	} {
		if s := voteText(c.f, c.l, now(), "LINK"); !strings.Contains(s, c.want) {
			t.Errorf("got  %q\nwant %q", s, c.want)
		}
	}
}

// Several episodes of a season are one person watching it, on the day of the latest one.
func TestEpisodesCountOnce(t *testing.T) {
	a, w, d := library(t)
	ep := func(id string, days int) map[string]any {
		x := played(id, days, false, 1)
		x["Type"], x["SeriesId"], x["ParentIndexNumber"] = "Episode", "show1", 4
		return x
	}
	w.set(func() { d.others = map[string][]map[string]any{"k1": {ep("e3", 2), ep("e2", 3), ep("e1", 4)}} })
	sh, err := a.shelf(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	s4, _ := sh.find("season:900:4")
	if len(s4.Watched) != 1 || time.Since(time.Unix(s4.Watched[0].At, 0)).Hours() > 49 {
		t.Fatalf("%+v", s4.Watched)
	}
	if o, _ := hint(s4, 0); o != "1 other watched it recently" {
		t.Fatal(o)
	}
}

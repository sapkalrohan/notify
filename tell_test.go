package main

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

func form(page string) string {
	if m := regexp.MustCompile(`name="form" value="(\w+)"`).FindStringSubmatch(page); m != nil {
		return m[1]
	}
	return ""
}

func bodyOf(page string) string {
	if m := regexp.MustCompile(`(?s)<textarea[^>]*>(.*?)</textarea>`).FindStringSubmatch(page); m != nil {
		return m[1]
	}
	return ""
}

func keyOf(t *testing.T, page, target string) string {
	t.Helper()
	for _, li := range strings.Split(page, "<li>") {
		if strings.Contains(li, target) {
			if m := regexp.MustCompile(`name="n" value="([\d:]+)"`).FindStringSubmatch(li); m != nil {
				return m[1]
			}
		}
	}
	t.Fatalf("no line for %q in:\n%s", target, page)
	return ""
}

func TestTellAboutMovie(t *testing.T) {
	a, d := party(t) // kevin (…2222) watched movie 1 and movie 4, nora (…3210 and …6789) requested movie 1 and movie 2
	number(t, a, "nora", "919123456789")
	b := signIn(t, a)
	wa := &fakeSender{ready: true}
	has(t, b.do("GET", "/requests", nil).Body.String(), []string{`href="/movies"`, "/web/app.js?v=" + assetVersion()})
	list := b.do("GET", "/movies", nil).Body.String()
	has(t, list, []string{`href="/movies/1"`, `href="/movies/4"`, "<h2>Not here yet</h2>", "<summary>Show 1</summary>", `href="/movies/77"`, "Released, but not found yet"}, "Waiting for the movie")

	page := b.do("GET", "/movies/3", nil).Body.String()
	has(t, page, []string{"<h1>Movie 3</h1>", "WhatsApp …2222", "WhatsApp …3210", "WhatsApp …6789", "Send this to every number"}, " checked", "requested it", "watched it", "9222222222")
	if s := bodyOf(page); !regexp.MustCompile("^Movie 3 is ready to watch on Sapkalflix\\.\n" + link + "$").MatchString(s) {
		t.Fatalf("%q", s)
	}
	kevin, nora2 := keyOf(t, page, "…2222"), keyOf(t, page, "…6789")
	send := func(movie, text, once string, keys ...string) *url.Values {
		v := url.Values{"text": {text}, "form": {once}, "n": keys}
		b.do("POST", "/movies/"+movie, v)
		return &v
	}

	// one number of somebody with two, and nobody who wasn't ticked
	send("3", bodyOf(page), form(page), nora2)
	send("3", bodyOf(page), form(page), nora2) // pressed twice
	want(t, wa.all(a), `919123456789: Movie 3 is ready to watch on Sapkalflix\.\n`+link+`(\n\n.*)?`)
	has(t, b.do("GET", "/movies", nil).Body.String(), []string{"on its way to nora, WhatsApp …6789", "That was already sent"}, "…3210")
	page = b.do("GET", "/movies/3", nil).Body.String()
	if strings.Count(page, "Got a message about it just now") != 1 || !strings.Contains(strings.Split(page, "…6789")[0], "Got a message") {
		t.Fatal(page)
	}

	// several people, a changed text, and again to somebody who already got it
	send("3", "Movie night!\r\nhttps://vote.example/t/abc", form(page), kevin, nora2)
	want(t, wa.all(a), `919222222222: Movie night!\nhttps://vote\.example/t/abc(\n\n.*)?`, `919123456789: Movie night!\nhttps://vote\.example/t/abc`)

	// nothing ticked, an empty text or a made-up number: nothing goes out, and the page keeps what was typed
	r := b.do("POST", "/movies/3", url.Values{"text": {"My own words"}, "form": {"x1"}})
	has(t, r.Body.String(), []string{"Tick at least one number", "My own words"})
	r = b.do("POST", "/movies/3", url.Values{"text": {" "}, "form": {"x2"}, "n": {kevin}})
	has(t, r.Body.String(), []string{"empty or too long", `value="` + kevin + `" checked`})
	send("3", "hi", "x3", "999:0", "1:999")
	send("3", "hi", "", kevin)
	// not from another website, not without signing in, not on the public side
	if r := b.do("POST", "/movies/3", url.Values{"text": {"hi"}, "form": {"x4"}, "n": {kevin}}, "Sec-Fetch-Site", "cross-site"); r.Code != 403 {
		t.Fatal(r.Code)
	}
	out := &browser{t: t, h: a.panel.handler()}
	if r := out.do("POST", "/movies/3", url.Values{"text": {"hi"}, "form": {"x5"}, "n": {kevin}}); r.Header().Get("Location") != "/login" {
		t.Fatal(r.Code, r.Header())
	}
	if r := public(a, "GET", "/movies", nil); r.Code != 404 {
		t.Fatal(r.Code)
	}
	// not about something that can't be watched, or was deleted while the page was open
	send("77", "hi", "x6", kevin)
	delete(d.movie, 4)
	send("4", "hi", "x7", kevin)
	has(t, b.do("GET", "/movies", nil).Body.String(), []string{"Not here yet can&#39;t be watched right now, so nothing was sent", "isn&#39;t in Radarr any more"})
	// not to somebody who said STOP meanwhile
	a.heard("919222222222", "STOP")
	send("3", "hi", "x8", kevin)
	if l := wa.all(a); len(l) != 0 {
		t.Fatal("sent:", l)
	}

	// who requested or watched it is shown, and nothing about requests changed
	a.heard("919222222222", "START")
	a.forgetShelf()
	page = b.do("GET", "/movies/1", nil).Body.String()
	has(t, page, []string{"Requested it and watched it on ", "Watched it on "})
	var n int
	_ = a.st.db.QueryRow(`SELECT (SELECT count(*) FROM also_tell)+(SELECT count(*) FROM items WHERE tmdb=3)`).Scan(&n)
	if n != 0 || len(d.changes) != 0 {
		t.Fatal("telling people changed something else:", n, d.changes)
	}
	_, _ = a.st.db.Exec(`DELETE FROM outbox`)
	run(t, a)
	if l := box(t, a); len(l) != 0 {
		t.Fatal("the next check sent more:", l)
	}
}

func TestTellInTestModeAndByEmail(t *testing.T) {
	a, _ := party(t)
	b := signIn(t, a)
	wa, em := &fakeSender{ready: true}, &fakeSender{ready: true}
	page := b.do("GET", "/movies/3", nil).Body.String()
	kevin, nora := keyOf(t, page, "…2222"), keyOf(t, page, "…3210")
	_ = a.st.SetBool("test_mode", true)
	has(t, b.do("GET", "/movies/3", nil).Body.String(), []string{"Send a test, only to me"}, "data-confirm=\"Send this")
	b.do("POST", "/movies/3", url.Values{"text": {"hi"}, "form": {"y1"}, "n": {kevin, nora}})
	want(t, wa.all(a), `919000000001: \[Test\. Would go to kevin: WhatsApp …2222\]\nhi(\n\n.*)?`, `919000000001: \[Test\. Would go to nora: WhatsApp …3210\]\nhi`)
	_ = a.st.SetBool("test_mode", false)
	has(t, b.do("GET", "/movies/3", nil).Body.String(), []string{"goes to you instead"}, "Got a message") // a test isn't a message to them

	// WhatsApp doesn't work: the same text goes by email, once
	_, _ = a.st.db.Exec(`UPDATE people SET email='kevin@example.com',email_edited=1 WHERE name='kevin'`)
	b.do("POST", "/movies/3", url.Values{"text": {"hi"}, "form": {"y2"}, "n": {kevin}})
	_, _ = a.st.db.Exec(`UPDATE outbox SET queued_at=queued_at-1900`)
	wa.err = errors.New("timeout")
	wa.all(a)
	a.sendNext(t.Context(), "email", em, emailPatience)
	if len(em.got) != 1 || em.got[0] != "kevin@example.com: hi" {
		t.Fatal(em.got)
	}
	// somebody with only an email can be ticked too
	_, _ = a.st.db.Exec(`DELETE FROM numbers WHERE phone='919222222222'`)
	page = b.do("GET", "/movies/3", nil).Body.String()
	b.do("POST", "/movies/3", url.Values{"text": {bodyOf(page)}, "form": {form(page)}, "n": {keyOf(t, page, "<b>kevin</b>")}})
	if a.sendNext(t.Context(), "email", em, emailPatience); len(em.got) != 2 || !strings.HasPrefix(em.got[1], "kevin@example.com: Movie 3 is ready to watch") {
		t.Fatal(em.got)
	}
}

func TestTellWhenItComesByItselfOrAppsAreDown(t *testing.T) {
	a, _ := party(t)
	b := signIn(t, a)
	_, _ = a.st.db.Exec(`UPDATE items SET state='open' WHERE kind='movie' AND tmdb=2`)
	page := b.do("GET", "/movies/2", nil).Body.String()
	if strings.Count(page, "ets a message by itself at the next check") != 1 {
		t.Fatal(page)
	}
	_ = a.st.Set("radarr_url", "http://127.0.0.1:1")
	has(t, b.do("GET", "/movies", nil).Body.String(), []string{"Couldn&#39;t get the movies just now", "reach Radarr"}, "Radarr has no movies")
	if r := b.do("POST", "/movies/2", url.Values{"text": {"hi"}, "form": {"z"}, "n": {keyOf(t, page, "…3210")}}); r.Code != 303 || len(box(t, a)) != 0 {
		t.Fatal(r.Code, box(t, a))
	}
}

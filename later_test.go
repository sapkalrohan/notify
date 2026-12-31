package main

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// wanted is the library with a few movies that aren't here yet: rohan requested movie 5, nobody requested movie 6, and
// Radarr has stopped looking for movie 9.
func wanted(t *testing.T) (*App, *world, *disk, *browser) {
	t.Helper()
	a, w, d := library(t)
	number(t, a, "kevin", "919222222222")
	number(t, a, "nora", "919123456789")
	film := func(id int, looking bool) map[string]any {
		return map[string]any{"id": id + 1000, "title": fmt.Sprint("Movie ", id), "year": 2000 + id, "tmdbId": id, "hasFile": false, "monitored": looking, "isAvailable": looking}
	}
	w.set(func() {
		w.reqs = append(w.reqs, movieReq(110, 1, 5, 2, 3))
		d.more = []map[string]any{film(9, false), film(6, true), film(5, true)}
	})
	run(t, a)
	_, _ = a.st.db.Exec(`DELETE FROM outbox`)
	return a, w, d, signIn(t, a)
}

func arrive(w *world, d *disk, tmdb int64) {
	w.set(func() {
		w.movies[tmdb], w.radarr[tmdb]["hasFile"] = fmt.Sprint("m", tmdb), true
		for _, m := range d.more {
			if m["tmdbId"] == int(tmdb) {
				m["hasFile"] = true
			}
		}
	})
}

func later(b *browser, movie, text string, keys ...string) string {
	r := b.do("POST", "/movies/"+movie, url.Values{"later": {"1"}, "form": {randomCode(12)}, "text": {text}, "n": keys})
	if r.Code == 303 {
		return b.do("GET", r.Header().Get("Location"), nil).Body.String()
	}
	return r.Body.String()
}

const soonText = "Movie 5 is ready to watch on Sapkalflix.\n{link}"

func TestTellWhenItIsHere(t *testing.T) {
	a, w, d, b := wanted(t)
	wa := &fakeSender{ready: true}
	list := b.do("GET", "/movies", nil).Body.String()
	has(t, list, []string{"<h2>Not here yet</h2>", "<summary>3 more</summary>", `href="/movies/5"`, "Movie 5 (2005)", "Requested by rohan · Released, but not found yet", "Radarr isn&#39;t looking for it"}, "Waiting for the movie")
	at := func(s string) int { return strings.Index(list, "<b>"+s) }
	if !(at("Movie 5") < at("Movie 6") && at("Movie 6") < at("Not here yet") && at("Not here yet") < at("Movie 9") && at("Movie 9") < at("Movie 1 ")+at("Movie 1<")+1) {
		t.Fatal("wrong order: requested, looked for, not looked for, here", at("Movie 5"), at("Movie 6"), at("Not here yet"), at("Movie 9"))
	}
	has(t, b.do("GET", "/movies/9", nil).Body.String(), []string{"it may never come"})

	page := b.do("GET", "/movies/5", nil).Body.String()
	has(t, page, []string{"Released, but not found yet. Whoever you tick", "{link} becomes the link", "Tell them when it's here", "WhatsApp …3210", "WhatsApp …6789"}, "it may never come", "data-confirm", "/t/")
	if s := bodyOf(page); s != soonText {
		t.Fatalf("%q", s)
	}
	rohan, kevin, nora2 := keyOf(t, page, "<b>rohan</b>"), keyOf(t, page, "…2222"), keyOf(t, page, "…6789")
	has(t, page, []string{`value="` + rohan + `" checked disabled`, "Requested it, so a message comes anyway", `value="` + kevin + `">`})
	has(t, later(b, "5", soonText, kevin, nora2), []string{"As soon as Movie 5 can be watched, the message goes to kevin, WhatsApp …2222; nora, WhatsApp …6789",
		"Waiting for the movie", "For kevin, WhatsApp …2222; nora, WhatsApp …6789 · Released, but not found yet", "<summary>Show 3</summary>"}, "…3210", "Requested by rohan")

	// it also shows on the request's page
	it, _ := a.st.Items(`WHERE tmdb=5`)
	has(t, b.do("GET", fmt.Sprint("/requests/", it[0].ID), nil).Body.String(), []string{"added by you", "WhatsApp …6789", `<a class="button" href="/movies/5">Change</a>`}, ">kevin</option>", ">nora</option>", "…3210")

	run(t, a)
	run(t, a)
	want(t, wa.all(a)) // nothing while it isn't here
	arrive(w, d, 5)
	has(t, b.do("GET", "/movies", nil).Body.String(), []string{"It&#39;s here, the message goes out at the next check"})
	has(t, b.do("GET", "/movies/5", nil).Body.String(), []string{"Gets a message by itself at the next check"})
	run(t, a)
	run(t, a)
	is := `: Movie 5 is ready to watch on Sapkalflix\.\n` + link + `(\n\n.*)?`
	got := wa.all(a)
	want(t, got, "919000000001"+is, "919222222222"+is, "919123456789"+is)
	var to string
	if _ = a.st.db.QueryRow(`SELECT jellyfin_id FROM links WHERE code=?`, got[1][strings.Index(got[1], "/t/")+3:][:7]).Scan(&to); to != "m5" {
		t.Fatal("the link leads to", to)
	}
	has(t, b.do("GET", "/movies", nil).Body.String(), []string{"Movie 5 (2005)", "<summary>Show 3</summary>"}, "Waiting for the movie")
	if n := len(d.changes); n != 0 {
		t.Fatal("something else was changed:", d.changes)
	}
}

func TestChangeOrCancelBeforeItIsHere(t *testing.T) {
	a, w, d, b := wanted(t)
	page := b.do("GET", "/movies/6", nil).Body.String()
	kevin, nora := keyOf(t, page, "…2222"), keyOf(t, page, "…3210")
	has(t, page, nil, "checked")
	later(b, "6", "Look, {title}!\r\n{link}", kevin)
	page = b.do("GET", "/movies/6", nil).Body.String()
	has(t, page, []string{`value="` + kevin + `" checked`, `value="` + nora + `">`, ">Save<"})
	if s := bodyOf(page); s != "Look, {title}!\n{link}" {
		t.Fatalf("%q", s)
	}
	// a text that wouldn't work is refused, what was typed and ticked stays, and what was saved before too
	for text, why := range map[string]string{"no link in it": "Keep {link} in the text", "{who} {link}": "{who} isn&#39;t something", "": "can&#39;t be empty", strings.Repeat("a", 3001) + "{link}": "too long"} {
		has(t, later(b, "6", text, nora), []string{why, `value="` + nora + `" checked`, ">" + text + "</textarea>"})
	}
	has(t, later(b, "6", "x {link}", "999:0", "1:999"), []string{"Tick at least one number"})
	has(t, later(b, "5", "x {link}"), []string{"Tick at least one number", ">x {link}</textarea>"})
	has(t, b.do("GET", "/movies", nil).Body.String(), []string{"For kevin, WhatsApp …2222 ·"}, "For nora")

	has(t, later(b, "6", "{title} is here: {link}", nora), []string{"For nora, WhatsApp …3210 ·"}, "kevin")
	arrive(w, d, 6)
	run(t, a)
	wa := &fakeSender{ready: true}
	want(t, wa.all(a), `919876543210: Movie 6 is here: `+link+`(\n\n.*)?`)

	// the Cancel button, and unticking everybody
	for _, how := range []func() string{
		func() string { b.do("POST", "/movies/9/cancel", nil); return b.do("GET", "/movies", nil).Body.String() },
		func() string { return later(b, "9", "{link}") },
	} {
		later(b, "9", "{link}", kevin, nora)
		has(t, how(), []string{"Cancelled, nobody waits"}, "Waiting for the movie")
	}
	arrive(w, d, 9)
	run(t, a)
	want(t, wa.all(a))
}

func TestNobodyHearsTwice(t *testing.T) {
	a, w, d, b := wanted(t)
	wa := &fakeSender{ready: true}
	page := b.do("GET", "/movies/5", nil).Body.String()
	kevin, nora := keyOf(t, page, "…2222"), keyOf(t, page, "…3210")
	later(b, "5", soonText, kevin, nora)
	// nora requests it herself, and kevin is added on the request's page
	w.set(func() { w.reqs = append(w.reqs, movieReq(111, 2, 5, 2, 3)) })
	it, _ := a.st.Items(`WHERE tmdb=5`)
	b.do("POST", fmt.Sprint("/requests/", it[0].ID, "/tell"), url.Values{"person": {strings.Split(kevin, ":")[0]}})
	run(t, a)
	has(t, b.do("GET", "/movies/5", nil).Body.String(), []string{"Added on the request&#39;s page, so a message comes anyway"})
	arrive(w, d, 5)
	run(t, a)
	is := `: Movie 5 is ready.*`
	want(t, wa.all(a), "919000000001"+is, "919222222222"+is, "919876543210"+is, "919123456789"+is)

	// the admin is quicker than the next check
	later(b, "6", "{link}", kevin, nora)
	arrive(w, d, 6)
	b.do("POST", "/movies/6", url.Values{"text": {"by hand"}, "form": {"x"}, "n": {kevin}})
	run(t, a)
	want(t, wa.all(a), `919222222222: by hand`, `919876543210: `+link)

	// it arrives while the page is open: the message goes out at once, also when the button is pressed twice
	arrive(w, d, 9)
	has(t, later(b, "9", "now {link}", kevin), []string{"Movie 9 is here already, so the message goes out now"}, "Waiting for the movie")
	later(b, "9", "now {link}", kevin)
	want(t, wa.all(a), `919222222222: now `+link)
	run(t, a)
	want(t, wa.all(a))

	// gone and back again much later: whoever is ticked then hears about it again
	_, _ = a.st.db.Exec(`UPDATE outbox SET created=created-90000, dedupe=dedupe||'|long ago'`)
	w.set(func() { delete(w.movies, 9) })
	later(b, "9", "again {link}", kevin)
	arrive(w, d, 9)
	run(t, a)
	want(t, wa.all(a), `919222222222: again `+link)
}

func TestWaitingPeopleChange(t *testing.T) {
	a, w, d, b := wanted(t)
	wa, em := &fakeSender{ready: true}, &fakeSender{ready: true}
	page := b.do("GET", "/movies/6", nil).Body.String()
	kevin, nora, nora2 := keyOf(t, page, "…2222"), keyOf(t, page, "…3210"), keyOf(t, page, "…6789")

	// STOP from one of two numbers: the other one still hears about it. From the only one: you see that it didn't work
	later(b, "6", "{link}", kevin, nora, nora2)
	a.heard("919222222222", "STOP")
	a.heard("919876543210", "STOP")
	has(t, b.do("GET", "/movies", nil).Body.String(), []string{"For nora, WhatsApp …6789; kevin, who can&#39;t be reached any more ·"})
	arrive(w, d, 6)
	run(t, a)
	want(t, wa.all(a), `919123456789: `+link+`(\n\n.*)?`)
	want(t, box(t, a), `nora\|whatsapp\|sent.*`, `kevin\|none\|failed.*`)
	has(t, b.do("GET", "/messages", nil).Body.String(), []string{"No number or email to send to"})

	// somebody with only an email who gets a number later
	_, _ = a.st.db.Exec(`DELETE FROM numbers WHERE phone='919222222222'`)
	_, _ = a.st.db.Exec(`UPDATE people SET email='kevin@example.com',email_edited=1 WHERE name='kevin'`)
	mail := keyOf(t, b.do("GET", "/movies/5", nil).Body.String(), "<b>kevin</b>")
	has(t, later(b, "5", soonText, mail), []string{"For kevin, email ·"})
	arrive(w, d, 5)
	run(t, a)
	for a.sendNext(t.Context(), "email", em, emailPatience) {
	}
	if len(em.got) != 1 || !strings.HasPrefix(em.got[0], "kevin@example.com: Movie 5 is ready") {
		t.Fatal(em.got)
	}
	later(b, "9", "{link}", mail)
	number(t, a, "kevin", "919333333333")
	wa.all(a)
	arrive(w, d, 9)
	run(t, a)
	want(t, wa.all(a), `919333333333: `+link+`(\n\n.*)?`)
}

func TestWaitingInTestModeOrWhenAppsAreDown(t *testing.T) {
	a, w, d, b := wanted(t)
	wa := &fakeSender{ready: true}
	kevin := keyOf(t, b.do("GET", "/movies/6", nil).Body.String(), "…2222")
	later(b, "6", "{link}", kevin)
	arrive(w, d, 6)
	for _, app := range []string{"/sonarr", "/jf/Items", "/seerr"} { // nothing is decided, and nothing is lost
		w.set(func() { w.broken = app })
		if a.cycle(t.Context()) == nil {
			t.Fatal(app)
		}
	}
	want(t, box(t, a))
	w.set(func() { w.broken = "/radarr" }) // the list still shows who waits, and Cancel works
	has(t, b.do("GET", "/movies", nil).Body.String(), []string{"Couldn&#39;t get the movies just now", "<b>Movie 6</b>", "For kevin, WhatsApp …2222</span>"}, "Radarr has no movies")
	b.do("POST", "/movies/6/cancel", nil)
	has(t, b.do("GET", "/movies", nil).Body.String(), []string{"Cancelled"}, "Movie 6")
	w.set(func() { w.broken = "" })
	run(t, a)
	want(t, box(t, a))

	_ = a.st.SetBool("test_mode", true)
	has(t, later(b, "5", soonText, kevin), []string{"that message goes to you instead", "For kevin"})
	arrive(w, d, 5)
	run(t, a)
	run(t, a)
	want(t, wa.all(a), `919000000001: \[Test\. Would go to rohan: .*\]\nMovie 5 is ready.*`, `919000000001: \[Test\. Would go to kevin: WhatsApp …2222\]\nMovie 5 is ready.*`)
}

func TestWaitingWithoutRadarrOrAmongMany(t *testing.T) {
	a, w, d, b := wanted(t)
	wa := &fakeSender{ready: true}
	// requested but not approved, so Radarr doesn't know it
	w.set(func() { delete(w.radarr, 8); w.reqs = append(w.reqs, movieReq(112, 2, 8, 1, 2)) })
	run(t, a)
	has(t, b.do("GET", "/movies", nil).Body.String(), []string{"<b>Looked up in Seerr</b>", "Requested by nora · Waiting for your approval in Seerr"})
	kevin := keyOf(t, b.do("GET", "/movies/8", nil).Body.String(), "…2222")
	later(b, "8", "{title}: {link}", kevin)
	// taken out of Radarr after somebody was ticked. It is still sent if the movie turns up
	later(b, "6", "{title}: {link}", kevin)
	w.set(func() { d.more = d.more[:1] })
	has(t, b.do("GET", "/movies", nil).Body.String(), []string{"<b>Movie 6</b>", "Not in Radarr any more"})
	has(t, b.do("GET", "/movies/6", nil).Body.String(), []string{"Not in Radarr any more. As long as that stays so, it may never come."})
	// nora's requests finish all at once and wait for approval. What was ticked by hand doesn't
	w.set(func() {
		w.radarr[8] = map[string]any{"title": "Movie 8", "monitored": true, "isAvailable": true, "hasFile": true}
		for i := int64(20); i < 26; i++ {
			w.reqs = append(w.reqs, movieReq(int(200+i), 2, i, 2, 3))
			w.movies[i] = fmt.Sprint("m", i)
			w.radarr[i] = map[string]any{"title": fmt.Sprint("Movie ", i), "hasFile": true}
		}
		w.movies[8], w.movies[6] = "m8", "m6"
	})
	run(t, a)
	want(t, wa.all(a), `919222222222: Movie 6: `+link+`(\n\n.*)?`, `919222222222: Looked up in Seerr: `+link)
	var held int
	if _ = a.st.db.QueryRow(`SELECT count(*) FROM outbox WHERE status='held'`).Scan(&held); held != 14 { // 7 movies on 2 numbers
		t.Fatal(held)
	}
}

func TestWaitingNeedsTheAdmin(t *testing.T) {
	a, w, d, b := wanted(t)
	w.set(func() { d.more[1]["title"] = `<script>alert(1)</script>"&` })
	page := b.do("GET", "/movies/6", nil).Body.String()
	kevin := keyOf(t, page, "…2222")
	f := url.Values{"later": {"1"}, "text": {bodyOf(page)}, "n": {kevin}}
	if r := b.do("POST", "/movies/6", f, "Sec-Fetch-Site", "cross-site"); r.Code != 403 {
		t.Fatal(r.Code)
	}
	out := &browser{t: t, h: a.panel.handler()}
	for _, p := range []string{"/movies/6", "/movies/6/cancel"} {
		if r := out.do("POST", p, f); r.Header().Get("Location") != "/login" {
			t.Fatal(p, r.Code)
		}
		if r := public(a, "POST", p, nil); r.Code != 404 && r.Code != 405 && r.Code != 403 {
			t.Fatal(p, r.Code)
		}
	}
	var n int
	if _ = a.st.db.QueryRow(`SELECT count(*) FROM waits`).Scan(&n); n != 0 {
		t.Fatal(n)
	}
	later(b, "6", "{link}", kevin)
	has(t, page+b.do("GET", "/movies", nil).Body.String(), []string{"&lt;script&gt;alert(1)"}, "<script>alert(1)")
	// a person who is deleted takes the waiting message along
	_, _ = a.st.db.Exec(`DELETE FROM people WHERE name='kevin'`)
	if _ = a.st.db.QueryRow(`SELECT count(*) FROM waits`).Scan(&n); n != 0 {
		t.Fatal(n)
	}
}

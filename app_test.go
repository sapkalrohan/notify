package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// world is a small stand-in for Jellyfin, Seerr, Sonarr and Radarr.
type world struct {
	mu       sync.Mutex
	movies   map[int64]string         // tmdb -> Jellyfin id
	episodes map[int]int              // season -> playable episodes of the one show
	sonarr   map[int][3]int           // season -> total, aired, have
	radarr   map[int64]map[string]any // tmdb -> movie
	reqs     []map[string]any
	seasons  []map[string]any // Seerr's per-season status
	shows    []any            // the shows in Jellyfin, if not the usual one
	broken   string
	extra    func(http.ResponseWriter, *http.Request) bool // more stand-ins, asked first
	pass     string
	heads    []string // how Jellyfin was asked who somebody is
}

const jfAdmin = "aaaaaaaabbbbccccddddeeeeeeeeeeee"

func (w *world) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := func(v any) { _ = json.NewEncoder(rw).Encode(v) }
	p := r.URL.Path
	if w.broken != "" && strings.HasPrefix(p, w.broken) {
		http.Error(rw, "down", 500)
		return
	}
	if w.extra != nil && w.extra(rw, r) {
		return
	}
	n := func(k string) (x int64) { fmt.Sscan(r.URL.Query().Get(k), &x); return }
	switch {
	case p == "/jf/Users/AuthenticateByName":
		var b struct{ Username, Pw string }
		_ = json.NewDecoder(r.Body).Decode(&b)
		if id := map[string]string{"nora": "b1", "kevin": "k1", "stranger": "zz"}[strings.ToLower(b.Username)]; id != "" && b.Pw == strings.ToLower(b.Username)+"pass" {
			out(map[string]any{"AccessToken": "tok-" + id, "User": map[string]any{"Id": id, "Name": b.Username}})
			return
		}
		if b.Pw != w.pass {
			http.Error(rw, "no", 401)
			return
		}
		out(map[string]any{"AccessToken": "tok-admin", "User": map[string]any{"Id": jfAdmin, "Name": "rohan", "Policy": map[string]any{"IsAdministrator": true}}})
	case p == "/jf/Users/Me":
		w.heads = append(w.heads, r.Header.Get("Authorization"))
		id := map[string]string{"noraTokenNoraToken": "b1", "kevinTokenKevinToken": "k1", "adminTokenAdminToken": jfAdmin, "strangerTokenStranger": "zz"}[strings.Trim(strings.TrimPrefix(r.Header.Get("Authorization"), "MediaBrowser Token="), `"`)]
		if id == "" {
			http.Error(rw, "no", 401)
			return
		}
		out(map[string]any{"Id": id})
	case p == "/jf/Auth/Keys" && r.Method == "GET":
		out(map[string]any{"Items": []any{map[string]any{"AppName": "notify", "AccessToken": "SECRET-jf"}}})
	case p == "/jf/System/Info/Public":
		out(map[string]any{"Id": "server1"})
	case p == "/jf/Sessions/Logout":
	case p == "/jf/Users":
		out([]any{map[string]any{"Id": jfAdmin, "Name": "rohan"}, map[string]any{"Id": "b1", "Name": "nora"}, map[string]any{"Id": "k1", "Name": "kevin"}})
	case p == "/jf/Items":
		items := []any{map[string]any{"Id": "show1", "Type": "Series", "ProviderIds": map[string]string{"Tvdb": "900", "Tmdb": "90"}}}
		if w.shows != nil {
			items = append([]any{}, w.shows...)
		}
		for t, id := range w.movies {
			items = append(items, map[string]any{"Id": id, "Type": "Movie", "ProviderIds": map[string]string{"Tmdb": fmt.Sprint(t)}})
		}
		out(map[string]any{"Items": items})
	case p == "/jf/Shows/show1/Seasons":
		var l []any
		for s, e := range w.episodes {
			if e > 0 {
				l = append(l, map[string]any{"Id": fmt.Sprint("season", s), "IndexNumber": s})
			}
		}
		out(map[string]any{"Items": l})
	case p == "/jf/Shows/show1/Episodes":
		var l []any
		for i := 1; i <= w.episodes[int(n("season"))]; i++ {
			l = append(l, map[string]any{"Id": fmt.Sprint("e", i), "IndexNumber": i, "LocationType": "FileSystem"})
		}
		l = append(l, map[string]any{"Id": "ghost", "IndexNumber": 99, "LocationType": "Virtual"})
		out(map[string]any{"Items": l})
	case p == "/seerr/api/v1/auth/jellyfin":
		http.SetCookie(rw, &http.Cookie{Name: "connect.sid", Value: "x", Path: "/"})
		out(map[string]any{})
	case p == "/seerr/api/v1/auth/logout":
	case p == "/seerr/api/v1/settings/main":
		out(map[string]any{"apiKey": "SECRET-seerr"})
	case p == "/seerr/api/v1/settings/sonarr", p == "/seerr/api/v1/settings/radarr":
		k := p[strings.LastIndex(p, "/")+1:]
		u, _ := url.Parse("http://" + r.Host)
		var port int
		fmt.Sscan(u.Port(), &port)
		out([]any{map[string]any{"hostname": u.Hostname(), "port": port, "apiKey": "SECRET-" + k, "baseUrl": "/" + k, "isDefault": true}})
	case p == "/seerr/api/v1/user":
		out(map[string]any{"pageInfo": map[string]any{"results": 4}, "results": []any{
			map[string]any{"id": 1, "jellyfinUsername": "rohan", "jellyfinUserId": jfAdmin, "email": "rohan@example.com", "requestCount": 40},
			map[string]any{"id": 2, "jellyfinUsername": "nora", "jellyfinUserId": "b1", "email": "nora", "requestCount": 5},
			map[string]any{"id": 13, "displayName": "carol", "jellyfinUserId": "gone", "requestCount": 0},
			map[string]any{"id": 15, "displayName": "dora2", "requestCount": 0}}})
	case p == "/seerr/api/v1/request":
		skip := int(n("skip"))
		out(map[string]any{"pageInfo": map[string]any{"results": len(w.reqs)}, "results": w.reqs[min(skip, len(w.reqs)):min(skip+2, len(w.reqs))]}) // small pages on purpose
	case strings.HasPrefix(p, "/seerr/api/v1/request/"):
		for _, q := range w.reqs {
			if fmt.Sprint(q["id"]) == p[len("/seerr/api/v1/request/"):] {
				c := map[string]any{}
				for k, v := range q {
					c[k] = v
				}
				m := map[string]any{"seasons": w.seasons}
				for k, v := range q["media"].(map[string]any) {
					m[k] = v
				}
				c["media"] = m
				out(c)
				return
			}
		}
		http.NotFound(rw, r)
	case strings.HasPrefix(p, "/seerr/api/v1/movie/"):
		out(map[string]any{"title": "Looked up in Seerr"})
	case p == "/sonarr/api/v3/system/status", p == "/radarr/api/v3/system/status":
		out(map[string]any{"version": "9.9"})
	case p == "/sonarr/api/v3/series":
		if n("tvdbId") != 900 {
			out([]any{})
			return
		}
		out([]any{map[string]any{"id": 7, "title": "The Young Offenders", "tmdbId": 64, "imdbId": "tt0000064", "seasons": []any{map[string]any{"seasonNumber": 0}, map[string]any{"seasonNumber": 4}, map[string]any{"seasonNumber": 5}}}})
	case p == "/sonarr/api/v3/episode":
		var l []any
		for s, c := range w.sonarr {
			for i := 0; i < c[0]; i++ {
				at := time.Now().Add(-48 * time.Hour)
				if i >= c[1] {
					at = time.Now().Add(48 * time.Hour)
				}
				l = append(l, map[string]any{"seasonNumber": s, "hasFile": i < c[2], "airDateUtc": at})
			}
		}
		out(l)
	case p == "/radarr/api/v3/movie":
		if m, ok := w.radarr[n("tmdbId")]; ok {
			out([]any{m})
		} else {
			out([]any{})
		}
	default:
		http.NotFound(rw, r)
	}
}

func (w *world) set(f func()) { w.mu.Lock(); defer w.mu.Unlock(); f() }

func movieReq(id, user int, tmdb int64, status, media int) map[string]any {
	return map[string]any{"id": id, "status": status, "type": "movie", "createdAt": "2026-12-01T10:00:00.000Z", "requestedBy": map[string]any{"id": user},
		"media": map[string]any{"id": tmdb, "tmdbId": tmdb, "status": media}}
}

func showReq(id, user, status, media int, seasons ...int) map[string]any {
	var s []any
	for _, x := range seasons {
		s = append(s, map[string]any{"seasonNumber": x, "status": 2})
	}
	return map[string]any{"id": id, "status": status, "type": "tv", "createdAt": "2026-12-01T10:00:00.000Z", "requestedBy": map[string]any{"id": user}, "seasons": s,
		"media": map[string]any{"id": 90, "tmdbId": 90, "tvdbId": 900, "status": media}}
}

func setup(t *testing.T) (*App, *world) {
	t.Helper()
	w := &world{movies: map[int64]string{1: "m1"}, episodes: map[int]int{4: 6, 5: 4}, sonarr: map[int][3]int{0: {3, 3, 0}, 4: {6, 6, 6}, 5: {6, 6, 4}},
		radarr: map[int64]map[string]any{}, pass: "right"}
	for _, i := range []int64{1, 2, 3, 4, 5, 6, 7, 8, 9} {
		w.radarr[i] = map[string]any{"title": fmt.Sprint("Movie ", i), "monitored": true, "isAvailable": true, "hasFile": i == 1}
	}
	// 100 was finished long ago, 101 is in Jellyfin although Seerr never closed it, 102 and 103 are open
	w.reqs = []map[string]any{movieReq(100, 2, 1, 5, 5), movieReq(101, 2, 1, 2, 5), movieReq(102, 2, 2, 2, 3), showReq(103, 2, 2, 4, 0, 4, 5)}
	srv := httptest.NewServer(w)
	t.Cleanup(srv.Close)
	a, err := newApp(Config{StateDir: t.TempDir(), AdminUser: "rohan", PanelURL: "https://notify.example", PublicURL: "https://vote.example", WatchURL: "https://watch.example",
		JellyfinURL: srv.URL + "/jf", SeerrURL: srv.URL + "/seerr", SonarrURL: srv.URL + "/sonarr", RadarrURL: srv.URL + "/radarr", QBitURL: srv.URL + "/qb", VoteURL: "https://vote.example", Every: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.st.db.Close() })
	if a.wa, err = newWhatsApp(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if err := a.wa.start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return a, w
}

func connect(t *testing.T, a *App) {
	t.Helper()
	for _, k := range []string{"jellyfin", "seerr", "sonarr", "radarr"} {
		if err := a.st.SetSecret(k+"_key", "SECRET-"+k); err != nil {
			t.Fatal(err)
		}
	}
	_ = a.st.Set("jellyfin_admin_id", jfAdmin)
	_ = a.st.Set("jellyfin_server", "server1")
}

func live(t *testing.T, a *App) { // connected, first look done, real people reachable, test mode off
	t.Helper()
	connect(t, a)
	run(t, a)
	_ = a.st.SetBool("test_mode", false)
	number(t, a, "nora", "919876543210")
	number(t, a, "rohan", "919000000001")
}

func number(t *testing.T, a *App, name, phone string) {
	t.Helper()
	if _, err := a.st.db.Exec(`INSERT INTO numbers(person_id,phone,on_whatsapp,jid) SELECT id,?,1,? FROM people WHERE name=?`, phone, phone+"@s.whatsapp.net", name); err != nil {
		t.Fatal(err)
	}
}

func run(t *testing.T, a *App) {
	t.Helper()
	if err := a.cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func box(t *testing.T, a *App) (out []string) {
	t.Helper()
	rows, err := a.st.db.Query(`SELECT intended,channel,status,body FROM outbox ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var i, c, s, b string
		_ = rows.Scan(&i, &c, &s, &b)
		out = append(out, i+"|"+c+"|"+s+"|"+b)
	}
	return
}

func want(t *testing.T, got []string, pats ...string) {
	t.Helper()
	if len(got) != len(pats) {
		t.Fatalf("got %d messages, want %d:\n%s", len(got), len(pats), strings.Join(got, "\n---\n"))
	}
	for i, p := range pats {
		if !regexp.MustCompile("(?s)^" + p + "$").MatchString(got[i]) {
			t.Errorf("message %d:\n got %q\nwant %q", i, got[i], p)
		}
	}
}

const link = `https://vote\.example/t/[a-z2-9]{7}`

func TestFirstLookAnnouncesNothing(t *testing.T) {
	a, _ := setup(t)
	connect(t, a)
	run(t, a)
	run(t, a)
	want(t, box(t, a))
	open, _ := a.st.Items(`WHERE state='open' ORDER BY request_id, season`)
	var s []string
	for _, i := range open {
		s = append(s, fmt.Sprintf("%s %d/%d %s", showName(i), i.Have, i.Total, i.Reason))
	}
	got := strings.Join(s, "\n")
	exp := "Movie 2 0/0 Released, but not found yet\nThe Young Offenders specials 0/3 3 of 3 aired episodes missing\nThe Young Offenders season 5 4/6 2 of 6 aired episodes missing"
	if got != exp {
		t.Fatalf("open list:\n%s", got)
	}
	l, _ := a.st.People("ORDER BY id")
	who := ""
	for _, p := range l {
		who += fmt.Sprintf("%s admin=%v hidden=%v email=%q;", p.Name, p.IsAdmin, p.Hidden, p.Email)
	}
	if who != `rohan admin=true hidden=false email="rohan@example.com";nora admin=false hidden=false email="";kevin admin=false hidden=false email="";carol admin=false hidden=true email="";dora2 admin=false hidden=true email="";` {
		t.Fatal(who)
	}
}

// Seerr and Jellyfin can file the same show under different TMDB numbers, without a TVDB number in
// Jellyfin. Sonarr's own numbers then connect the two.
func TestShowFoundByOtherNumbers(t *testing.T) {
	other := map[string]any{"Id": "othershow", "Type": "Series", "ProviderIds": map[string]string{"Tmdb": "90"}}
	for name, ids := range map[string]map[string]string{"tmdb": {"Tmdb": "64"}, "imdb": {"Imdb": "tt0000064"}} {
		t.Run(name, func(t *testing.T) {
			a, w := setup(t)
			w.set(func() { w.shows = []any{other, map[string]any{"Id": "show1", "Type": "Series", "ProviderIds": ids}} })
			connect(t, a)
			run(t, a)
			l, _ := a.st.Items(`WHERE kind='season' AND season=5`)
			if len(l) != 1 || l[0].Have != 4 || l[0].JellyfinID != "season5" {
				t.Fatalf("season 5 not found in Jellyfin: %+v", l)
			}
		})
	}
}

func TestAnnouncedOnceWhenFulfilled(t *testing.T) {
	a, w := setup(t)
	live(t, a)
	w.set(func() { w.sonarr[5] = [3]int{6, 6, 6} }) // downloaded, Jellyfin hasn't seen it yet
	run(t, a)
	want(t, box(t, a))
	w.set(func() { w.episodes[5] = 6; w.movies[2] = "m2" })
	run(t, a)
	exp := []string{`nora\|whatsapp\|queued\|Movie 2 is ready to watch on Sapkalflix\.\n` + link,
		`nora\|whatsapp\|queued\|The Young Offenders season 5 is ready \(6 episodes\)\.\n` + link}
	want(t, box(t, a), exp...)
	for range 3 {
		run(t, a)
	}
	want(t, box(t, a), exp...)
}

func TestSeasonsTogetherAndStillComing(t *testing.T) {
	a, w := setup(t)
	live(t, a)
	w.set(func() {
		w.sonarr[1], w.sonarr[2], w.sonarr[3] = [3]int{3, 3, 3}, [3]int{4, 4, 4}, [3]int{8, 2, 2}
		w.episodes[1], w.episodes[2], w.episodes[3] = 3, 4, 2
		w.reqs = append(w.reqs, showReq(104, 1, 2, 4, 1, 2, 3, 5))
	})
	run(t, a)
	// nora requested other seasons of it, so nora hears about these too
	both := `The Young Offenders seasons 1 and 2 are ready \(7 episodes\)\. Season 5 is still coming\.\n` + link
	airing := `The Young Offenders season 3: 2 of 8 episodes are ready\. New ones are added as they air\. Season 5 is still coming\.\n` + link
	want(t, box(t, a), `rohan\|whatsapp\|queued\|`+both, `rohan\|whatsapp\|queued\|`+airing, `nora\|whatsapp\|queued\|`+both, `nora\|whatsapp\|queued\|`+airing)
}

func TestEveryoneWhoRequestedTheShow(t *testing.T) {
	const s5 = `The Young Offenders season 5 is ready \(6 episodes\)\.\n` + link
	five := func(w *world) { w.sonarr[5], w.episodes[5] = [3]int{6, 6, 6}, 6 }
	early := func(t *testing.T, more ...map[string]any) (*App, *world) { // rohan requested season 4 long ago, nora waits for season 5
		a, w := setup(t)
		w.set(func() { w.reqs = append(append(w.reqs, showReq(90, 1, 5, 5, 4)), more...) })
		live(t, a)
		return a, w
	}
	t.Run("both are told once", func(t *testing.T) {
		a, w := early(t)
		w.set(func() { five(w) })
		run(t, a)
		run(t, a)
		want(t, box(t, a), `nora\|whatsapp\|queued\|`+s5, `rohan\|whatsapp\|queued\|`+s5)
	})
	t.Run("both requested the same season", func(t *testing.T) {
		a, w := early(t, showReq(191, 1, 2, 4, 5))
		w.set(func() { five(w) })
		run(t, a)
		want(t, box(t, a), `nora\|whatsapp\|queued\|`+s5, `rohan\|whatsapp\|queued\|`+s5)
	})
	t.Run("different seasons at the same moment", func(t *testing.T) {
		a, w := early(t, showReq(192, 1, 2, 4, 6))
		w.set(func() { five(w); w.sonarr[6], w.episodes[6] = [3]int{2, 2, 2}, 2 })
		run(t, a)
		m := `The Young Offenders seasons 5 and 6 are ready \(8 episodes\)\.\n` + link
		want(t, box(t, a), `nora\|whatsapp\|queued\|`+m, `rohan\|whatsapp\|queued\|`+m)
	})
	for name, change := range map[string]string{
		"not for a declined request": `UPDATE items SET state='declined' WHERE request_id=90`,
		"not for hidden people":      `UPDATE people SET hidden=1 WHERE name='rohan'`,
	} {
		t.Run(name, func(t *testing.T) {
			a, w := early(t)
			if _, err := a.st.db.Exec(change); err != nil {
				t.Fatal(err)
			}
			w.set(func() { five(w) })
			run(t, a)
			want(t, box(t, a), `nora\|whatsapp\|queued\|`+s5)
		})
	}
	t.Run("movies only go to the requester", func(t *testing.T) {
		a, w := early(t, movieReq(93, 1, 1, 5, 5))
		w.set(func() { w.movies[2] = "m2" })
		run(t, a)
		want(t, box(t, a), `nora\|whatsapp\|queued\|Movie 2 is ready.*\n`+link)
	})
	t.Run("remove and add in the panel", func(t *testing.T) {
		a, w := early(t)
		b := &browser{t: t, h: a.panel.handler()}
		b.cookie = strings.Split(b.do("POST", "/login", url.Values{"user": {"rohan"}, "pass": {"right"}}).Header().Get("Set-Cookie"), ";")[0]
		it, _ := a.st.Items(`WHERE state='open' AND season=5`)
		path := fmt.Sprint("/requests/", it[0].ID)
		me, _ := a.st.Admin()
		who := url.Values{"person": {fmt.Sprint(me.ID)}}
		if s := b.do("GET", path, nil).Body.String(); !strings.Contains(s, "requested season 4") || !strings.Contains(s, "requested it") {
			t.Fatal("doesn't say why someone is on the list:", s)
		}
		b.do("POST", path+"/tell", url.Values{"person": who["person"], "remove": {"1"}})
		if s := b.do("GET", path, nil).Body.String(); strings.Contains(s, "requested season 4") {
			t.Fatal("still on the list")
		}
		if l, _ := a.recipients(it[0]); len(l) != 1 {
			t.Fatal(l)
		}
		b.do("POST", path+"/tell", who)
		if l, _ := a.recipients(it[0]); len(l) != 2 {
			t.Fatal(l)
		}
		b.do("POST", path+"/tell", url.Values{"person": who["person"], "remove": {"1"}})
		w.set(func() {
			five(w)
			w.reqs = append(w.reqs, showReq(94, 1, 2, 4, 6))
			w.sonarr[6], w.episodes[6] = [3]int{2, 2, 2}, 2
		})
		run(t, a) // off the show, but season 6 is rohan's own request
		want(t, box(t, a), `nora\|whatsapp\|queued\|The Young Offenders seasons 5 and 6 are ready.*\n`+link, `rohan\|whatsapp\|queued\|The Young Offenders season 6 is ready \(2 episodes\)\.\n`+link)
	})
}

func TestDeletingSendsNothing(t *testing.T) {
	a, w := setup(t)
	live(t, a)
	// Seerr marks a deleted title's request "completed" at the same moment
	w.set(func() { w.reqs[2] = movieReq(102, 2, 2, 5, 7) })
	run(t, a)
	want(t, box(t, a))
	// one season deleted, Seerr says completed, the show itself is still there
	w.set(func() {
		w.reqs[3] = showReq(103, 2, 5, 4, 0, 4, 5)
		w.seasons = []map[string]any{{"seasonNumber": 5, "status": 7}, {"seasonNumber": 0, "status": 7}}
		w.episodes[5], w.sonarr[5] = 0, [3]int{6, 6, 0}
	})
	run(t, a)
	want(t, box(t, a))
	if l, _ := a.st.Items(`WHERE state='open'`); len(l) != 0 {
		t.Fatalf("still open: %+v", l)
	}
	// it comes back by itself: still nothing
	w.set(func() { w.movies[2] = "m2"; w.reqs[2] = movieReq(102, 2, 2, 5, 5) })
	run(t, a)
	want(t, box(t, a))
	// somebody asks again: that is new
	w.set(func() { w.reqs = append(w.reqs, movieReq(200, 2, 2, 5, 5)) })
	run(t, a)
	want(t, box(t, a), `nora\|whatsapp\|queued\|Movie 2 is ready.*`)
	// and if it's deleted before the message went out, the message is cancelled
	w.set(func() { delete(w.movies, 2); w.reqs[4] = movieReq(200, 2, 2, 5, 7) })
	run(t, a)
	want(t, box(t, a), `nora\|whatsapp\|cancelled\|.*`)
}

func TestManyAtOnceWait(t *testing.T) {
	a, w := setup(t)
	live(t, a)
	w.set(func() {
		for i := int64(3); i <= 8; i++ {
			w.reqs = append(w.reqs, movieReq(int(300+i), 2, i, 2, 5))
			w.movies[i] = fmt.Sprint("m", i)
		}
	})
	run(t, a)
	for _, m := range box(t, a) {
		if !strings.Contains(m, "|held|") {
			t.Fatal("not held:", m)
		}
	}
	w.set(func() { delete(w.movies, 3) }) // gone again before it was approved
	n, err := a.panel.release(context.Background(), "1=1")
	if err != nil || n != 5 {
		t.Fatal(n, err)
	}
	if !strings.Contains(strings.Join(box(t, a), "\n"), "nora|whatsapp|cancelled|Movie 3") {
		t.Fatal("a deleted title was sent")
	}
}

func TestNothingDecidedWhenAnAppIsDown(t *testing.T) {
	for _, part := range []string{"/jf/Items", "/jf/Shows", "/seerr/api/v1/request", "/sonarr", "/radarr", "/jf/Users"} {
		a, w := setup(t)
		live(t, a)
		w.set(func() { w.movies[2], w.episodes[5], w.sonarr[5], w.broken = "m2", 6, [3]int{6, 6, 6}, part })
		if a.cycle(context.Background()) == nil {
			t.Fatal(part, "being down went unnoticed")
		}
		want(t, box(t, a))
		w.set(func() { w.broken = "" })
		run(t, a)
		if n := len(box(t, a)); n != 2 {
			t.Fatal(part, "after recovery:", n)
		}
	}
	a, w := setup(t) // empty answers are not "everything was deleted"
	live(t, a)
	w.set(func() { w.reqs = nil })
	if a.cycle(context.Background()) == nil {
		t.Fatal("an empty Seerr was believed")
	}
}

func TestTestModeOnlyReachesAdmin(t *testing.T) {
	a, w := setup(t)
	live(t, a)
	_ = a.st.SetBool("test_mode", true)
	w.set(func() { w.movies[2] = "m2" })
	run(t, a)
	var addr string
	var n int
	_ = a.st.db.QueryRow(`SELECT count(*),max(address) FROM outbox`).Scan(&n, &addr)
	if n != 1 || addr != "919000000001" {
		t.Fatal(n, addr)
	}
	want(t, box(t, a), `nora\|whatsapp\|queued\|\[Test\. Would go to nora: WhatsApp …3210\]\nMovie 2 is ready.*`)
}

type fakeSender struct {
	ready bool
	err   error
	got   []string
	keys  [][]byte // of the polls
	ids   []string
}

func (f *fakeSender) Poll(_ context.Context, to, question string, choices []string, one bool, secret []byte, id string) error {
	f.keys, f.ids = append(f.keys, secret), append(f.ids, id)
	if f.err == nil {
		f.got = append(f.got, fmt.Sprintf("%s: POLL %s [%s] one=%v", to, question, strings.Join(choices, "|"), one))
	}
	return f.err
}

func (f *fakeSender) Ready() bool { return f.ready }
func (f *fakeSender) Send(_ context.Context, to, _, body, _ string) error {
	if f.err == nil {
		f.got = append(f.got, to+": "+body)
	}
	return f.err
}

func TestOutboxRetryBackupAndCrash(t *testing.T) {
	ctx := context.Background()
	a, w := setup(t)
	live(t, a)
	_, _ = a.st.db.Exec(`UPDATE people SET email='nora@example.com',email_edited=1 WHERE name='nora'`)
	w.set(func() { w.movies[2] = "m2" })
	run(t, a)
	wa, em := &fakeSender{ready: true, err: errors.New("timeout")}, &fakeSender{ready: true}
	a.sendNext(ctx, "whatsapp", wa, waPatience)
	want(t, box(t, a), `nora\|whatsapp\|queued\|.*`) // a short problem: tried again later
	if a.sendNext(ctx, "whatsapp", wa, waPatience) {
		t.Fatal("no pause before the next try")
	}
	_, _ = a.st.db.Exec(`UPDATE outbox SET next_at=0,queued_at=queued_at-1900`) // half an hour later
	a.sendNext(ctx, "whatsapp", wa, waPatience)
	want(t, box(t, a), `nora\|whatsapp\|failed\|.*`, `nora\|email\|queued\|Movie 2.*`)
	a.sendNext(ctx, "email", em, emailPatience)
	if len(em.got) != 1 || !strings.HasPrefix(em.got[0], "nora@example.com: Movie 2 is ready") {
		t.Fatal(em.got)
	}
	run(t, a) // the email came from people's saved address, and it stays saved
	if p, _ := a.st.People(`WHERE name='nora'`); p[0].Email != "nora@example.com" {
		t.Fatal("the edited email was overwritten:", p[0].Email)
	}
	_, _ = a.st.db.Exec(`UPDATE outbox SET status='sending' WHERE channel='email'`)
	if err := a.afterCrash(); err != nil {
		t.Fatal(err)
	}
	if a.sendNext(ctx, "email", em, emailPatience) || len(em.got) != 1 {
		t.Fatal("a message that was cut off was sent twice")
	}
}

func TestSayHello(t *testing.T) {
	ctx := context.Background()
	a, _ := setup(t)
	live(t, a)
	number(t, a, "nora", "919123456789")
	_, _ = a.st.db.Exec(`UPDATE people SET email='nora@example.com' WHERE name='nora'`)
	get := func(phone string) Number {
		l, err := a.st.numbers(`WHERE phone=?`, phone)
		if err != nil || len(l) != 1 {
			t.Fatal(phone, l, err)
		}
		return l[0]
	}
	hello := func(phone string) {
		if _, err := a.sayHello(ctx, get(phone)); err != nil {
			t.Fatal(err)
		}
	}
	// test mode: only the admin gets it, and the number isn't marked
	_ = a.st.SetBool("test_mode", true)
	wa := &fakeSender{ready: true}
	hello("919123456789")
	a.sendNext(ctx, "whatsapp", wa, waPatience)
	if len(wa.got) != 1 || !strings.HasPrefix(wa.got[0], "919000000001: [Test. Would go to nora") || get("919123456789").HelloAt != 0 {
		t.Fatal(wa.got, get("919123456789"))
	}
	// for real: that one number, once per double click, marked when it is out
	_ = a.st.SetBool("test_mode", false)
	_, _ = a.st.db.Exec(`DELETE FROM outbox`)
	wa.got = nil
	hello("919123456789")
	hello("919123456789")
	if get("919123456789").HelloAt != 0 {
		t.Fatal("marked before it was sent")
	}
	for a.sendNext(ctx, "whatsapp", wa, waPatience) {
	}
	if n := len(wa.got); n < 1 || n > 2 || !strings.HasPrefix(wa.got[0], "919123456789: Hi, it's Rohan.") || get("919123456789").HelloAt == 0 || get("919876543210").HelloAt != 0 {
		t.Fatal(wa.got)
	}
	// a hello that fails stays failed and doesn't become an email
	_, _ = a.st.db.Exec(`DELETE FROM outbox`)
	wa.err = permanent{errors.New("no such number")}
	hello("919876543210")
	a.sendNext(ctx, "whatsapp", wa, waPatience)
	want(t, box(t, a), `nora\|whatsapp\|failed\|Hi, it's Rohan.*`)
	// switched off
	_, _ = a.st.db.Exec(`UPDATE numbers SET active=0 WHERE phone='919876543210'`)
	if _, err := a.sayHello(ctx, get("919876543210")); err == nil {
		t.Fatal("sent to a number that is off")
	}
}

func TestFirstMessageStopAndStart(t *testing.T) {
	ctx := context.Background()
	a, w := setup(t)
	live(t, a)
	wa := &fakeSender{ready: true}
	w.set(func() { w.movies[2] = "m2" })
	run(t, a)
	a.sendNext(ctx, "whatsapp", wa, waPatience)
	w.set(func() { w.reqs = append(w.reqs, movieReq(400, 2, 3, 2, 5)); w.movies[3] = "m3" })
	run(t, a)
	a.sendNext(ctx, "whatsapp", wa, waPatience)
	if len(wa.got) != 2 || !strings.HasSuffix(wa.got[0], "Reply STOP to turn these off.") || strings.Contains(wa.got[1], "STOP") {
		t.Fatal(wa.got)
	}
	if a.heard("919876543210", "what's this?") != "" || a.heard("15550000000", "STOP") != "" {
		t.Fatal("answered something it shouldn't")
	}
	if a.heard("919876543210", " stop. ") == "" {
		t.Fatal("STOP was ignored")
	}
	w.set(func() { w.reqs = append(w.reqs, movieReq(401, 2, 4, 2, 5)); w.movies[4] = "m4" })
	run(t, a)
	if a.sendNext(ctx, "whatsapp", wa, waPatience) {
		t.Fatal("sent after STOP")
	}
	if a.heard("919876543210", "START") == "" {
		t.Fatal("START was ignored")
	}
}

func TestJudgeSeasons(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	s := Item{Kind: "season", Season: 1, State: stOpen}
	for name, c := range map[string]struct {
		f       Facts
		full    bool
		since   int64
		state   string
		reason  string
		showing string
	}{
		"partly there":                    {Facts{ReqStatus: 2, InArr: true, Total: 16, Aired: 16, Have: 11, JellyfinID: "x", JellyfinEpisodes: 11}, false, 0, stOpen, "5 of 16 aired episodes missing", "11/16"},
		"still airing, caught up":         {Facts{ReqStatus: 2, InArr: true, Total: 8, Aired: 2, Have: 2, JellyfinID: "x", JellyfinEpisodes: 2}, false, 0, stDone, "", "2/8"},
		"still airing, waiting for all":   {Facts{ReqStatus: 2, InArr: true, Total: 8, Aired: 2, Have: 2, JellyfinID: "x", JellyfinEpisodes: 2}, true, 0, stOpen, "6 of 8 episodes still to air", "2/8"},
		"nothing aired":                   {Facts{ReqStatus: 2, InArr: true, Total: 8}, false, 0, stOpen, "Nothing has aired yet", "0/8"},
		"Jellyfin a bit behind":           {Facts{ReqStatus: 2, InArr: true, Total: 6, Aired: 6, Have: 6, JellyfinID: "x", JellyfinEpisodes: 5}, false, 0, stOpen, "Downloaded, waiting for Jellyfin to pick it up", "5/6"},
		"Jellyfin numbers it differently": {Facts{ReqStatus: 2, InArr: true, Total: 6, Aired: 6, Have: 6, JellyfinID: "x", JellyfinEpisodes: 5}, false, at.Unix() - 7300, stDone, "", "6/6"},
		"in Sonarr only":                  {Facts{ReqStatus: 5, InArr: true, Total: 6, Aired: 6, Have: 6}, false, at.Unix() - 90000, stOpen, "Downloaded, waiting for Jellyfin to pick it up", "0/6"},
		"lost":                            {Facts{ReqStatus: 2}, false, 0, stOpen, "Lost: approved in Seerr but not in Sonarr. Approve it again in Seerr.", "0/0"},
		"deleted while open":              {Facts{ReqStatus: 2, MediaStatus: 7}, false, 0, stOpen, "Deleted before it was finished. Approve it again in Seerr.", "0/0"},
		"deleted":                         {Facts{ReqStatus: 5, MediaStatus: 7, InArr: true, Total: 6, Aired: 6}, false, 0, stDeleted, "Deleted", "0/6"},
		"added by hand, not in Sonarr":    {Facts{ReqStatus: 5, MediaStatus: 5, JellyfinID: "x", JellyfinEpisodes: 6}, false, 0, stDone, "", "6/6"},
		"declined":                        {Facts{ReqStatus: 3, InArr: true, Total: 6, Aired: 6, Have: 6, JellyfinEpisodes: 6}, false, 0, stDeclined, "Declined in Seerr", "6/6"},
	} {
		it := s
		it.CompleteSince = c.since
		g := judge(it, c.f, c.full, at)
		if g.State != c.state || g.Reason != c.reason || fmt.Sprintf("%d/%d", g.Have, g.Total) != c.showing {
			t.Errorf("%s: %s %q %d/%d", name, g.State, g.Reason, g.Have, g.Total)
		}
	}
}

func TestTexts(t *testing.T) {
	d := func(k string) string { return defaultTexts[k] }
	ex := exampleItems()
	_, season := announceText(d, Announcement{Items: ex[1:2], Rest: ex[2:3]}, "L")
	_, airing := announceText(d, Announcement{Items: ex[3:4]}, "L")
	for got, exp := range map[string]string{
		season:                    "The Young Offenders season 4 is ready (6 episodes). Season 5 is still coming.\nL",
		airing:                    "Harry Potter season 1: 2 of 8 episodes are ready. New ones are added as they air.\nL",
		manualText(d, ex[4], "L"): "Chumbak: 11 of 16 episodes available\nL",
		manualText(d, Item{Kind: "season", Title: "The Young Offenders", Season: 5, Have: 4, Total: 6, SeasonsInShow: 5}, "L"): "The Young Offenders season 5: 4 of 6 episodes available\nL",
	} {
		if got != exp {
			t.Errorf("got %q want %q", got, exp)
		}
	}
	for k, v := range defaultTexts {
		if err := checkText(k, v); err != nil {
			t.Error(k, err)
		}
	}
	for _, bad := range []string{"", "no link", "{link} {oops}", "{link} {title"} {
		if checkText("text_movie", bad) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestPhones(t *testing.T) {
	for in, exp := range map[string]string{"+91 98765 43210": "919876543210", "0091-98765-43210": "919876543210", "+1 (415) 555-0100": "14155550100", " +447911123456 ": "447911123456"} {
		if g, err := cleanPhone(in); err != nil || g != exp {
			t.Errorf("%q gave %q %v", in, g, err)
		}
	}
	for _, in := range []string{"9876543210", "+91 98765 4321", "+91 1234567890", "+0123456789", "+91 98765 43210 x2", "", "+12"} {
		if g, err := cleanPhone(in); err == nil {
			t.Errorf("%q was accepted as %q", in, g)
		}
	}
}

func TestSecretsAreSealed(t *testing.T) {
	a, _ := setup(t)
	if err := a.st.SetSecret("smtp_pass", "very-secret-word"); err != nil || a.st.Secret("smtp_pass") != "very-secret-word" {
		t.Fatal(err)
	}
	_, _ = a.st.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	files, _ := filepath.Glob(filepath.Join(a.cfg.StateDir, "*"))
	for _, f := range files {
		if b, _ := os.ReadFile(f); strings.Contains(string(b), "very-secret-word") {
			t.Fatal("readable in", f)
		}
		if s, _ := os.Stat(f); strings.HasSuffix(f, ".key") && s.Mode().Perm() != 0o600 {
			t.Fatal(f, s.Mode())
		}
	}
}

func TestMailIsWellFormed(t *testing.T) {
	raw := buildMail(mail.Address{Name: "Sapkalflix", Address: "x@example.com"}, "a@example.com", "Naïve\r\nBcc: evil@example.com", "Hi <b>\nhttps://vote.example/t/abc", "id1")
	m, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(m.Body)
	if m.Header.Get("Bcc") != "" || m.Header.Get("Message-Id") != "<id1@example.com>" || strings.Count(string(b), "--=_notify_id1") != 3 {
		t.Fatal(string(raw))
	}
}

// ---- the panel ----

type browser struct {
	t      *testing.T
	h      http.Handler
	cookie string
}

func (b *browser) do(method, path string, form url.Values, head ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://notify.example"+path, strings.NewReader(form.Encode()))
	if method == "POST" {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	for i := 0; i+1 < len(head); i += 2 {
		r.Header.Set(head[i], head[i+1])
	}
	if b.cookie != "" {
		r.Header.Set("Cookie", b.cookie)
	}
	w := httptest.NewRecorder()
	b.h.ServeHTTP(w, r)
	return w
}

func TestPanel(t *testing.T) {
	a, w := setup(t)
	b := &browser{t: t, h: a.panel.handler()}
	for _, p := range []string{"/", "/setup", "/people", "/people/contacts.csv", "/requests", "/messages", "/setup/wa"} {
		if r := b.do("GET", p, nil); r.Code != 303 || r.Header().Get("Location") != "/login" {
			t.Fatal(p, "is open without signing in:", r.Code)
		}
	}
	if r := b.do("POST", "/login", url.Values{"user": {"nora"}, "pass": {"right"}}); r.Code != 401 {
		t.Fatal("someone else got in", r.Code)
	}
	if r := b.do("POST", "/login", url.Values{"user": {"rohan"}, "pass": {"wrong"}}); r.Code != 401 {
		t.Fatal("wrong password got in", r.Code)
	}
	r := b.do("POST", "/login", url.Values{"user": {"rohan"}, "pass": {"right"}})
	c := r.Header().Get("Set-Cookie")
	if r.Code != 303 || !strings.Contains(c, "HttpOnly") || !strings.Contains(c, "Secure") {
		t.Fatal(r.Code, c)
	}
	b.cookie = strings.Split(c, ";")[0]
	if !a.connected() || a.st.Secret("sonarr_key") != "SECRET-sonarr" {
		t.Fatal("signing in didn't fetch the keys")
	}
	run(t, a)
	if r := b.do("POST", "/setup/testmode", url.Values{"on": {"0"}}, "Sec-Fetch-Site", "cross-site"); r.Code != 403 || !a.st.Bool("test_mode", true) {
		t.Fatal("another website could press buttons:", r.Code)
	}
	b.do("POST", "/people/paste", url.Values{"list": {"nora, nora@example.com, +91 98765 43210, +91 91234 56789 (Mum)\nRohan, +91 90000 00001\nnobody, +91 90000 00002\nkevin, 9876543210"}})
	nz, _ := a.st.People(`WHERE name='nora'`)
	if len(nz[0].Numbers) != 2 || nz[0].Numbers[1].Label != "Mum" || nz[0].Email != "nora@example.com" {
		t.Fatalf("%+v", nz[0])
	}
	page := html.UnescapeString(b.do("GET", "/people", nil).Body.String())
	for _, s := range []string{"nobody is called “nobody”", "start with + and the country code", "+91 98765 43210", "Mum"} {
		if !strings.Contains(strings.ToLower(page), strings.ToLower(s)) {
			t.Errorf("people page lacks %q", s)
		}
	}
	kr, _ := a.st.People(`WHERE name='kevin'`)
	one := fmt.Sprint("/people/", kr[0].ID)
	b.do("POST", one, url.Values{"phone": {"+91 98765 43210"}, "email": {"kevin@example.com"}, "mode": {"always"}}) // nora's number
	b.do("POST", one, url.Values{"phone": {"+44 7911 123456"}, "email": {""}, "mode": {"backup"}})
	if kr, _ = a.st.People(`WHERE name='kevin'`); len(kr[0].Numbers) != 1 || kr[0].Email != "" || kr[0].EmailMode != "backup" {
		t.Fatalf("%+v", kr[0])
	}
	b.do("POST", fmt.Sprintf("/numbers/%d/delete", kr[0].Numbers[0].ID), nil)
	// "Notify now", with test mode off
	b.do("POST", "/setup/testmode", url.Values{"on": {"0"}})
	it, _ := a.st.Items(`WHERE state='open' AND season=5`)
	path := fmt.Sprint("/requests/", it[0].ID)
	if s := b.do("GET", path, nil).Body.String(); !strings.Contains(s, "The Young Offenders season 5: 4 of 6 episodes available") {
		t.Fatal("no preview:", s)
	}
	b.do("POST", path+"/tell", url.Values{"person": {fmt.Sprint(nz[0].ID + 1)}}) // kevin, who can't be reached
	b.do("POST", path+"/notify", url.Values{"text": {"Four are here <3\r\nhttps://x"}})
	b.do("POST", path+"/notify", url.Values{"text": {"pressed twice"}})
	want(t, box(t, a), `nora\|whatsapp\|queued\|Four are here <3\nhttps://x`, `nora\|whatsapp\|queued\|Four.*`, `kevin\|none\|failed\|Four.*`)
	// it still gets the normal message later
	w.set(func() { w.sonarr[5], w.episodes[5] = [3]int{6, 6, 6}, 6 })
	run(t, a)
	if n := len(box(t, a)); n != 6 {
		t.Fatal(n)
	}
	b.do("POST", "/setup/text/text_movie", url.Values{"text": {"no link here"}})
	if a.st.Get("text_movie") != "" {
		t.Fatal("saved a text without a link")
	}
	for _, p := range []string{"/setup", "/people", "/requests", path, "/messages", "/setup/wa", "/people/contacts.csv", "/web/style.css", "/web/app.js"} {
		r := b.do("GET", p, nil)
		if r.Code != 200 || strings.Contains(r.Body.String(), "SECRET-") || strings.Contains(r.Body.String(), "<no value>") {
			t.Error(p, r.Code, "or it shows a secret")
		}
	}
	if r := b.do("GET", "/web/layout.html", nil); r.Code != 404 {
		t.Error("templates are readable")
	}
	b.do("POST", "/logout", nil)
	if r := b.do("GET", "/people", nil); r.Code != 303 {
		t.Fatal("still signed in after signing out")
	}
	b.cookie = ""
	for range 5 {
		b.do("POST", "/login", url.Values{"user": {"rohan"}, "pass": {"wrong"}})
	}
	if r := b.do("POST", "/login", url.Values{"user": {"rohan"}, "pass": {"right"}}); r.Code != 429 {
		t.Fatal("guessing isn't limited:", r.Code)
	}
}

func TestPublicSideOnlyForwards(t *testing.T) {
	a, _ := setup(t)
	connect(t, a)
	u, err := a.st.Link("https://vote.example/", "m1", "Movie 1")
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := a.st.Link("https://vote.example", "m1", "Movie 1"); again != u {
		t.Fatal("a second link for the same title")
	}
	b := &browser{t: t, h: a.publicHandler()}
	r := b.do("GET", strings.TrimPrefix(u, "https://vote.example"), nil)
	if r.Code != 302 || r.Header().Get("Location") != "https://watch.example/web/#/details?id=m1&serverId=server1" {
		t.Fatal(r.Code, r.Header())
	}
	for _, p := range []string{"/setup", "/requests", "/votes/1", "/votes/1/delete", "/votes/new", "/people", "/people/contacts.csv", "/messages", "/t/nope", "/web/style.css"} {
		if r := b.do("GET", p, nil); r.Code != 404 {
			t.Error(p, "answers on the public side:", r.Code)
		}
	}
	for _, p := range []string{"/setup/deleting", "/votes/start", "/votes/1/delete", "/votes/1/end", "/votes/1/cancel", "/votes/1/approve", "/people/1", "/messages/approve"} {
		if r := b.do("POST", p, url.Values{"on": {"1"}}); r.Code != 404 && r.Code != 405 {
			t.Error(p, "can be changed on the public side:", r.Code)
		}
	}
}

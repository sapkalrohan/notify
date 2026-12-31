package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// disk is a stand-in library with real files, so that hard links and deleting can be checked for real.
type disk struct {
	t        *testing.T
	root     string
	movie    map[int64]string            // tmdb -> library file. Radarr's id is tmdb+1000
	season   map[int]map[int64]string    // season -> episode file id -> library file
	torrents map[string]map[string]int64 // hash -> file below torrents/ -> size
	plays    []map[string]any
	others   map[string][]map[string]any // what people other than nora played
	changes  []string                    // everything that altered something, in order
	more     []map[string]any            // other movies in Radarr that aren't here yet
	putBody  map[string]any
	refuse   string // the change that fails
}

func (d *disk) file(name string, size int64) string {
	p := filepath.Join(d.root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		d.t.Fatal(err)
	}
	f, err := os.Create(p)
	if err != nil {
		d.t.Fatal(err)
	}
	_ = f.Truncate(size) // sparse: takes no room
	f.Close()
	return p
}

func (d *disk) link(from, name string) {
	p := filepath.Join(d.root, name)
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.Link(from, p); err != nil {
		d.t.Fatal(err)
	}
}

func size(p string) int64 {
	fi, err := os.Stat(p)
	if err != nil {
		return 0
	}
	return fi.Size()
}

func (d *disk) serve(rw http.ResponseWriter, r *http.Request) bool {
	out := func(v any) bool { _ = json.NewEncoder(rw).Encode(v); return true }
	p, q := r.URL.Path, r.URL.Query()
	change := func(s string) bool { // false: refused
		if d.refuse != "" && strings.HasPrefix(s, d.refuse) {
			http.Error(rw, "no", 500)
			return false
		}
		d.changes = append(d.changes, s)
		return true
	}
	file := func(id int64, path string, season int) map[string]any {
		return map[string]any{"id": id, "path": path, "size": size(path), "seasonNumber": season, "dateAdded": "2026-01-01T00:00:00Z"}
	}
	switch {
	case p == "/jf/Items" && q.Get("sortBy") == "DatePlayed":
		if u := q.Get("userId"); u != "b1" {
			return out(map[string]any{"Items": append([]map[string]any{}, d.others[u]...)})
		}
		return out(map[string]any{"Items": append(slices.Clone(d.plays), map[string]any{"Id": "never", "Type": "Movie", "UserData": map[string]any{}})})
	case p == "/radarr/api/v3/movie" && q.Get("tmdbId") == "":
		l := []any{map[string]any{"id": 1, "title": "Not here yet", "tmdbId": 77, "hasFile": false, "monitored": true, "isAvailable": true}}
		for _, m := range d.more {
			l = append(l, m)
		}
		for t, f := range d.movie {
			l = append(l, map[string]any{"id": t + 1000, "title": fmt.Sprint("Movie ", t), "tmdbId": t, "hasFile": true, "movieFile": file(t+5000, f, 0)})
		}
		return out(l)
	case p == "/radarr/api/v3/diskspace":
		return out([]any{map[string]any{"path": "/data", "freeSpace": 80e9, "totalSpace": 998e9}})
	case strings.HasPrefix(p, "/radarr/api/v3/movie/") && r.Method == "DELETE":
		var id int64
		fmt.Sscan(p[len("/radarr/api/v3/movie/"):], &id)
		if change("radarr delete " + strings.TrimPrefix(r.URL.String(), "/radarr/api/v3/movie/")) {
			_ = os.Remove(d.movie[id-1000])
			delete(d.movie, id-1000)
		}
		return true
	case p == "/sonarr/api/v3/series" && q.Get("tvdbId") == "":
		return out([]any{map[string]any{"id": 7, "title": "The Young Offenders", "tvdbId": 900, "seasons": []any{map[string]any{"seasonNumber": 4}, map[string]any{"seasonNumber": 5}},
			"statistics": map[string]any{"sizeOnDisk": 1}}})
	case p == "/sonarr/api/v3/episodefile":
		l := []any{}
		for s, m := range d.season {
			for id, f := range m {
				l = append(l, file(id, f, s))
			}
		}
		return out(l)
	case p == "/sonarr/api/v3/series/7" && r.Method == "GET":
		return out(map[string]any{"id": 7, "title": "The Young Offenders", "monitored": true, "path": "/x", "qualityProfileId": 3,
			"seasons": []any{map[string]any{"seasonNumber": 4, "monitored": true}, map[string]any{"seasonNumber": 5, "monitored": true}}})
	case p == "/sonarr/api/v3/series/7" && r.Method == "PUT":
		if change("sonarr series") {
			_ = json.NewDecoder(r.Body).Decode(&d.putBody)
		}
		return true
	case p == "/sonarr/api/v3/episodefile/bulk" && r.Method == "DELETE":
		var b struct{ EpisodeFileIds []int64 }
		_ = json.NewDecoder(r.Body).Decode(&b)
		slices.Sort(b.EpisodeFileIds)
		if change(fmt.Sprint("sonarr files ", b.EpisodeFileIds)) {
			for _, m := range d.season {
				for _, id := range b.EpisodeFileIds {
					if f := m[id]; f != "" {
						_ = os.Remove(f)
						delete(m, id)
					}
				}
			}
		}
		return true
	case p == "/qb/api/v2/auth/login":
		if r.FormValue("password") != "torrentpass" {
			rw.WriteHeader(401)
			return true
		}
		http.SetCookie(rw, &http.Cookie{Name: "QBT_SID_8081", Value: "s", Path: "/"})
		rw.WriteHeader(204)
		return true
	case strings.HasPrefix(p, "/qb/"):
		if _, err := r.Cookie("QBT_SID_8081"); err != nil {
			http.Error(rw, "Forbidden", 403)
			return true
		}
		switch p[len("/qb/api/v2"):] {
		case "/app/buildInfo":
			return out(map[string]any{"qt": "6"})
		case "/torrents/info":
			l := []any{}
			for h := range d.torrents {
				l = append(l, map[string]any{"hash": h, "name": "torrent " + h, "save_path": filepath.Join(d.root, "torrents")})
			}
			return out(l)
		case "/torrents/files":
			l := []any{}
			for f, s := range d.torrents[q.Get("hash")] {
				l = append(l, map[string]any{"name": f, "size": s, "progress": 1})
			}
			return out(l)
		case "/torrents/delete":
			h := strings.Split(r.FormValue("hashes"), "|")
			slices.Sort(h)
			if change("torrents " + strings.Join(h, ",") + " files=" + r.FormValue("deleteFiles")) {
				for _, x := range h {
					for f := range d.torrents[x] {
						_ = os.Remove(filepath.Join(d.root, "torrents", f))
					}
					delete(d.torrents, x)
				}
			}
			return true
		}
	}
	if r.Method != "GET" && !strings.HasPrefix(p, "/jf/") && !strings.HasPrefix(p, "/seerr/") {
		d.t.Errorf("unexpected change: %s %s", r.Method, p)
	}
	return false
}

const mb = int64(1 << 20)

// library: movies 1 to 4 and seasons 4 and 5 of the show.
//
//	movie 1: its own torrent "a"         movie 2: no torrent, one name on disk
//	movie 3: torrent "c" with a game in  movie 4: a second copy no torrent knows about
//	seasons 4 and 5: one torrent "pack"
func library(t *testing.T) (*App, *world, *disk) {
	a, w := setup(t)
	d := &disk{t: t, root: t.TempDir(), movie: map[int64]string{}, season: map[int]map[int64]string{4: {}, 5: {}}, torrents: map[string]map[string]int64{}}
	add := func(hash, name string, s int64) {
		if d.torrents[hash] == nil {
			d.torrents[hash] = map[string]int64{}
		}
		d.torrents[hash][name] = s
	}
	for i := int64(1); i <= 4; i++ {
		d.movie[i] = d.file(fmt.Sprintf("movies/m%d.mkv", i), 100*mb+i)
	}
	d.link(d.movie[1], "torrents/m1.mkv")
	add("a", "m1.mkv", 100*mb+1)
	d.link(d.movie[3], "torrents/m3.mkv")
	add("c", "m3.mkv", 100*mb+3)
	d.file("torrents/game.iso", 70*mb)
	add("c", "game.iso", 70*mb)
	d.file("torrents/m1.Sample.mkv", 55*mb) // a preview clip doesn't hold a torrent back
	add("a", "m1.Sample.mkv", 55*mb)
	d.link(d.movie[4], "torrents/forgotten.mkv")
	for s := 4; s <= 5; s++ {
		for e := int64(1); e <= 2; e++ {
			id := int64(s)*10 + e
			d.season[s][id] = d.file(fmt.Sprintf("tv/s%de%d.mkv", s, e), 60*mb+id)
			d.link(d.season[s][id], fmt.Sprintf("torrents/pack/s%de%d.mkv", s, e))
			add("pack", fmt.Sprintf("pack/s%de%d.mkv", s, e), 60*mb+id)
		}
	}
	d.file("torrents/other.iso", 80*mb)
	add("unrelated", "other.iso", 80*mb)
	w.set(func() { w.movies[1], w.movies[2], w.movies[3], w.movies[4] = "m1", "m2", "m3", "m4"; w.extra = d.serve })
	live(t, a)
	_, _ = a.st.db.Exec(`DELETE FROM outbox`)
	_ = a.st.Set("qbit_user", "admin")
	_ = a.st.SetSecret("qbit_pass", "torrentpass")
	_ = a.st.SetBool("qbit_ok", true)
	return a, w, d
}

func (d *disk) left(name string) bool { return size(filepath.Join(d.root, name)) > 0 }

func begin(t *testing.T, a *App, who []string, keys ...string) Vote {
	t.Helper()
	sh, err := a.shelf(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	var people []Person
	for _, n := range who {
		l, _ := a.st.People(`WHERE name=?`, n)
		people = append(people, l...)
	}
	id, err := a.startVote(context.Background(), a.panel.chosen(sh, keys), people, 7)
	if err != nil {
		t.Fatal(err)
	}
	return getVote(t, a, id)
}

func getVote(t *testing.T, a *App, id int64) Vote {
	t.Helper()
	v, err := a.vote(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// finish lets the time run out after everybody got their message.
func finish(t *testing.T, a *App, v Vote) Vote {
	t.Helper()
	_, _ = a.st.db.Exec(`UPDATE outbox SET status='delivered' WHERE kind='vote' AND channel='whatsapp' AND status='queued'`)
	_, _ = a.st.db.Exec(`UPDATE votes SET deadline=? WHERE id=?`, now()-1, v.ID)
	if err := a.closeDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	return getVote(t, a, v.ID)
}

func outcomes(v Vote) (s string) {
	for _, t := range v.Titles {
		s += t.Name + "=" + t.Outcome + " (" + t.Why + ");"
	}
	return
}

func public(a *App, method, path string, form url.Values, head ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://vote.example"+path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	for i := 0; i+1 < len(head); i += 2 {
		r.Header.Set(head[i], head[i+1])
	}
	w := httptest.NewRecorder()
	a.publicHandler().ServeHTTP(w, r)
	return w
}

func TestVoteFromStartToEnd(t *testing.T) {
	a, _, d := library(t)
	number(t, a, "nora", "919123456789")
	v := begin(t, a, []string{"nora", "rohan"}, "movie:1", "movie:2")
	msg := `Do you still want these 2 titles\?\n• Movie 1%s\n• Movie 2%s\nPlease answer by \w+ \d+ \w+\. No answer means they can go\.\nhttps://vote\.example/v/[a-z2-9]{16}`
	mine := strings.ReplaceAll(msg, "%s", ": you requested it")
	want(t, box(t, a), `nora\|whatsapp\|queued\|`+mine, `nora\|whatsapp\|queued\|`+mine, `rohan\|whatsapp\|queued\|Do you still want Movie 1 and Movie 2\?\n.*`)
	if len(v.Ballots) != 3 || v.Ballots[0].Code == v.Ballots[1].Code || v.Ballots[0].Who != "nora (…3210)" {
		t.Fatalf("one link per number: %+v", v.Ballots)
	}
	for _, b := range v.Ballots { // every link goes to its own number
		var addr string
		_ = a.st.db.QueryRow(`SELECT address FROM outbox WHERE body LIKE '%'||?||'%'`, b.Code).Scan(&addr)
		if !strings.HasSuffix(addr, strings.Trim(strings.TrimPrefix(b.Who, "nora (…"), ")")) && b.Who != "rohan" {
			t.Fatal(b.Who, "got the link of", addr)
		}
	}
	one, two := "/v/"+v.Ballots[0].Code, "/v/"+v.Ballots[1].Code
	m1, m2 := fmt.Sprint(v.Titles[0].ID), fmt.Sprint(v.Titles[1].ID)
	// looking isn't answering
	for _, m := range []string{"GET", "HEAD", "GET"} {
		if r := public(a, m, one, nil); r.Code != 200 {
			t.Fatal(r.Code)
		}
	}
	if s := public(a, "GET", one, nil).Body.String(); !strings.Contains(s, "Movie 1") || strings.Contains(s, "rohan") || strings.Contains(s, "9198") {
		t.Fatal("the page is wrong or tells too much:", s)
	}
	if v = getVote(t, a, v.ID); v.AnsweredCount() != 0 {
		t.Fatal("opening the link counted as an answer")
	}
	// answers, and a change of mind
	public(a, "POST", one, url.Values{"title": {m1}, "choice": {"keep"}})
	public(a, "POST", one, url.Values{"title": {m1}, "choice": {"go"}})
	public(a, "POST", two, url.Values{"title": {m1}, "choice": {"go"}})
	public(a, "POST", two, url.Values{"title": {m2}, "choice": {"keep"}})
	if r := public(a, "POST", one, url.Values{"title": {m2}, "choice": {"go"}}, "Sec-Fetch-Site", "cross-site"); r.Code != 403 {
		t.Fatal("another website could vote:", r.Code)
	}
	public(a, "POST", "/v/aaaaaaaaaaaaaaaa", url.Values{"title": {m1}, "choice": {"keep"}})
	if r := public(a, "GET", "/v/aaaaaaaaaaaaaaaa", nil); r.Code != 404 {
		t.Fatal(r.Code)
	}
	other := begin(t, a, []string{"rohan"}, "movie:3")
	public(a, "POST", "/v/"+other.Ballots[0].Code, url.Values{"title": {m1}, "choice": {"keep"}}) // a title of another vote
	if s := public(a, "GET", one, nil).Body.String(); !strings.Contains(s, "Saved: 1 of 2 answered") {
		t.Fatal(s)
	}
	_, _ = a.st.db.Exec(`DELETE FROM outbox WHERE kind<>'vote'`)
	v = finish(t, a, v)
	if s := outcomes(v); s != "Movie 1=go (nora (…3210) and nora (…6789) said it can go);Movie 2=keep (nora (…6789) wants to keep it);" {
		t.Fatal(s)
	}
	l := box(t, a)
	want(t, l[len(l)-1:], `rohan\|whatsapp\|queued\|The delete vote is over: 1 can go \(104 MB\), 1 to keep\.\nNothing is deleted until you do it: https://notify\.example/votes/1`)
	// too late
	public(a, "POST", one, url.Values{"title": {m1}, "choice": {"keep"}})
	if s := public(a, "GET", one, nil).Body.String(); !strings.Contains(s, "This vote is over") || strings.Contains(s, "<button") {
		t.Fatal(s)
	}
	if len(getVote(t, a, v.ID).Titles[0].Keep) != 0 {
		t.Fatal("voted after the end")
	}
	// kept, and in a running vote: neither can be asked about again
	sh, _ := a.shelf(context.Background(), false)
	m, _ := sh.find("movie:2")
	r, _ := sh.find("movie:3")
	if m.KeptUntil < now()+59*86400 || r.InVote != other.ID {
		t.Fatal(m.KeptUntil, r.InVote)
	}
	nz, _ := a.st.People(`WHERE name='nora'`)
	for _, x := range []Title{m, r} {
		if _, err := a.startVote(context.Background(), []Title{x}, nz, 7); err == nil {
			t.Fatal("asked again about", x.Name)
		}
	}
	if len(d.changes) != 0 {
		t.Fatal("a vote changed something:", d.changes)
	}
}

func TestDecide(t *testing.T) {
	for _, c := range []struct {
		rule  string
		t     VoteTitle
		early bool
		want  string
	}{
		{"one", VoteTitle{}, false, "go: nobody objected"},
		{"one", VoteTitle{Silent: []string{"a"}}, false, "go: nobody objected"},
		{"one", VoteTitle{Silent: []string{"a"}}, true, "ask: you ended the vote before a answered"},
		{"one", VoteTitle{Go: []string{"a", "b"}}, true, "go: a and b said it can go"},
		{"one", VoteTitle{Keep: []string{"a"}, Go: []string{"b", "c"}}, false, "keep: a wants to keep it"},
		{"majority", VoteTitle{Keep: []string{"a"}, Go: []string{"b", "c"}}, false, "go: a wants to keep it, but more people said it can go"},
		{"majority", VoteTitle{Keep: []string{"a", "d"}, Go: []string{"b", "c"}}, false, "keep: a and d want to keep it"},
		{"one", VoteTitle{unreached: []string{"a"}, Go: []string{"b"}}, false, "ask: a couldn't be reached"},
		{"one", VoteTitle{unreached: []string{"a"}, Keep: []string{"b"}}, false, "keep: b wants to keep it"},
	} {
		o, why := decide(c.rule, c.t, c.early)
		if got := o + ": " + why; got != c.want {
			t.Errorf("%s %+v: %s, want %s", c.rule, c.t, got, c.want)
		}
	}
}

func TestVoteWhenSomeoneIsNotReached(t *testing.T) {
	ctx := context.Background()
	a, _, d := library(t)
	_, _ = a.st.db.Exec(`UPDATE people SET email='k@example.com' WHERE name='kevin'`)
	// nora requested movie 1 and watched season 4; the phone is off all week. kevin only has email.
	d.plays = []map[string]any{{"Id": "e1", "Type": "Episode", "SeriesId": "show1", "ParentIndexNumber": 4, "UserData": map[string]any{"LastPlayedDate": "2026-02-01T10:00:00Z"}}}
	v := begin(t, a, []string{"nora", "kevin"}, "movie:1", "movie:4", "season:900:4")
	if why := v.Titles[2].Cares; len(why) != 1 || !strings.HasPrefix(fmt.Sprint(why), "map[") {
		t.Fatal(why)
	}
	mail := &fakeSender{ready: true}
	a.sendNext(ctx, "email", mail, emailPatience)
	if len(mail.got) != 1 || !strings.Contains(mail.got[0], v.Ballots[1].Code) {
		t.Fatal(mail.got)
	}
	_, _ = a.st.db.Exec(`UPDATE outbox SET status='sent' WHERE channel='whatsapp'`)
	v = finish(t, a, v)
	if s := outcomes(v); s != "Movie 1=ask (nora couldn't be reached);Movie 4=go (nobody objected);The Young Offenders season 4=ask (nora couldn't be reached);" {
		t.Fatal(s)
	}
	// a WhatsApp message that fails goes by email, with the same number's link, also for people who always get email
	_, _ = a.st.db.Exec(`DELETE FROM outbox`)
	_, _ = a.st.db.Exec(`UPDATE people SET email='n@example.com', email_mode='always' WHERE name='nora'`)
	v = begin(t, a, []string{"nora"}, "movie:2")
	want(t, box(t, a), `nora\|whatsapp\|queued\|.*`)
	wa := &fakeSender{ready: true, err: permanent{fmt.Errorf("gone")}}
	a.sendNext(ctx, "whatsapp", wa, waPatience)
	want(t, box(t, a), `nora\|whatsapp\|failed\|.*`, `nora\|email\|queued\|.*`+v.Ballots[0].Code+`.*`)
	if getVote(t, a, v.ID).Ballots[0].Reached {
		t.Fatal("counted as reached too early")
	}
	a.sendNext(ctx, "email", mail, emailPatience)
	if !getVote(t, a, v.ID).Ballots[0].Reached {
		t.Fatal("the email doesn't count")
	}
}

func TestTestVoteReachesOnlyTheAdmin(t *testing.T) {
	a, _, d := library(t)
	_ = a.st.SetBool("test_mode", true)
	_ = a.st.SetBool("delete_real", true)
	v := begin(t, a, []string{"nora"}, "movie:2")
	want(t, box(t, a), `nora\|whatsapp\|queued\|\[Test\. Would go to nora: .*\]\nDo you still want Movie 2\?.*`)
	var addr string
	_ = a.st.db.QueryRow(`SELECT address FROM outbox`).Scan(&addr)
	if addr != "919000000001" || !v.Test {
		t.Fatal(addr)
	}
	public(a, "POST", "/v/"+v.Ballots[0].Code, url.Values{"title": {fmt.Sprint(v.Titles[0].ID)}, "choice": {"keep"}})
	v = finish(t, a, v)
	sh, _ := a.shelf(context.Background(), false)
	if m, _ := sh.find("movie:2"); m.KeptUntil != 0 {
		t.Fatal("a test vote keeps something")
	}
	_, _ = a.st.db.Exec(`UPDATE vote_titles SET outcome='go'`)
	b := signIn(t, a)
	page := b.do("GET", fmt.Sprintf("/votes/%d/delete?t=%d", v.ID, v.Titles[0].ID), nil).Body.String()
	if !strings.Contains(page, "test vote") || strings.Contains(page, "for good</button>") {
		t.Fatal(page)
	}
	b.do("POST", fmt.Sprintf("/votes/%d/delete", v.ID), url.Values{"t": {fmt.Sprint(v.Titles[0].ID)}, "sum": {sum(page)}})
	if len(d.changes) != 0 {
		t.Fatal("a test vote deleted something:", d.changes)
	}
}

func signIn(t *testing.T, a *App) *browser {
	b := &browser{t: t, h: a.panel.handler()}
	b.cookie = strings.Split(b.do("POST", "/login", url.Values{"user": {"rohan"}, "pass": {"right"}}).Header().Get("Set-Cookie"), ";")[0]
	return b
}

func sum(page string) string {
	if m := regexp.MustCompile(`name="sum" value="([0-9a-f]+)"`).FindStringSubmatch(page); m != nil {
		return m[1]
	}
	return ""
}

func plan(t *testing.T, a *App, v Vote, extras ...string) Plan {
	t.Helper()
	ids, x := map[int64]bool{}, map[string]bool{}
	for _, vt := range v.Titles {
		ids[vt.ID] = true
	}
	for _, e := range extras {
		x[e] = true
	}
	p, _, err := a.votePlan(context.Background(), v, ids, nil, x)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func describe(p Plan) string {
	s := fmt.Sprintf("frees %d stays %d loose %d", p.Frees/mb, p.Stays/mb, p.Loose/mb)
	for _, t := range p.Titles {
		if t.Problem != "" {
			s += " | " + t.Name + ": " + t.Problem
		}
	}
	slices.SortFunc(p.Torrents, func(x, y PlanTorrent) int { return strings.Compare(x.Hash, y.Hash) })
	for _, t := range p.Torrents {
		s += fmt.Sprintf(" | %s %v %s", t.Hash, t.Remove, t.Why)
	}
	return s
}

func TestWhatDeletingWouldDo(t *testing.T) {
	for name, c := range map[string]struct {
		keys, extras []string
		want         string
	}{
		"with its torrent":            {[]string{"movie:1"}, nil, "frees 100 stays 0 loose 0 | a true "},
		"without a torrent":           {[]string{"movie:2"}, nil, "frees 100 stays 0 loose 0"},
		"something else in there":     {[]string{"movie:3"}, nil, "frees 0 stays 100 loose 0 | c false stays, because it also holds a file that isn't in your library"},
		"something else, ticked":      {[]string{"movie:3"}, []string{"c"}, "frees 170 stays 0 loose 0 | c true "},
		"a copy nobody knows":         {[]string{"movie:4"}, nil, "frees 0 stays 100 loose 100"},
		"half of a pack":              {[]string{"season:900:4"}, nil, "frees 0 stays 120 loose 0 | pack false stays, because it also holds The Young Offenders season 5"},
		"half of a pack, ticked":      {[]string{"season:900:4"}, []string{"pack"}, "frees 0 stays 120 loose 0 | pack false stays, because it also holds The Young Offenders season 5"},
		"the whole pack":              {[]string{"season:900:4", "season:900:5"}, nil, "frees 240 stays 0 loose 0 | pack true "},
		"never touches other torrent": {[]string{"movie:1", "movie:2", "movie:4"}, []string{"unrelated"}, "frees 200 stays 100 loose 100 | a true "},
	} {
		t.Run(name, func(t *testing.T) {
			a, _, d := library(t)
			v := finish(t, a, begin(t, a, []string{"nora"}, c.keys...))
			if got := describe(plan(t, a, v, c.extras...)); got != c.want {
				t.Errorf("\n got %s\nwant %s", got, c.want)
			}
			if len(d.changes) != 0 {
				t.Fatal("looking changed something:", d.changes)
			}
		})
	}
}

func TestWhatStopsADelete(t *testing.T) {
	for name, c := range map[string]struct {
		f    func(*App, *world, *disk, Vote)
		want string
	}{
		"watched since": {func(_ *App, _ *world, d *disk, _ Vote) {
			d.plays = []map[string]any{{"Id": "m1", "Type": "Movie", "UserData": map[string]any{"LastPlayedDate": time.Now().Add(time.Minute)}}}
		}, "nora watched it just now, after the vote started."},
		"drive not open": {func(_ *App, _ *world, d *disk, _ Vote) { d.movie[1] = "/nowhere/m1.mkv" }, "Its files can't be seen right now."},
		"already gone":   {func(_ *App, _ *world, d *disk, _ Vote) { delete(d.movie, 1) }, "It isn't on the disk any more."},
		"requested since": {func(a *App, _ *world, _ *disk, _ Vote) {
			_, _ = a.st.db.Exec(`UPDATE items SET requested_at=? WHERE tmdb=1`, now()+60)
		}, "nora requested it after the vote started."},
		"kept": {func(a *App, _ *world, _ *disk, v Vote) { _, _ = a.st.db.Exec(`UPDATE vote_titles SET outcome='keep'`) }, "Someone wants to keep it."},
	} {
		t.Run(name, func(t *testing.T) {
			a, w, d := library(t)
			v := finish(t, a, begin(t, a, []string{"nora"}, "movie:1"))
			w.set(func() { c.f(a, w, d, v) })
			p := plan(t, a, getVote(t, a, v.ID))
			if p.Ready != 0 || !strings.HasPrefix(p.Titles[0].Problem, c.want) || len(p.Torrents) != 0 {
				t.Fatalf("%+v", p)
			}
			_ = a.st.SetBool("delete_real", true)
			if _, err := a.remove(context.Background(), p); err == nil || len(d.changes) != 0 {
				t.Fatal(err, d.changes)
			}
		})
	}
}

func TestDryRunNeverDeletes(t *testing.T) {
	a, _, d := library(t)
	v := finish(t, a, begin(t, a, []string{"nora"}, "movie:1", "season:900:4", "season:900:5"))
	b := signIn(t, a)
	q := url.Values{}
	for _, vt := range v.Titles {
		q.Add("t", fmt.Sprint(vt.ID))
	}
	path := fmt.Sprintf("/votes/%d/delete", v.ID)
	page := b.do("GET", path+"?"+q.Encode(), nil).Body.String()
	for _, s := range []string{"Dry run", "356 MB would be free", "Movie 1", "torrent pack", "The Young Offenders season 5"} {
		if !strings.Contains(page, s) {
			t.Errorf("the page lacks %q", s)
		}
	}
	if strings.Contains(page, "for good</button>") {
		t.Error("there is a delete button")
	}
	q.Set("sum", sum(page))
	b.do("POST", path, q)
	if s := b.do("GET", fmt.Sprint("/votes/", v.ID), nil).Body.String(); !strings.Contains(s, "dry run, so nothing was deleted") {
		t.Error(s)
	}
	// and with the page skipped: every single step refuses
	p := plan(t, a, v)
	if _, err := a.remove(context.Background(), p); err != errDryRun {
		t.Error(err)
	}
	if err := a.removeSeason(context.Background(), p.Titles[1].Title); err != errDryRun {
		t.Error(err)
	}
	if len(d.changes) != 0 || !d.left("movies/m1.mkv") || !d.left("torrents/m1.mkv") {
		t.Fatal("a dry run changed something:", d.changes)
	}
}

func TestRealDelete(t *testing.T) {
	a, w, d := library(t)
	_ = a.st.SetBool("delete_real", true)
	v := finish(t, a, begin(t, a, []string{"nora"}, "movie:1", "season:900:4", "season:900:5"))
	b := signIn(t, a)
	path := fmt.Sprintf("/votes/%d/delete", v.ID)
	q := url.Values{"t": {fmt.Sprint(v.Titles[0].ID), fmt.Sprint(v.Titles[1].ID)}} // season 5 isn't ticked
	page := b.do("GET", path+"?"+q.Encode(), nil).Body.String()
	if !strings.Contains(page, "Delete 2 titles for good</button>") {
		t.Fatal(page)
	}
	// something changes between looking and pressing
	w.set(func() { d.season[4][43] = d.file("tv/s4e3.mkv", 60*mb+43) })
	q.Set("sum", sum(page))
	b.do("POST", path, q)
	if s := b.do("GET", "/votes", nil).Body.String(); !strings.Contains(s, "something changed since you looked") || len(d.changes) != 0 {
		t.Fatal(d.changes)
	}
	page = b.do("GET", path+"?"+url.Values{"t": q["t"]}.Encode(), nil).Body.String()
	q.Set("sum", sum(page))
	b.do("POST", path, q)
	if got := strings.Join(d.changes, "; "); got != "torrents a files=true; radarr delete 1001?deleteFiles=true&addImportExclusion=false; sonarr series; sonarr files [41 42 43]" {
		t.Fatal(got)
	}
	for f, stays := range map[string]bool{"movies/m1.mkv": false, "torrents/m1.mkv": false, "tv/s4e1.mkv": false, "tv/s4e3.mkv": false,
		"tv/s5e1.mkv": true, "tv/s5e2.mkv": true, "torrents/pack/s4e1.mkv": true, "movies/m2.mkv": true, "torrents/other.iso": true, "torrents/game.iso": true} {
		if d.left(f) != stays {
			t.Errorf("%s: still there %v, want %v", f, !stays, stays)
		}
	}
	if s := fmt.Sprint(d.putBody["seasons"]); s != "[map[monitored:false seasonNumber:4] map[monitored:true seasonNumber:5]]" || d.putBody["qualityProfileId"] != float64(3) || d.putBody["monitored"] != true {
		t.Fatal("Sonarr's settings changed too much:", d.putBody)
	}
	v = getVote(t, a, v.ID)
	if v.Titles[0].DeletedAt == 0 || v.Titles[1].DeletedAt == 0 || v.Titles[2].DeletedAt != 0 {
		t.Fatalf("%+v", v.Titles)
	}
	if s := readAll(b.do("GET", fmt.Sprint("/votes/", v.ID), nil).Body); !strings.Contains(s, "Deleted 2 titles") {
		t.Fatal(s)
	}
	// pressing again does nothing more
	n := len(d.changes)
	b.do("POST", path, q)
	if len(d.changes) != n {
		t.Fatal(d.changes[n:])
	}
}

func readAll(r io.Reader) string { b, _ := io.ReadAll(r); return string(b) }

func TestDeleteThatFails(t *testing.T) {
	for name, c := range map[string]struct{ refuse, changes string }{
		"qBittorrent refuses": {"torrents", ""},
		"Radarr refuses":      {"radarr", "torrents a files=true"},
		"Sonarr refuses":      {"sonarr series", "torrents a files=true; radarr delete 1001?deleteFiles=true&addImportExclusion=false"},
	} {
		t.Run(name, func(t *testing.T) {
			a, _, d := library(t)
			_ = a.st.SetBool("delete_real", true)
			d.refuse = c.refuse
			v := finish(t, a, begin(t, a, []string{"nora"}, "movie:1", "season:900:4"))
			b := signIn(t, a)
			path := fmt.Sprintf("/votes/%d/delete", v.ID)
			q := url.Values{"t": {fmt.Sprint(v.Titles[0].ID), fmt.Sprint(v.Titles[1].ID)}}
			q.Set("sum", sum(b.do("GET", path+"?"+q.Encode(), nil).Body.String()))
			b.do("POST", path, q)
			if got := strings.Join(d.changes, "; "); got != c.changes {
				t.Fatal(got)
			}
			if s := readAll(b.do("GET", "/votes", nil).Body); !strings.Contains(s, "Deleting stopped") {
				t.Fatal("no word about it")
			}
			if !d.left("tv/s4e1.mkv") || d.left("movies/m1.mkv") != (c.refuse != "sonarr series") {
				t.Fatal("the wrong files are gone")
			}
		})
	}
}

func TestStartVoteWithSomeNumbers(t *testing.T) {
	ctx := context.Background()
	a, _ := party(t) // kevin (…2222) watched movie 1 and movie 4, nora (…3210 and …6789) requested movie 1 and movie 2
	number(t, a, "nora", "919123456789")
	b := signIn(t, a)
	wa := &fakeSender{ready: true}
	path := "/votes/ask?t=movie:1&t=movie:4"
	page := b.do("GET", path, nil).Body.String()
	has(t, page, []string{"WhatsApp …2222", "WhatsApp …3210", "WhatsApp …6789", "WhatsApp …0001"}, "WhatsApp …3210, WhatsApp", "9123456789")
	if strings.Count(page, " checked") != 3 || strings.Count(page, "Movie 1: requested it") != 2 { // the suggested ones, each number by itself
		t.Fatal(page)
	}
	kevin, nora2 := keyOf(t, page, "…2222"), keyOf(t, page, "…6789")
	start := func(keys ...string) string {
		return b.do("POST", "/votes/start", url.Values{"t": {"movie:1", "movie:4"}, "days": {"3"}, "n": keys}).Header().Get("Location")
	}
	flash := func() string { return b.do("GET", "/votes", nil).Body.String() }

	// nothing ticked, or a number that is gone by now: no vote at all, instead of one without that person
	if l := start(); !strings.HasPrefix(l, "/votes/ask?") || !strings.Contains(flash(), "Tick at least one number") {
		t.Fatal(l)
	}
	a.heard("919123456789", "STOP")
	if l := start(kevin, nora2); !strings.HasPrefix(l, "/votes/ask?") || !strings.Contains(flash(), "a number you ticked was just removed or switched off") {
		t.Fatal(l)
	}
	if start("999:0"); len(wa.all(a)) != 0 {
		t.Fatal("something went out")
	}
	has(t, b.do("GET", path, nil).Body.String(), []string{"…3210"}, "…6789")
	a.heard("919123456789", "START")

	// one number of somebody with two
	if l := start(kevin, nora2, nora2); l != "/votes/1" {
		t.Fatal(l, flash())
	}
	want(t, wa.all(a), `919222222222: Do you still want these 2 titles\?(.|\n)*`, `919123456789: Do you still want Movie 1\? You requested it and watched it on(.|\n)*`)
	v := getVote(t, a, 1)
	if len(v.Ballots) != 2 || v.Ballots[0].Who != "kevin" || v.Ballots[1].Who != "nora (…6789)" { // it says which one
		t.Fatal(v.Ballots)
	}
	// only the number that was asked counts, and the other one can still be asked later
	_ = a.choose(ctx, v.Ballots[1].Code, v.Titles[0].ID, false)
	l, err := a.askable(ctx, getVote(t, a, 1))
	var left []string
	for _, x := range l {
		left = append(left, x.Name+" "+targets(x))
	}
	if s := strings.Join(left, "; "); err != nil || s != "nora WhatsApp …3210; rohan WhatsApp …0001" {
		t.Fatal(s, err)
	}
	page = b.do("GET", "/votes/1/ask", nil).Body.String()
	b.do("POST", "/votes/1/ask", pick(keyOf(t, page, "…3210")))
	if v = getVote(t, a, 1); len(v.Ballots) != 3 || v.Ballots[2].Who != "nora (…3210)" {
		t.Fatal(v.Ballots)
	}

	// somebody with only an email, and somebody who can't be reached, have one line each
	_ = a.cancelVote(ctx, v)
	_, _ = a.st.db.Exec(`DELETE FROM numbers WHERE phone='919222222222'`)
	a.forgetShelf()
	page = b.do("GET", path, nil).Body.String()
	has(t, page, []string{"no number or email", "you decide"})
	kevin = keyOf(t, page, "<b>kevin</b>")
	nora1 := keyOf(t, page, "…3210")
	if l := start(kevin, nora1); l != "/votes/2" {
		t.Fatal(l, flash())
	}
	if v = getVote(t, a, 2); v.Ballots[0].Channel != "none" || v.Ballots[0].Who != "kevin" {
		t.Fatal(v.Ballots)
	}
	_ = a.cancelVote(ctx, v)
	_, _ = a.st.db.Exec(`UPDATE people SET email='kevin@example.com',email_edited=1 WHERE name='kevin'`)
	if l := start(kevin); l != "/votes/3" {
		t.Fatal(l, flash())
	}
	if v = getVote(t, a, 3); len(v.Ballots) != 1 || v.Ballots[0].Channel != "email" {
		t.Fatal(v.Ballots)
	}
}

func TestVotePages(t *testing.T) {
	a, _, d := library(t)
	b := signIn(t, a)
	d.plays = []map[string]any{{"Id": "m1", "Type": "Movie", "UserData": map[string]any{"LastPlayedDate": "2026-02-01T10:00:00Z"}}}
	for path, has := range map[string][]string{
		"/votes":                  {"No votes yet"},
		"/votes/new":              {`id="find"`, "Movie 1", "last watched 1 Feb 2026", "requested by nora", "104 MB wouldn't be freed", "80.0 GB free of 998 GB"},
		"/votes/new?sort=watched": {"Movie 2"},
		"/votes/ask?t=movie:1&t=season%3A900%3A4": {"nora", "Movie 1: requested it", "This is what nora gets.", "• Movie 1: you requested it", "• The Young Offenders season 4: you requested it"},
	} {
		s := b.do("GET", path, nil).Body.String()
		for _, x := range has {
			if !strings.Contains(s, x) {
				t.Errorf("%s lacks %q", path, x)
			}
		}
	}
	nz, _ := a.st.People(`WHERE name='nora'`)
	r := b.do("POST", "/votes/start", url.Values{"t": {"movie:1"}, "n": {askKey(nz[0])}, "days": {"3"}})
	if r.Header().Get("Location") != "/votes/1" {
		t.Fatal(r.Header())
	}
	if s := b.do("GET", "/votes/1", nil).Body.String(); !strings.Contains(s, "Vote is running") || !strings.Contains(s, "on its way") {
		t.Fatal(s)
	}
	b.do("POST", "/votes/1/end", nil)
	if s := b.do("GET", "/votes/1", nil).Body.String(); !strings.Contains(s, "you decide") {
		t.Fatal(s)
	}
	want(t, box(t, a), `nora\|whatsapp\|cancelled\|.*`)
	b.do("POST", "/votes/start", url.Values{"t": {"movie:1"}, "n": {askKey(nz[0])}, "days": {"3"}})
	b.do("POST", "/votes/2/cancel", nil)
	if v := getVote(t, a, 2); v.State != "cancelled" {
		t.Fatal(v.State)
	}
	if s := public(a, "GET", "/v/"+getVote(t, a, 2).Ballots[0].Code, nil).Body.String(); !strings.Contains(s, "It was cancelled") {
		t.Fatal(s)
	}
	// qBittorrent's login
	b.do("POST", "/setup/qbittorrent", url.Values{"url": {a.cfg.QBitURL}, "user": {"admin"}, "pass": {"wrong"}})
	if a.qbitReady() {
		t.Fatal("a wrong password works")
	}
	b.do("POST", "/setup/qbittorrent", url.Values{"url": {a.cfg.QBitURL}, "user": {"admin"}, "pass": {"torrentpass"}})
	if !a.qbitReady() {
		t.Fatal("the right password doesn't work")
	}
	if s := b.do("GET", "/setup", nil).Body.String(); strings.Contains(s, "torrentpass") || !strings.Contains(s, "Dry run: nothing can be deleted") {
		t.Fatal("setup page")
	}
	if len(d.changes) != 0 {
		t.Fatal(d.changes)
	}
}

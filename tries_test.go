package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// slowJellyfin checks passwords and takes its time, like the real one. asked counts how often it had to.
func slowJellyfin(t *testing.T, a *App) (asked *atomic.Int64, broken *atomic.Bool) {
	t.Helper()
	asked, broken = new(atomic.Int64), new(atomic.Bool)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Sessions/Logout" {
			return
		}
		if r.URL.Path != "/Users/AuthenticateByName" { // a sign-in that was passed on
			http.Error(w, "no", 401)
			return
		}
		asked.Add(1)
		var b struct{ Username, Pw string }
		_ = json.NewDecoder(r.Body).Decode(&b)
		time.Sleep(40 * time.Millisecond)
		id := map[string]string{"nora": "b1", "rohan": jfAdmin}[strings.ToLower(b.Username)]
		switch {
		case broken.Load():
			http.Error(w, "down", 500)
		case id == "" || b.Pw != "right":
			http.Error(w, "no", 401)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": id, "Name": b.Username, "Policy": map[string]any{"IsAdministrator": id == jfAdmin}}})
		}
	}))
	t.Cleanup(s.Close)
	_ = a.st.Set("jellyfin_url", s.URL)
	return
}

func tryPassword(ctx context.Context, h http.Handler, user, pass, ip string) int {
	r := httptest.NewRequest("POST", "https://vote.example/login", strings.NewReader(url.Values{"user": {user}, "pass": {pass}}.Encode())).WithContext(ctx)
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.Header.Set("Cf-Connecting-Ip", ip)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

// atOnce does something n times at the same moment and counts the answers.
func atOnce(n int, f func(i int) int) map[int]int {
	var wg sync.WaitGroup
	var mu sync.Mutex
	got, start := map[int]int{}, make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			c := f(i)
			mu.Lock()
			got[c]++
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()
	return got
}

func (t *Tries) later(d time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, l := range t.made {
		for i := range l {
			l[i].at = l[i].at.Add(-d)
		}
	}
}

func (t *Tries) count() (n int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, l := range t.made {
		n += len(l)
	}
	return
}

func TestGuessesAtOnce(t *testing.T) {
	a, _ := setup(t)
	live(t, a)
	asked, _ := slowJellyfin(t, a)
	c := context.Background()
	for _, x := range []struct {
		what, user, ip string // %d: a different one each time
		h              http.Handler
		tries          *Tries
		most           int
	}{
		{"one name, many addresses", "nora", "10.0.0.%d", a.publicHandler(), &a.door.passwords, 6},
		{"one address, many names", "name%d", "10.0.0.1", a.publicHandler(), &a.door.passwords, 12},
		{"many names, many addresses", "name%d", "10.0.0.%d", a.publicHandler(), &a.door.passwords, 60},
		{"the panel", "rohan", "10.0.0.%d", a.panel.handler(), &a.panel.tries, 4},
		{"the panel, other names", "name%d", "10.0.0.%d", a.panel.handler(), &a.panel.tries, 4},
	} {
		asked.Store(0)
		each := func(s string, i int) string { return strings.ReplaceAll(s, "%d", fmt.Sprint(i)) }
		got := atOnce(200, func(i int) int { return tryPassword(c, x.h, each(x.user, i), "guess", each(x.ip, i)) })
		if got[401] != x.most || got[429] != 200-x.most || asked.Load() > int64(x.most) {
			t.Errorf("%s: %v, Jellyfin was asked %d times", x.what, got, asked.Load())
		}
		me := map[bool]string{true: "rohan", false: "nora"}[x.tries == &a.panel.tries]
		if x.user == me || x.most == 60 { // even the right password has to wait now
			if s := tryPassword(c, x.h, me, "right", "10.0.9.9"); s != 429 {
				t.Errorf("%s: not blocked: %d", x.what, s)
			}
		}
		x.tries.later(16 * time.Minute)
		if s := tryPassword(c, x.h, me, "right", "10.0.0.1"); s != 303 {
			t.Errorf("%s: still blocked after 15 minutes: %d", x.what, s)
		}
		if n := x.tries.count(); n != 0 {
			t.Errorf("%s: %d tries left over", x.what, n)
		}
	}
}

func TestOnlyWrongPasswordsCount(t *testing.T) {
	a, _ := setup(t)
	live(t, a)
	_, broken := slowJellyfin(t, a)
	c, h := context.Background(), a.publicHandler()
	right := func(int) int { return tryPassword(c, h, "nora", "right", "10.0.0.1") }
	for range 4 {
		if got := atOnce(5, right); got[303] != 5 {
			t.Fatal("right passwords used up the limit:", got)
		}
	}
	broken.Store(true)
	if got := atOnce(5, right); got[502] != 5 {
		t.Fatal(got)
	}
	for range 5 {
		if s := tryPassword(c, a.panel.handler(), "rohan", "right", "10.0.0.1"); s != 502 {
			t.Fatal(s)
		}
	}
	broken.Store(false)
	if n := a.door.passwords.count() + a.panel.tries.count(); n != 0 {
		t.Fatal("tries counted although Jellyfin was down:", n)
	}
	if s := right(0); s != 303 {
		t.Fatal(s)
	}
	// hanging up before the answer doesn't give a try back
	gone, hangUp := context.WithCancel(c)
	hangUp()
	for range 6 {
		tryPassword(gone, h, "nora", "guess", "10.0.0.1")
	}
	for range 4 {
		tryPassword(gone, a.panel.handler(), "rohan", "guess", "10.0.0.1")
	}
	if x, y := right(0), tryPassword(c, a.panel.handler(), "rohan", "right", "10.0.0.1"); x != 429 || y != 429 {
		t.Fatal(x, y)
	}
}

func TestOldSignInsHaveTheirOwnList(t *testing.T) {
	a, _ := setup(t)
	live(t, a)
	slowJellyfin(t, a)
	c, h := context.Background(), a.publicHandler()
	old := func(ip string) int { return oldSignIn(h, "wrongwrongwrongwrong", ip) }
	for range 20 { // a browser with an old sign-in, opened again and again
		if s := old("10.0.0.1"); s != 403 {
			t.Fatal(s)
		}
	}
	if s := tryPassword(c, h, "nora", "right", "10.0.0.1"); s != 303 {
		t.Fatal("an old sign-in blocks the right password:", s)
	}
	for range 6 {
		tryPassword(c, h, "nora", "guess", "10.0.0.2")
	}
	atOnce(100, func(i int) int { // junk from very many addresses
		for n := range 52 {
			old(fmt.Sprintf("2001:db8:%x:%x::1", i, n))
		}
		return 0
	})
	if s := tryPassword(c, h, "nora", "right", "10.0.0.3"); s != 429 {
		t.Fatal("junk made it forget the wrong tries:", s)
	}
	if n := len(a.door.signIns.made); n > maxKeys+1 {
		t.Fatal("it remembers too much:", n)
	}
}

func oldSignIn(h http.Handler, token, ip string) int {
	r := httptest.NewRequest("POST", "https://watch.example/votes", strings.NewReader(token))
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.Header.Set("Cf-Connecting-Ip", ip)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

func TestSameName(t *testing.T) {
	for _, s := range []string{"Sofia", "SOFIA", "sofia", "\u017fofia"} { // the last one starts with a long s
		if sameName(s) != "sofia" {
			t.Error(s, sameName(s))
		}
	}
	if sameName("sofia") == sameName("s\u043efia") { // a Cyrillic o is another letter, also for Jellyfin
		t.Error("two different names are treated as one")
	}
}

func TestOneHomeIsOneAddress(t *testing.T) {
	key := func(ip string) string {
		r := httptest.NewRequest("GET", "https://vote.example/", nil)
		r.Header.Set("Cf-Connecting-Ip", ip)
		return from(r)
	}
	if key("2001:db8:1:2::1") != key("2001:db8:1:2:ffff::9") || key("2001:db8:1:2::1") == key("2001:db8:1:3::1") {
		t.Error("an IPv6 network should count as one address")
	}
	if key("192.0.2.1") == key("192.0.2.2") || key("::ffff:192.0.2.1") != key("192.0.2.1") {
		t.Error("IPv4 addresses should each count by themselves")
	}
	if key("nonsense") != "ip 192.0.2.1" { // the address it came from, in tests always this one
		t.Error(key("nonsense"))
	}
}

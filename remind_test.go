package main

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
)

func pick(l ...string) url.Values { return url.Values{"n": l} }

func keys(l ...string) map[string]bool {
	m := map[string]bool{}
	for _, s := range l {
		m[s] = true
	}
	return m
}

// rows shows the lines of the reminder page: who, where to, answered or not, and what stops it.
func rows(t *testing.T, a *App, v Vote) (s string, key map[string]string) {
	t.Helper()
	l, err := a.lines(context.Background(), v)
	if err != nil {
		t.Fatal(err)
	}
	key = map[string]string{}
	var out []string
	for _, x := range l {
		out = append(out, strings.TrimSpace(fmt.Sprintf("%s %s %v %s", x.to.Name, x.Target, x.Done, x.Why)))
		key[x.Target] = x.Key
	}
	return strings.Join(out, "; "), key
}

func TestRemind(t *testing.T) {
	ctx := context.Background()
	a, _ := party(t) // kevin (…2222) watched movie 1 and movie 4, nora (…3210 and …6789) requested movie 1 and movie 2
	number(t, a, "nora", "919123456789")
	b := signIn(t, a)
	_ = a.st.SetBool("vote_polls", true)
	wa := &fakeSender{ready: true}
	v := begin(t, a, []string{"kevin", "nora"}, "movie:1", "movie:2", "movie:4")
	if s, _ := rows(t, a, v); strings.Count(s, "a message is on its way") != 3 {
		t.Fatal(s)
	}
	wa.all(a)
	_, _ = a.st.db.Exec(`UPDATE outbox SET created=created-3600`)
	page := func() string { return b.do("GET", "/votes/1/remind", nil).Body.String() }
	has(t, b.do("GET", "/votes/1", nil).Body.String(), []string{`href="/votes/1/remind"`, `href="/votes/1/ask"`})
	has(t, page(), []string{"Still to answer", "WhatsApp …2222", "WhatsApp …3210", "WhatsApp …6789", "No answer yet."}, "Already answered", "disabled", "9222222222")
	_, key := rows(t, a, v)
	// one number of somebody with two
	b.do("POST", "/votes/1/remind", pick())
	b.do("POST", "/votes/1/remind", pick("1:1", "x", "999:0"))
	if l := wa.all(a); len(l) != 0 {
		t.Fatal("sent without a tick:", l)
	}
	if r := b.do("POST", "/votes/1/remind", pick(key["WhatsApp …6789"]), "Sec-Fetch-Site", "cross-site"); r.Code != 403 {
		t.Fatal(r.Code)
	}
	b.do("POST", "/votes/1/remind", pick(key["WhatsApp …6789"]))
	b.do("POST", "/votes/1/remind", pick(key["WhatsApp …6789"])) // pressed twice
	want(t, wa.all(a), `919123456789: Reminder: do you still want these 2 titles\?\n(.|\n)*https://vote\.example/v/\w+`, `919123456789: POLL .*\[Movie 1\|Movie 2\|None, they can all go\] one=false`)
	has(t, page(), []string{"Reminded just now."})
	// somebody who answered one of two only hears about the other one
	link := func(who string) Ballot {
		for _, x := range getVote(t, a, v.ID).Ballots {
			if x.Who == who {
				return x
			}
		}
		t.Fatal(who)
		return Ballot{}
	}
	k := link("kevin")
	_ = a.choose(ctx, k.Code, v.Titles[0].ID, false)
	b.do("POST", "/votes/1/remind", pick(key["WhatsApp …2222"]))
	want(t, wa.all(a), `919222222222: Reminder: do you still want Movie 4\? You watched it on \d+ \w+ \d{4}\.\nPlease answer by .* No answer means it can go\.\nhttps://vote\.example/v/`+k.Code, `919222222222: POLL Keep Movie 4\? .* one=true`)
	// somebody who answered everything can be asked again, as often as the admin likes
	_ = a.choose(ctx, k.Code, v.Titles[2].ID, true)
	_, _ = a.st.db.Exec(`UPDATE outbox SET created=created-61,dedupe=dedupe||'x'`)
	has(t, page(), []string{"Already answered", "Keep: Movie 4. Can go: Movie 1.", "Reminded 1 minute ago.", "Changed your mind? Answer again:"})
	b.do("POST", "/votes/1/remind", pick(key["WhatsApp …2222"]))
	want(t, wa.all(a), `919222222222: Reminder: the vote about these 2 titles runs until \w+ \d+ \w+\.\n• Movie 1: you said it can go\n• Movie 4: you said Keep\nChanged your mind\? Answer again:\nhttps://vote\.example/v/`+k.Code, `919222222222: POLL .*\[Movie 1\|Movie 4\|None, they can all go\] one=false`)
	// the new poll replaces the old answer, and it is still one vote
	a.pollAnswer(ctx, wa.ids[len(wa.ids)-1], "919222222222", whatsmeow.HashPollOptions([]string{"Movie 1"}), 5)
	if x := getVote(t, a, v.ID); says(x, "kevin") != "Movie 1=keep Movie 4=go" || len(x.Ballots) != 3 {
		t.Fatal(says(x, "kevin"), len(x.Ballots))
	}
	// switched off, over, or a test
	a.heard("919222222222", "STOP")
	if s, _ := rows(t, a, getVote(t, a, v.ID)); !strings.HasSuffix(s, "kevin WhatsApp …2222 true this number is switched off") {
		t.Fatal(s)
	}
	_, _ = a.st.db.Exec(`UPDATE outbox SET created=created-61`)
	if n, err := a.remind(ctx, getVote(t, a, v.ID), keys(key["WhatsApp …2222"])); err == nil {
		t.Fatal("sent to somebody who said STOP", n)
	}
	old := getVote(t, a, v.ID)
	_ = a.st.SetBool("test_mode", true)
	if _, err := a.remind(ctx, old, keys(key["WhatsApp …6789"])); err == nil {
		t.Fatal("a reminder in test mode")
	}
	_ = a.st.SetBool("test_mode", false)
	_ = a.cancelVote(ctx, old)
	if _, err := a.remind(ctx, old, keys(key["WhatsApp …6789"])); err == nil || len(wa.all(a)) != 0 { // the page was still open
		t.Fatal("reminded about a vote that is over", err)
	}
	if r := b.do("GET", "/votes/1/remind", nil); r.Code != 303 {
		t.Fatal(r.Code)
	}
}

func TestRemindByEmailAndPage(t *testing.T) {
	ctx := context.Background()
	a, _ := party(t)
	_, _ = a.st.db.Exec(`DELETE FROM numbers WHERE phone='919222222222'`)
	_, _ = a.st.db.Exec(`UPDATE people SET email='kevin@example.com',email_edited=1 WHERE name='kevin'`)
	v := begin(t, a, []string{"kevin"}, "movie:1")
	em := &fakeSender{ready: true}
	a.sendNext(ctx, "email", em, emailPatience)
	_, _ = a.st.db.Exec(`UPDATE outbox SET created=created-61`)
	v = getVote(t, a, v.ID)
	s, key := rows(t, a, v)
	if s != "kevin email false" {
		t.Fatal(s)
	}
	if n, err := a.remind(ctx, v, keys(key["email"])); err != nil || len(n) != 1 {
		t.Fatal(n, err)
	}
	if _, err := a.remind(ctx, v, keys(key["email"])); err == nil { // two clicks at the same moment
		t.Fatal("reminded twice")
	}
	a.sendNext(ctx, "email", em, emailPatience)
	if len(em.got) != 2 || !strings.HasPrefix(em.got[1], "kevin@example.com: Reminder: do you still want Movie 1?") {
		t.Fatal(em.got)
	}
	// nora started one on the vote page and has two numbers: those have their own ballots, so no third line
	number(t, a, "nora", "919123456789")
	enter(t, a, "noraTokenNoraToken").do("POST", "/start", url.Values{"t": {"movie:2"}})
	(&fakeSender{ready: true}).all(a)
	if s, _ := rows(t, a, getVote(t, a, 2)); strings.Count(s, "nora") != 2 || strings.Count(s, "rohan") != 1 {
		t.Fatal(s)
	}
	// kevin only said Keep on the page: the reminder is about that, and belongs to the same ballot
	id := getVote(t, a, 2).Titles[0].ID
	number(t, a, "kevin", "919222222222")
	enter(t, a, "kevinTokenKevinToken").do("POST", "/answer", url.Values{"title": {fmt.Sprint(id)}, "choice": {"keep"}})
	_ = a.st.SetBool("vote_polls", true)
	_, key = rows(t, a, getVote(t, a, 2))
	if _, err := a.remind(ctx, getVote(t, a, 2), keys(key["WhatsApp …2222"])); err != nil {
		t.Fatal(err, key)
	}
	wa := &fakeSender{ready: true}
	want(t, wa.all(a), `919222222222: Reminder: the vote about Movie 2 runs until .*, and you said Keep\.\nChanged your mind\? Answer again:\nhttps://vote\.example/v/\w+(\n\n.*)?`, `919222222222: POLL Keep Movie 2\? .*`)
	before := len(getVote(t, a, 2).Ballots)
	a.pollAnswer(ctx, wa.ids[0], "919222222222", whatsmeow.HashPollOptions([]string{"It can go"}), 5)
	if x := getVote(t, a, 2); len(x.Ballots) != before || says(x, "kevin") != "Movie 2=go" {
		t.Fatal(says(x, "kevin"))
	}
}

func TestAskMore(t *testing.T) {
	a, _ := party(t)
	number(t, a, "nora", "919123456789")
	b := signIn(t, a)
	_ = a.st.SetBool("vote_polls", true)
	wa := &fakeSender{ready: true}
	v := begin(t, a, []string{"rohan"}, "movie:3", "movie:4")
	wa.all(a)
	key := func() map[string]string {
		l, err := a.askable(context.Background(), getVote(t, a, v.ID))
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		for _, p := range l {
			m[p.Numbers[0].Phone[8:]] = askKey(p)
		}
		return m
	}
	first := key()
	if len(first) != 3 {
		t.Fatal(first)
	}
	has(t, b.do("GET", "/votes/1/ask", nil).Body.String(), []string{"nora", "kevin", "…3210", "…6789", "Movie 4: watched it on", "Do you still want Movie 3 and Movie 4?", "A WhatsApp poll follows it"}, "rohan</b>", "(…")
	b.do("POST", "/votes/1/ask", pick())
	b.do("POST", "/votes/1/ask", pick("1:1", "999:0", "x"))
	if s := wa.all(a); len(s) != 0 || len(getVote(t, a, v.ID).Ballots) != 1 {
		t.Fatal(s)
	}
	b.do("POST", "/votes/1/ask", pick(first["6789"], first["2222"]))
	b.do("POST", "/votes/1/ask", pick(first["6789"], first["2222"])) // twice
	s := strings.Join(wa.all(a), "\n")
	has(t, s, []string{"919222222222: Do you still want Movie 4? You watched it on", "919222222222: POLL Keep Movie 4?", "919123456789: Do you still want Movie 3 and Movie 4?\nPlease", "[Movie 3|Movie 4|None, they can all go]"}, "3210")
	if strings.Count(s, "Do you still want") != 2 || strings.Count(s, "POLL") != 2 {
		t.Fatal(s)
	}
	v = getVote(t, a, v.ID)
	var who []string
	for _, x := range v.Ballots {
		who = append(who, x.Who)
	}
	if s := strings.Join(who, ", "); s != "rohan, kevin, nora (…6789)" && s != "rohan, nora (…6789), kevin" {
		t.Fatal(s)
	}
	// the other number of the same person can still be asked, and has its own vote
	if m := key(); len(m) != 1 || m["3210"] == "" {
		t.Fatal(m)
	}
	b.do("POST", "/votes/1/ask", pick(first["3210"]))
	if v = getVote(t, a, v.ID); len(v.Ballots) != 4 || len(key()) != 0 {
		t.Fatalf("%+v", v.Ballots)
	}
	// silence only holds up what they requested or watched
	_, _ = a.st.db.Exec(`UPDATE outbox SET status='delivered'`)
	v = finish(t, a, v)
	if len(v.Titles[0].Silent) != 0 || strings.Join(v.Titles[1].Silent, "") != "kevin" {
		t.Fatalf("%+v", v.Titles)
	}
	if r := b.do("GET", "/votes/1/ask", nil); r.Code != 303 {
		t.Fatal("still offers to ask:", r.Code)
	}
}

// Somebody who already has a say isn't asked again, somebody who couldn't be reached at first is.
func TestAskMoreKeepsOneVote(t *testing.T) {
	ctx := context.Background()
	a, _ := party(t)
	v := begin(t, a, []string{"rohan"}, "movie:3")
	k := enter(t, a, "kevinTokenKevinToken")
	stale := getVote(t, a, v.ID)
	all, _ := a.askable(ctx, stale)
	key := keys()
	for _, p := range all {
		if p.Name == "kevin" {
			key[askKey(p)] = true
		}
	}
	k.do("POST", "/answer", url.Values{"title": {fmt.Sprint(v.Titles[0].ID)}, "choice": {"keep"}})
	sh, _ := a.shelf(ctx, false)
	for _, x := range []Vote{getVote(t, a, v.ID), stale} {
		if n, err := a.askMore(ctx, x, sh, key); err == nil {
			t.Fatal("asked somebody who already said Keep:", n)
		}
	}
	_, _ = a.st.db.Exec(`DELETE FROM choices`)
	_, _ = a.st.db.Exec(`UPDATE ballots SET channel='none' WHERE channel='page'`)
	stale = getVote(t, a, v.ID)
	if n, err := a.askMore(ctx, stale, sh, key); err != nil || len(n) != 1 {
		t.Fatal(n, err)
	}
	if _, err := a.askMore(ctx, stale, sh, key); err == nil { // two clicks at the same moment
		t.Fatal("asked twice")
	}
	if v = getVote(t, a, v.ID); len(v.Ballots) != 2 {
		t.Fatalf("two votes for one number: %+v", v.Ballots)
	}
	_ = a.cancelVote(ctx, v)
	_, _ = a.st.db.Exec(`DELETE FROM ballots`)
	if _, err := a.askMore(ctx, stale, sh, key); err == nil {
		t.Fatal("asked about a vote that is over")
	}
}

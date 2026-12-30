package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
)

// all sends everything that waits, and says what went out.
func (f *fakeSender) all(a *App) []string {
	f.got = nil
	for a.sendNext(context.Background(), "whatsapp", f, waPatience) {
	}
	return f.got
}

func says(v Vote, who string) string {
	var out []string
	for _, b := range v.Ballots {
		for _, t := range v.Titles {
			if keep, said := b.Choices[t.ID]; said && b.Who == who {
				out = append(out, t.Name+map[bool]string{true: "=keep", false: "=go"}[keep])
			}
		}
	}
	return strings.Join(out, " ")
}

func TestVoteByPoll(t *testing.T) {
	ctx := context.Background()
	a, _ := party(t) // kevin watched movie 1 and movie 4, nora requested movie 1 and movie 2
	wa := &fakeSender{ready: true}
	begin(t, a, []string{"kevin"}, "movie:3")
	if l := wa.all(a); len(l) != 1 || strings.Contains(l[0], "POLL") {
		t.Fatal("polls are off, but got:", l)
	}
	_ = a.st.SetBool("vote_polls", true)
	v := begin(t, a, []string{"kevin", "nora"}, "movie:1", "movie:2", "movie:4")
	l := wa.all(a)
	const q = "POLL Which ones do you want to keep? Tick all of them, the rest can go. "
	want(t, l, `919222222222: Do you still want these 2 titles\?\n• .*\n• .*\nPlease answer by .*\nhttps://vote\.example/v/\w+(\n\n.*)?`,
		`919222222222: `+strings.ReplaceAll(q, "?", `\?`)+`\[Movie 1\|Movie 4\|None, they can all go\] one=false`,
		`919\d+: Do you still want these 2 titles\?(.|\n)*`, `919\d+: POLL .*\[Movie 1\|Movie 2\|None, they can all go\] one=false`)
	id := func(who string) (s string) {
		_ = a.st.db.QueryRow(`SELECT wa_id FROM outbox WHERE kind='poll' AND intended=? ORDER BY id DESC LIMIT 1`, who).Scan(&s)
		return
	}
	poll, at := id("kevin"), int64(1000)
	tick := func(l ...string) string {
		at++
		if r := a.pollAnswer(ctx, poll, "919222222222", whatsmeow.HashPollOptions(l), at); r != "" {
			t.Fatal("a normal answer got a reply:", r)
		}
		return says(getVote(t, a, v.ID), "kevin")
	}
	for _, c := range []struct {
		l    []string
		want string
	}{
		{[]string{"Movie 4"}, "Movie 1=go Movie 4=keep"},
		{[]string{"Movie 4", "Movie 1"}, "Movie 1=keep Movie 4=keep"},
		{[]string{"Movie 1"}, "Movie 1=keep Movie 4=go"}, // unticked again
		{[]string{"Movie 1", "None, they can all go"}, "Movie 1=keep Movie 4=go"},
		{[]string{"None, they can all go"}, "Movie 1=go Movie 4=go"},
		{nil, ""},
		{[]string{"something else"}, ""},
		{[]string{"Movie 1"}, "Movie 1=keep Movie 4=go"},
	} {
		if s := tick(c.l...); s != c.want {
			t.Fatalf("ticked %v: got %q, want %q", c.l, s, c.want)
		}
	}
	// nobody else, nothing older, no made-up poll
	if r := a.pollAnswer(ctx, poll, "919123456789", whatsmeow.HashPollOptions([]string{"Movie 4"}), at+1); r != "" {
		t.Fatal("somebody else got a reply:", r)
	}
	a.pollAnswer(ctx, poll, "919222222222", whatsmeow.HashPollOptions([]string{"Movie 4"}), at-1)
	a.pollAnswer(ctx, "", "919222222222", whatsmeow.HashPollOptions([]string{"Movie 4"}), at+1)
	if s := says(getVote(t, a, v.ID), "kevin"); s != "Movie 1=keep Movie 4=go" {
		t.Fatal(s)
	}
	if s := says(getVote(t, a, v.ID), "nora"); s != "" {
		t.Fatal("nora:", s)
	}
	// a Keep from the link isn't lost by ticking something else in the poll, unless they say "none"
	tick()
	if b := getVote(t, a, v.ID).Ballots[0]; b.AnsweredAt != 0 {
		t.Fatal("an empty poll counts as answered")
	}
	b := getVote(t, a, v.ID).Ballots[0]
	if err := a.choose(ctx, b.Code, getVote(t, a, v.ID).Titles[0].ID, true); err != nil {
		t.Fatal(err)
	}
	if s := tick("Movie 4"); s != "Movie 1=keep Movie 4=keep" {
		t.Fatal(s)
	}
	if s := tick(); s != "Movie 1=keep" {
		t.Fatal(s)
	}
	if s := tick("None, they can all go"); s != "Movie 1=go Movie 4=go" {
		t.Fatal(s)
	}
	tick("Movie 4")
	// when it is over
	_, _ = a.st.db.Exec(`UPDATE outbox SET status='delivered' WHERE kind='vote'`)
	v = finish(t, a, v)
	if s := outcomes(v); !strings.Contains(s, "Movie 4=keep (kevin wants to keep it)") || !strings.Contains(s, "Movie 1=go") {
		t.Fatal(s)
	}
	late := func() string {
		return a.pollAnswer(ctx, poll, "919222222222", whatsmeow.HashPollOptions([]string{"Movie 1"}), at+10)
	}
	if r := late(); r != "This vote is over, so that didn't count. The result:\nhttps://vote.example/v/"+b.Code {
		t.Fatal(r)
	}
	if r := late(); r != "" || says(getVote(t, a, v.ID), "kevin") != "Movie 1=go Movie 4=keep" {
		t.Fatal("said it twice, or it counted:", r)
	}
}

func TestPollProblems(t *testing.T) {
	ctx := context.Background()
	a, _ := party(t)
	_ = a.st.SetBool("vote_polls", true)
	_, _ = a.st.db.Exec(`UPDATE people SET email='kevin@example.com',email_edited=1 WHERE name='kevin'`)
	wa := &fakeSender{ready: true}
	v := begin(t, a, []string{"kevin"}, "movie:1")
	a.sendNext(ctx, "whatsapp", wa, waPatience)
	wa.err = errors.New("timeout")
	a.sendNext(ctx, "whatsapp", wa, waPatience)
	_, _ = a.st.db.Exec(`UPDATE outbox SET next_at=0`)
	a.sendNext(ctx, "whatsapp", wa, waPatience)
	if len(wa.keys) != 2 || len(wa.keys[0]) != 32 || string(wa.keys[0]) != string(wa.keys[1]) || wa.ids[0] != wa.ids[1] {
		t.Fatal("sending again changed the key or the id, so answers couldn't be read", wa.ids)
	}
	_, _ = a.st.db.Exec(`UPDATE outbox SET next_at=0,queued_at=queued_at-7200 WHERE kind='poll'`)
	a.sendNext(ctx, "whatsapp", wa, waPatience)
	var mails int
	_ = a.st.db.QueryRow(`SELECT count(*) FROM outbox WHERE channel='email'`).Scan(&mails)
	if l := box(t, a); mails != 0 || len(l) != 2 || !strings.Contains(l[1], "|failed|Keep Movie 1?\n○ Keep it\n○ It can go") {
		t.Fatal(l)
	}
	// one title: one choice. A poll that hasn't gone out yet stops with the vote
	wa.err = nil
	_ = a.cancelVote(ctx, v)
	v = begin(t, a, []string{"kevin"}, "movie:1")
	a.sendNext(ctx, "whatsapp", wa, waPatience)
	_ = a.cancelVote(ctx, v)
	if l := wa.all(a); len(l) != 0 {
		t.Fatal("sent after the vote was cancelled:", l)
	}
	v = begin(t, a, []string{"kevin"}, "movie:1")
	if l := wa.all(a); len(l) != 2 || !strings.HasSuffix(l[1], "POLL Keep Movie 1? [Keep it|It can go] one=true") {
		t.Fatal(l)
	}
	for i, c := range [][2]string{{"It can go", "Movie 1=go"}, {"Keep it", "Movie 1=keep"}, {"It can go", "Movie 1=go"}} {
		a.pollAnswer(ctx, wa.ids[len(wa.ids)-1], "919222222222", whatsmeow.HashPollOptions([]string{c[0]}), int64(i+1))
		if s := says(getVote(t, a, v.ID), "kevin"); s != c[1] {
			t.Fatal(c, s)
		}
	}
}

func TestPollChoices(t *testing.T) {
	long := strings.Repeat("é", 300)
	_, opts, _ := pollFor([]VoteTitle{{ID: 1, Name: "Go"}, {ID: 2, Name: "Go"}, {ID: 3, Name: long}, {ID: 4, Name: long}, {ID: 5, Name: "None, they can all go"}})
	seen := map[string]bool{}
	for _, o := range opts {
		if seen[o.Text] || len([]rune(o.Text)) > 100 {
			t.Error("the same twice, or too long:", o.Text)
		}
		seen[o.Text] = true
	}
	if q, _, _ := pollFor([]VoteTitle{{ID: 1, Name: long}}); len([]rune(q)) > 255 {
		t.Error(q)
	}
	a, _ := party(t)
	_ = a.st.SetBool("vote_polls", true)
	v := begin(t, a, []string{"kevin"}, "movie:3")
	for i := range maxPollTitles {
		_, _ = a.st.db.Exec(`INSERT INTO vote_titles(vote_id,key,kind,name,size) VALUES(?,?,'movie',?,1)`, v.ID, fmt.Sprint("movie:x", i), fmt.Sprint("X", i))
	}
	if l := (&fakeSender{ready: true}).all(a); len(l) != 1 { // 12 titles and "none" don't fit
		t.Fatal(l)
	}
}

func TestTestPoll(t *testing.T) {
	a, _ := party(t)
	if err := a.testPoll(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = a.testPoll(context.Background()) // a double click
	wa := &fakeSender{ready: true}
	want(t, wa.all(a), `\d+: POLL Test\. .*\[Example movie 1\|Example movie 2\|Example movie 3\|None, they can all go\] one=false`)
	var to string
	_ = a.st.db.QueryRow(`SELECT address FROM outbox`).Scan(&to)
	r := a.pollAnswer(context.Background(), wa.ids[0], to, whatsmeow.HashPollOptions([]string{"Example movie 3", "Example movie 1"}), 5)
	if !strings.HasPrefix(r, "It works: you ticked Example movie 1 and Example movie 3.\n") {
		t.Fatal(r)
	}
	if r := a.pollAnswer(context.Background(), wa.ids[0], to, nil, 6); !strings.HasPrefix(r, "It works: nothing is ticked now.") {
		t.Fatal(r)
	}
	b := signIn(t, a)
	b.do("POST", "/setup/options", map[string][]string{"vote_polls": {"1"}})
	if s := b.do("GET", "/setup", nil).Body.String(); !strings.Contains(s, `name="vote_polls" value="1" checked`) {
		t.Fatal("the switch isn't on")
	}
}

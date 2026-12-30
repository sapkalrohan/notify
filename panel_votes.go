package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (v Vote) AnsweredCount() (n int) {
	for _, b := range v.Ballots {
		if b.AnsweredAt > 0 {
			n++
		}
	}
	return
}

func (v Vote) Summary() string {
	c := map[string]int{}
	for _, t := range v.Titles {
		if t.DeletedAt > 0 {
			c["deleted"]++
		} else {
			c[t.Outcome]++
		}
	}
	var s []string
	for _, x := range [][2]string{{"go", "can go"}, {"ask", "for you to decide"}, {"keep", "to keep"}, {"deleted", "deleted"}} {
		if c[x[0]] > 0 {
			s = append(s, fmt.Sprint(c[x[0]], " ", x[1]))
		}
	}
	return strings.Join(s, ", ")
}

func (p *Panel) votes(w http.ResponseWriter, r *http.Request) {
	l, err := p.a.votes(r.Context(), `ORDER BY state='waiting' DESC, state='open' DESC, id DESC LIMIT 60`)
	if err != nil {
		p.bad("%v", err)
	}
	p.show(w, "votes", "Votes", map[string]any{"Votes": l, "QBit": p.a.qbitReady()})
}

// getShelf loads what is on disk, or explains why that isn't possible and sends the admin back.
func (p *Panel) getShelf(w http.ResponseWriter, r *http.Request) *Shelf {
	c, cancel := context.WithTimeout(r.Context(), 100*time.Second)
	defer cancel()
	sh, err := p.a.shelf(c, false)
	if err != nil {
		p.bad("couldn't look at the library just now: %v", err)
		back(w, r, "/votes")
		return nil
	}
	return sh
}

func (p *Panel) pickTitles(w http.ResponseWriter, r *http.Request) {
	sh := p.getShelf(w, r)
	if sh == nil {
		return
	}
	type tab struct {
		Key, Label string
		On         bool
	}
	by := r.FormValue("sort")
	tabs := []tab{{"size", "Biggest", false}, {"watched", "Longest unwatched", false}, {"name", "Name", false}}
	less := map[string]func(a, b Title) bool{
		"size": func(a, b Title) bool { return a.Size > b.Size },
		"watched": func(a, b Title) bool { // never watched counts from the day it was added
			return max(a.LastWatched(), a.Added) < max(b.LastWatched(), b.Added)
		},
		"name": func(a, b Title) bool { return strings.ToLower(a.Name) < strings.ToLower(b.Name) },
	}
	if less[by] == nil {
		by = "size"
	}
	for i := range tabs {
		tabs[i].On = tabs[i].Key == by
	}
	sort.SliceStable(sh.Titles, func(x, y int) bool { return less[by](sh.Titles[x], sh.Titles[y]) })
	p.show(w, "pick", "Start a vote", map[string]any{"Titles": sh.Titles, "Shelf": sh, "Sorts": tabs})
}

func (p *Panel) chosen(sh *Shelf, keys []string) (l []Title) {
	seen := map[string]bool{}
	for _, k := range keys {
		if t, ok := sh.find(k); ok && !seen[k] {
			seen[k] = true
			l = append(l, t)
		}
	}
	return
}

func (p *Panel) askWho(w http.ResponseWriter, r *http.Request) {
	sh := p.getShelf(w, r)
	if sh == nil {
		return
	}
	titles := p.chosen(sh, r.URL.Query()["t"])
	if len(titles) == 0 {
		p.bad("tick at least one title")
		back(w, r, "/votes/new")
		return
	}
	people, err := p.a.st.People(`WHERE hidden=0 ORDER BY name COLLATE NOCASE`)
	if err != nil {
		p.bad("%v", err)
	}
	type who struct {
		Person
		Key, Why, Targets string
		Can, On           bool
	}
	var suggested, others []who
	unreachable := false
	var example []asked // the message as the first person on the list gets it
	sample := ""
	for _, x := range people {
		var why []string
		var on []asked
		for _, t := range titles {
			if c := cares(t, x.ID); c != "" {
				on = append(on, asked{t.Name, c})
				if len(titles) > 1 {
					c = t.Name + ": " + c
				}
				why = append(why, c)
			}
		}
		can := canReach(x)
		if len(why) > 0 {
			unreachable = unreachable || !can
			if sample == "" && can && !x.IsAdmin {
				sample, example = x.Name, on
			}
		}
		for _, one := range perNumber(x) {
			h := who{one, askKey(one), strings.Join(why, " · "), targets(one), can, !x.IsAdmin}
			if !can {
				h.Targets = "no number or email"
			}
			if len(why) > 0 {
				suggested = append(suggested, h)
			} else if can {
				others = append(others, h)
			}
		}
	}
	if sample == "" {
		for _, t := range titles {
			example = append(example, asked{Name: t.Name})
		}
	}
	days := p.a.voteDays()
	p.show(w, "ask", "Who to ask", map[string]any{"Titles": titles, "Suggested": suggested, "Others": others, "Unreachable": unreachable, "Days": days,
		"TestOn": p.a.st.Bool("test_mode", true), "Sample": sample, "Preview": voteText(p.a.text, example, now()+int64(days)*86400, p.a.cfg.VoteURL+"/v/…")})
}

func (p *Panel) startVote(w http.ResponseWriter, r *http.Request) {
	sh := p.getShelf(w, r)
	if sh == nil {
		return
	}
	_ = r.ParseForm()
	titles := p.chosen(sh, r.PostForm["t"])
	again := "/votes/ask?" + url.Values{"t": r.PostForm["t"]}.Encode()
	days, err := strconv.Atoi(r.FormValue("days"))
	if err != nil || days < 1 || days > 30 {
		p.bad("give people between 1 and 30 days")
		back(w, r, again)
		return
	}
	all, err := p.a.st.People(`WHERE hidden=0 ORDER BY name COLLATE NOCASE`)
	if err != nil {
		p.bad("%v", err)
		back(w, r, again)
		return
	}
	var lines []Person
	for _, x := range all {
		lines = append(lines, perNumber(x)...)
	}
	keys := ticked(r)
	people, found := onlyTicked(lines, keys)
	if found < len(keys) { // or their silence would look like "it can go"
		p.bad("nothing was sent: a number you ticked was just removed or switched off. Look at the list again")
		back(w, r, again)
		return
	}
	if len(people) == 0 {
		p.bad("tick at least one number")
		back(w, r, again)
		return
	}
	v, err := p.a.startVote(r.Context(), titles, people, days)
	if err != nil {
		p.bad("%v", err)
		back(w, r, again)
		return
	}
	if p.a.st.Bool("test_mode", true) {
		p.say("test vote started. All the links went to you.")
	} else {
		p.say("the vote has started")
	}
	back(w, r, fmt.Sprint("/votes/", v))
}

func (p *Panel) getVote(w http.ResponseWriter, r *http.Request) (Vote, bool) {
	v, err := p.a.vote(r.Context(), id(r))
	if err != nil {
		p.bad("that vote doesn't exist")
		back(w, r, "/votes")
	}
	return v, err == nil
}

func (p *Panel) vote(w http.ResponseWriter, r *http.Request) {
	v, ok := p.getVote(w, r)
	if !ok {
		return
	}
	can := false
	for _, t := range v.Titles {
		can = can || (v.State == "closed" && t.Open())
	}
	p.show(w, "vote", "Vote", map[string]any{"Vote": v, "CanDelete": can, "CanAsk": p.a.running(v) == nil})
}

func (p *Panel) endVote(w http.ResponseWriter, r *http.Request) {
	if v, ok := p.getVote(w, r); ok {
		if err := p.a.closeVote(r.Context(), v, true); err != nil {
			p.bad("%v", err)
		} else {
			p.say("the vote is over")
		}
		back(w, r, fmt.Sprint("/votes/", v.ID))
	}
}

func (p *Panel) cancelVote(w http.ResponseWriter, r *http.Request) {
	if v, ok := p.getVote(w, r); ok {
		if err := p.a.cancelVote(r.Context(), v); err != nil {
			p.bad("%v", err)
		} else {
			p.say("the vote is cancelled")
		}
		back(w, r, fmt.Sprint("/votes/", v.ID))
	}
}

func (p *Panel) approveVote(w http.ResponseWriter, r *http.Request) {
	if v, ok := p.getVote(w, r); ok {
		if err := p.a.approve(r.Context(), v); err != nil {
			p.bad("%v", err)
		} else {
			p.say("the vote has started")
		}
		back(w, r, fmt.Sprint("/votes/", v.ID))
	}
}

func marked(l []string) (ids map[int64]bool, names map[string]bool) {
	ids, names = map[int64]bool{}, map[string]bool{}
	for _, s := range l {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			ids[n] = true
		}
		names[s] = true
	}
	return
}

func (p *Panel) previewDelete(w http.ResponseWriter, r *http.Request) {
	v, ok := p.getVote(w, r)
	if !ok {
		return
	}
	here := fmt.Sprint("/votes/", v.ID)
	ids, _ := marked(r.URL.Query()["t"])
	if len(ids) == 0 {
		p.bad("tick at least one title")
		back(w, r, here)
		return
	}
	_, extras := marked(r.URL.Query()["x"])
	copies, _ := marked(r.URL.Query()["c"])
	c, cancel := context.WithTimeout(r.Context(), 100*time.Second)
	defer cancel()
	plan, sh, err := p.a.votePlan(c, v, ids, copies, extras)
	if err != nil {
		p.bad("%v", err)
		back(w, r, here)
		return
	}
	var more []PlanTorrent // only these can be ticked: nothing else from the library is in them
	for _, t := range plan.Torrents {
		if len(t.Extra) > 0 && (t.Remove || strings.Contains(t.Why, "in your library")) {
			more = append(more, t)
		}
	}
	real := p.a.st.Bool("delete_real", false)
	p.show(w, "remove", "Delete", map[string]any{"Vote": v, "Plan": plan, "Shelf": sh, "Real": real && !v.Test, "CanReal": real && !v.Test && plan.Ready > 0, "Extras": more, "Copies": withCopies(plan)})
}

func withCopies(p Plan) (l []PlanTitle) {
	for _, t := range p.Titles {
		if t.Problem == "" && t.Stuck > 0 {
			l = append(l, t)
		}
	}
	return
}

func (p *Panel) delete(w http.ResponseWriter, r *http.Request) {
	v, ok := p.getVote(w, r)
	if !ok {
		return
	}
	defer back(w, r, fmt.Sprint("/votes/", v.ID))
	_ = r.ParseForm()
	if v.Test || !p.a.st.Bool("delete_real", false) {
		p.bad("this is a dry run, so nothing was deleted")
		return
	}
	if !p.a.deleting.TryLock() {
		p.bad("something is being deleted right now. Try again in a minute.")
		return
	}
	ids, _ := marked(r.PostForm["t"])
	_, extras := marked(r.PostForm["x"])
	copies, _ := marked(r.PostForm["c"])
	sum := r.PostForm.Get("sum")
	done := make(chan struct{})
	go func() { // carries on when the page is closed
		defer close(done)
		defer p.a.deleting.Unlock()
		c, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		defer cancel()
		p.carryOut(c, v, ids, copies, extras, sum)
	}()
	select {
	case <-done:
	case <-time.After(75 * time.Second):
		p.say("still deleting. Open this page again in a few minutes to see the result.")
	}
}

func (p *Panel) carryOut(ctx context.Context, v Vote, ids, copies map[int64]bool, extras map[string]bool, sum string) {
	plan, before, err := p.a.votePlan(ctx, v, ids, copies, extras) // looked up again: things may have changed since the page was shown
	if err != nil {
		p.bad("nothing was deleted: %v", err)
		return
	}
	if plan.Sum() != sum {
		p.bad("nothing was deleted, because something changed since you looked. Please look at it again.")
		return
	}
	gone, err := p.a.remove(ctx, plan)
	for _, t := range gone {
		_, _ = p.a.st.db.Exec(`UPDATE vote_titles SET deleted_at=? WHERE id=?`, now(), t.VoteTitle)
	}
	p.a.forgetShelf()
	if err != nil {
		log.Printf("deleting stopped: %v", err)
		p.bad("deleting stopped: %v. %s deleted before that.", err, plural(len(gone), "title"))
		return
	}
	if left := waitGone(gone, 25*time.Second); len(left) > 0 {
		p.bad("Radarr or Sonarr said yes, but %s still on the disk", plural(len(left), "file"))
		return
	}
	freed := ""
	if after, err := p.a.shelf(ctx, true); err == nil && after.Total > 0 && after.Free > before.Free {
		freed = fmt.Sprintf(" %s is free now, it was %s.", gb(after.Free), gb(before.Free))
	}
	p.say("deleted %s.%s", plural(len(gone), "title"), freed)
}

// ---- Setup ----

func (p *Panel) saveQBit(w http.ResponseWriter, r *http.Request) {
	defer back(w, r, "/setup#qbittorrent")
	st := p.a.st
	u, err := url.Parse(trimURL(r.FormValue("url")))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		p.bad("that address isn't valid. It looks like http://qbittorrent:8081")
		return
	}
	_ = st.Set("qbit_url", u.String())
	_ = st.Set("qbit_user", strings.TrimSpace(r.FormValue("user")))
	if v := r.FormValue("pass"); v != "" {
		_ = st.SetSecret("qbit_pass", v)
	}
	_ = st.SetBool("qbit_ok", false)
	c, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if _, err := p.a.qbit().Version(c); err != nil {
		p.bad("%v", err)
		return
	}
	_ = st.SetBool("qbit_ok", true)
	p.a.forgetShelf()
	p.say("qBittorrent works")
}

func (p *Panel) saveDeleting(w http.ResponseWriter, r *http.Request) {
	on := r.FormValue("on") == "1"
	_ = p.a.st.SetBool("delete_real", on)
	if on {
		p.say("real deleting is on. Nothing is deleted until you press Delete after a vote.")
	} else {
		p.say("back to dry run. Nothing can be deleted.")
	}
	back(w, r, "/setup#deleting")
}

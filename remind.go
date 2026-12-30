package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
)

// Only the admin sends these, by hand and number by number: a reminder to somebody who has a say in a
// running vote, answered or not, and the question itself to numbers that weren't asked at the start.

// line is one number (or email) a reminder can go to.
type line struct {
	Ballot
	Key, Target string
	to          Person // with only this number or email
	titles      []VoteTitle
	Done        bool   // everything is answered
	Said, Why   string // the answer so far, why nothing can be sent
	Last        int64  // the last reminder
}

// remindAbout are the titles without an answer, or all of them if everything is answered.
func (v Vote) remindAbout(b Ballot) (l []VoteTitle, done bool) {
	var answered []VoteTitle
	for _, t := range v.Titles {
		if _, said := b.Choices[t.ID]; said {
			answered = append(answered, t)
		} else if b.About[t.ID] {
			l = append(l, t)
		}
	}
	if len(l) == 0 {
		return answered, true
	}
	return l, false
}

func (b Ballot) says(titles []VoteTitle) string {
	var keep, goes []string
	for _, t := range titles {
		if k, said := b.Choices[t.ID]; said && k {
			keep = append(keep, t.Name)
		} else if said {
			goes = append(goes, t.Name)
		}
	}
	s := ""
	if len(keep) > 0 {
		s = "Keep: " + joinAnd(keep) + ". "
	}
	if len(goes) > 0 {
		s += "Can go: " + joinAnd(goes) + "."
	}
	return strings.TrimSpace(s)
}

// running says why nothing can be sent for this vote any more, or by mistake.
func (a *App) running(v Vote) error {
	switch {
	case v.Over():
		return errors.New("this vote isn't running")
	case v.Test || a.st.Bool("test_mode", true):
		return errors.New("that doesn't work for test votes or in test mode")
	}
	return nil
}

// lines lists every number that has a say in this vote. Somebody who only answered on the vote pages has one
// ballot for all their numbers, so each of those is a line with the same ballot.
func (a *App) lines(ctx context.Context, v Vote) (out []line, err error) {
	own := map[int64]bool{} // numbers with a ballot of their own
	for _, b := range v.Ballots {
		if b.Channel == "whatsapp" {
			n, err := a.numberOf(ctx, b)
			if err != nil {
				return nil, err
			}
			own[n] = true
		}
	}
	for _, b := range v.Ballots {
		if b.Channel == "none" { // never reached: that is for "Ask more people"
			continue
		}
		titles, done := v.remindAbout(b)
		if len(titles) == 0 {
			continue
		}
		p, err := a.st.Person(b.PersonID)
		if err != nil {
			continue // not in the list any more
		}
		var nums []Number
		x := line{Ballot: b, titles: titles, Done: done, Said: b.says(v.Titles)}
		if b.Status == "on its way" {
			x.Why = "a message is on its way"
		}
		switch b.Channel {
		case "whatsapp":
			number, err := a.numberOf(ctx, b)
			if err != nil {
				return nil, err
			}
			if i := slices.IndexFunc(p.Numbers, func(n Number) bool { return n.ID == number }); i >= 0 {
				nums = p.Numbers[i : i+1]
			} else {
				x.Why = "this number was removed"
			}
		case "page":
			nums = slices.DeleteFunc(p.ActiveNumbers(), func(n Number) bool { return own[n.ID] })
			if len(nums) == 0 && len(p.ActiveNumbers()) > 0 {
				continue
			}
		}
		add := func(x line, address string) error {
			x.Key = fmt.Sprintf("%d:%s", b.ID, x.Key)
			err := a.st.db.QueryRowContext(ctx, `SELECT COALESCE(max(created),0) FROM outbox WHERE kind='vote' AND item_ids=? AND address=? AND dedupe LIKE 'remind,%'`, ","+b.ref()+",", address).Scan(&x.Last)
			out = append(out, x)
			return err
		}
		for _, n := range nums {
			y := x
			y.to, y.Key, y.Target = p, fmt.Sprint(n.ID), "WhatsApp "+maskPhone(n.Phone)
			y.to.Numbers = []Number{n}
			if p.EmailMode == "always" { // it goes to this number, not to the email as well
				y.to.EmailMode = "backup"
			}
			if n.Label != "" {
				y.Target += " (" + n.Label + ")"
			}
			if len(y.to.ActiveNumbers()) == 0 {
				y.Why = "this number is switched off"
			}
			if err := add(y, n.Phone); err != nil {
				return nil, err
			}
		}
		if len(nums) == 0 {
			x.to, x.Key, x.Target = p, "0", "email"
			x.to.Numbers = nil
			if b.Channel == "whatsapp" {
				x.Target = "WhatsApp"
			} else if !canReach(x.to) {
				x.Target, x.Why = "", "no number or email"
			}
			if err := add(x, p.Email); err != nil {
				return nil, err
			}
		}
	}
	slices.SortStableFunc(out, func(x, y line) int { // who still has to answer comes first
		return map[bool]int{true: 1}[x.Done] - map[bool]int{true: 1}[y.Done]
	})
	return out, nil
}

// numberOf finds the number a ballot was sent to.
func (a *App) numberOf(ctx context.Context, b Ballot) (id int64, err error) {
	err = a.st.db.QueryRowContext(ctx, `SELECT COALESCE(number_id,0) FROM outbox WHERE kind='vote' AND channel='whatsapp' AND item_ids=? ORDER BY id LIMIT 1`, ","+b.ref()+",").Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}

// text is what a line gets. Who has answered everything hears what they said, because for them "no answer means
// it can go" isn't true.
func (a *App) remindText(v Vote, x line) (subject, body string) {
	link := a.cfg.VoteURL + "/v/" + x.Code
	if !x.Done {
		var l []asked
		for _, t := range x.titles {
			l = append(l, asked{t.Name, t.Cares[x.PersonID]})
		}
		body = voteText(a.text, l, v.Deadline, link)
		if strings.HasPrefix(body, "Do you ") {
			body = "do you " + strings.TrimPrefix(body, "Do you ")
		}
		return "Reminder: do you still want " + map[bool]string{true: "this", false: "these"}[len(l) == 1] + "?", "Reminder: " + body
	}
	said := map[bool]string{true: "you said Keep", false: "you said it can go"}
	subject = "You can still change your vote"
	if len(x.titles) == 1 {
		t := x.titles[0]
		return subject, fmt.Sprintf("Reminder: the vote about %s runs until %s, and %s.\nChanged your mind? Answer again:\n%s", t.Name, day(v.Deadline), said[x.Choices[t.ID]], link)
	}
	body = fmt.Sprintf("Reminder: the vote about these %d titles runs until %s.", len(x.titles), day(v.Deadline))
	for i, t := range x.titles {
		if i == maxListed {
			body += fmt.Sprintf("\n• and %d more", len(x.titles)-maxListed)
			break
		}
		body += "\n• " + t.Name + ": " + said[x.Choices[t.ID]]
	}
	return subject, body + "\nChanged your mind? Answer again:\n" + link
}

func (a *App) remind(ctx context.Context, v Vote, keys map[string]bool) (names []string, err error) {
	if err := a.running(v); err != nil {
		return nil, err
	}
	l, err := a.lines(ctx, v)
	if err != nil {
		return nil, err
	}
	l = slices.DeleteFunc(l, func(x line) bool { return !keys[x.Key] || x.Why != "" })
	if len(l) == 0 {
		return nil, errors.New("tick at least one number")
	}
	admin, _ := a.st.Admin()
	err = a.st.tx(ctx, func(tx *sql.Tx) error {
		if err := stillOpen(tx, v.ID); err != nil {
			return err
		}
		for _, x := range l {
			address := x.to.Email
			if len(x.to.Numbers) > 0 {
				address = x.to.Numbers[0].Phone
			}
			var just int // pressed twice
			if err := tx.QueryRow(`SELECT count(*) FROM outbox WHERE kind='vote' AND item_ids=? AND address=? AND created>?`, ","+x.ref()+",", address, now()-60).Scan(&just); err != nil {
				return err
			}
			if just > 0 {
				continue
			}
			if _, err := tx.Exec(`UPDATE ballots SET reminded_at=? WHERE id=?`, now(), x.ID); err != nil {
				return err
			}
			// The same kind as the first message, so what follows a vote message also follows this one: the poll, email as
			// the way out, and stopping when the vote ends.
			subject, body := a.remindText(v, x)
			if err := a.post(tx, admin, x.to, note{Kind: "vote", Subject: subject, Body: body, Dedupe: fmt.Sprintf("remind,%s,%d", x.ref(), now()), Ref: x.ref()}); err != nil {
				return err
			}
			names = append(names, x.to.Name+", "+x.Target)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, errors.New("they got a message less than a minute ago")
	}
	log.Printf("vote %d: %d reminder(s)", v.ID, len(names))
	a.nudge()
	return names, nil
}

func stillOpen(tx *sql.Tx, vote int64) error {
	var open bool
	if err := tx.QueryRow(`SELECT state='open' AND deadline>? FROM votes WHERE id=?`, now(), vote).Scan(&open); err != nil || !open {
		return errors.Join(err, errors.New("this vote isn't running"))
	}
	return nil
}

// askable are the numbers that can still be asked, each as a person with only that number: reachable, and without a
// say in this vote so far. Who answered on the vote pages, or by email, has a say with all their numbers.
func (a *App) askable(ctx context.Context, v Vote) (out []Person, err error) {
	all, err := a.st.People(`WHERE hidden=0 ORDER BY name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	has, asked := map[int64]bool{}, map[int64]bool{}
	for _, b := range v.Ballots {
		switch b.Channel {
		case "none":
		case "whatsapp":
			n, err := a.numberOf(ctx, b)
			if err != nil {
				return nil, err
			}
			asked[n] = true
			has[-b.PersonID] = true // no second say by email
		default:
			has[b.PersonID] = true
		}
	}
	for _, p := range all {
		if has[p.ID] || !canReach(p) {
			continue
		}
		for _, x := range perNumber(p) {
			if len(x.Numbers) == 0 && has[-p.ID] || len(x.Numbers) > 0 && asked[x.Numbers[0].ID] {
				continue
			}
			out = append(out, x)
		}
	}
	return out, nil
}

// perNumber gives one line for each number of a person that is switched on, or a single one if there is none.
func perNumber(p Person) (out []Person) {
	for _, n := range p.ActiveNumbers() {
		x := p
		x.Numbers = []Number{n}
		out = append(out, x)
	}
	if len(out) == 0 {
		p.Numbers = nil
		out = append(out, p)
	}
	return out
}

// onlyTicked puts the ticked lines back together: each person with only the numbers that were ticked.
func onlyTicked(lines []Person, keys map[string]bool) (out []Person, found int) {
	for _, p := range lines {
		if !keys[askKey(p)] {
			continue
		}
		found++
		if n := len(out) - 1; n >= 0 && out[n].ID == p.ID {
			out[n].Numbers = append(out[n].Numbers, p.Numbers...)
		} else {
			out = append(out, p)
		}
	}
	return out, found
}

// askKey names one number of one person in a form.
func askKey(p Person) string {
	if len(p.Numbers) == 0 {
		return fmt.Sprint(p.ID, ":0")
	}
	return fmt.Sprint(p.ID, ":", p.Numbers[0].ID)
}

// askMore puts a running vote to more people, in the same way as at the start.
func (a *App) askMore(ctx context.Context, v Vote, sh *Shelf, keys map[string]bool) (names []string, err error) {
	if err := a.running(v); err != nil {
		return nil, err
	}
	people, err := a.askable(ctx, v)
	if err != nil {
		return nil, err
	}
	people = slices.DeleteFunc(people, func(p Person) bool { return !keys[askKey(p)] })
	if len(people) == 0 {
		return nil, errors.New("tick at least one number")
	}
	err = a.st.tx(ctx, func(tx *sql.Tx) error {
		if err := stillOpen(tx, v.ID); err != nil {
			return err
		}
		var l []Person
		for _, p := range people {
			var have int // pressed twice, or they said Keep on the page a moment ago
			number := int64(-1)
			if len(p.Numbers) > 0 {
				number = p.Numbers[0].ID
			}
			if err := tx.QueryRow(`SELECT count(*) FROM ballots b WHERE vote_id=?1 AND person_id=?2 AND (channel IN ('page','email')
				OR (channel='whatsapp' AND (?3<0 OR EXISTS(SELECT 1 FROM outbox WHERE kind='vote' AND item_ids=',v'||b.id||',' AND number_id=?3))))`, v.ID, p.ID, number).Scan(&have); err != nil {
				return err
			}
			if have > 0 {
				continue
			}
			if _, err := tx.Exec(`DELETE FROM ballots WHERE vote_id=? AND person_id=? AND channel='none'`, v.ID, p.ID); err != nil { // couldn't be reached before
				return err
			}
			for _, t := range v.Titles {
				x, _ := sh.find(t.Key)
				if why := cares(x, p.ID); why != "" {
					t.Cares[p.ID] = why
					if _, err := tx.Exec(`INSERT OR REPLACE INTO vote_cares(title_id,person_id,why) VALUES(?,?,?)`, t.ID, p.ID, why); err != nil {
						return err
					}
				}
			}
			names = append(names, p.Name+", "+targets(p))
			l = append(l, p)
		}
		if len(l) == 0 {
			return errors.New("they were already asked")
		}
		return a.ask(tx, v.ID, v.Titles, v.Deadline, l, Person{})
	})
	if err != nil {
		return nil, err
	}
	log.Printf("vote %d: %d more people asked", v.ID, len(names))
	a.nudge()
	return names, nil
}

// ---- The panel ----

func (p *Panel) whoToRemind(w http.ResponseWriter, r *http.Request) {
	v, ok := p.getVote(w, r)
	if !ok {
		return
	}
	err := p.a.running(v)
	var l []line
	if err == nil {
		l, err = p.a.lines(r.Context(), v)
	}
	if err != nil {
		p.bad("%v", err)
		back(w, r, fmt.Sprint("/votes/", v.ID))
		return
	}
	type sample struct{ Name, Text string }
	var open, done []line
	var texts []sample
	for _, x := range l {
		list := &open
		if x.Done {
			list = &done
		}
		if len(*list) == 0 {
			_, s := p.a.remindText(v, x)
			texts = append(texts, sample{x.to.Name, strings.ReplaceAll(s, x.Code, "…")})
		}
		*list = append(*list, x)
	}
	p.show(w, "remind", "Send a reminder", map[string]any{"Vote": v, "Open": open, "Done": done, "Texts": texts, "Polls": p.a.st.Bool("vote_polls", false)})
}

func ticked(r *http.Request) map[string]bool {
	_ = r.ParseForm()
	keys := map[string]bool{}
	for _, s := range r.PostForm["n"] {
		keys[s] = true
	}
	return keys
}

func (p *Panel) remind(w http.ResponseWriter, r *http.Request) {
	v, ok := p.getVote(w, r)
	if !ok {
		return
	}
	here := fmt.Sprint("/votes/", v.ID)
	if names, err := p.a.remind(r.Context(), v, ticked(r)); err != nil {
		p.bad("%v", err)
		if p.a.running(v) == nil {
			here += "/remind"
		}
	} else {
		p.say("a reminder is on its way to %s", strings.Join(names, "; "))
	}
	back(w, r, here)
}

func (p *Panel) whoElse(w http.ResponseWriter, r *http.Request) {
	v, ok := p.getVote(w, r)
	if !ok {
		return
	}
	here := fmt.Sprint("/votes/", v.ID)
	if err := p.a.running(v); err != nil {
		p.bad("%v", err)
		back(w, r, here)
		return
	}
	sh := p.getShelf(w, r)
	if sh == nil {
		return
	}
	people, err := p.a.askable(r.Context(), v)
	if err != nil {
		p.bad("%v", err)
	}
	type who struct {
		Person
		Key, Why, Targets string
	}
	var known, others []who
	for _, x := range people {
		var why []string
		for _, t := range v.Titles {
			s, _ := sh.find(t.Key)
			if c := cares(s, x.ID); c != "" {
				if len(v.Titles) > 1 {
					c = t.Name + ": " + c
				}
				why = append(why, c)
			}
		}
		if h := (who{x, askKey(x), strings.Join(why, " · "), targets(x)}); h.Why != "" {
			known = append(known, h)
		} else {
			others = append(others, h)
		}
	}
	var all []asked
	for _, t := range v.Titles {
		all = append(all, asked{Name: t.Name})
	}
	p.show(w, "askmore", "Ask more people", map[string]any{"Vote": v, "People": append(known, others...), "Polls": p.a.st.Bool("vote_polls", false) && len(all) <= maxPollTitles,
		"Preview": voteText(p.a.text, all, v.Deadline, p.a.cfg.VoteURL+"/v/…")})
}

func (p *Panel) askMore(w http.ResponseWriter, r *http.Request) {
	v, ok := p.getVote(w, r)
	if !ok {
		return
	}
	sh := p.getShelf(w, r)
	if sh == nil {
		return
	}
	here := fmt.Sprint("/votes/", v.ID)
	if names, err := p.a.askMore(r.Context(), v, sh, ticked(r)); err != nil {
		p.bad("%v", err)
		here += "/ask"
	} else {
		p.say("the vote is on its way to %s", strings.Join(names, "; "))
	}
	back(w, r, here)
}

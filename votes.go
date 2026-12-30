package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Vote struct {
	ID, Created, Deadline, ClosedAt int64
	StartedBy                       int64  // a person, or 0 for the admin
	By                              string // their name
	State                           string // waiting, open, closed, cancelled
	Test                            bool
	Titles                          []VoteTitle
	Ballots                         []Ballot
}

type VoteTitle struct {
	ID                          int64
	Key, Kind, Name, JellyfinID string
	Size, LastWatched           int64
	Outcome, Why                string // keep, go, ask (the admin decides)
	KeptUntil, DeletedAt        int64
	Cares                       map[int64]string // person -> requested it, watched it
	Keep, Go, Silent            []string         // who said what
	unreached                   []string
}

// Ballot is one vote link: one per WhatsApp number, or one per person who only has email.
type Ballot struct {
	ID, PersonID, AnsweredAt int64
	Channel, Who, Code       string
	Choices                  map[int64]bool // title -> keep
	About                    map[int64]bool // the titles it asks about
	RemindedAt               int64
	Reached, Admin           bool
	Status                   string
}

// Asked counts the titles on this ballot: what it asks about, and what was answered besides that.
func (b Ballot) Asked() int {
	n := len(b.About)
	for t := range b.Choices {
		if !b.About[t] {
			n++
		}
	}
	return n
}

// about is what one person is asked: only the titles they requested or watched. The admin, and anybody who was
// ticked by hand without having requested or watched anything here, is asked about all of them.
func about(titles []VoteTitle, person int64, admin bool) map[int64]bool {
	all, own := map[int64]bool{}, map[int64]bool{}
	for _, t := range titles {
		all[t.ID] = true
		if t.Cares[person] != "" {
			own[t.ID] = true
		}
	}
	if admin || len(own) == 0 {
		return all
	}
	return own
}

// asked is one title in a message, with the reason why this person is asked about it.
type asked struct{ Name, Why string }

func (v Vote) Over() bool { return v.State != "open" || v.Deadline <= now() }
func (v Vote) Size() (n int64) {
	for _, t := range v.Titles {
		n += t.Size
	}
	return
}

const maxRunning = 10 // votes one person can have running on the vote pages

var enoughRunning = fmt.Sprintf("you already have %d running votes. You can start the next one when one of them is over", maxRunning)

func (a *App) number(key string, def, low, high int) int {
	n, err := strconv.Atoi(a.st.Get(key))
	if err != nil || n < low || n > high {
		return def
	}
	return n
}

func (a *App) voteDays() int    { return a.number("vote_days", 7, 1, 30) }
func (a *App) keepDays() int    { return a.number("keep_days", 60, 1, 730) }
func (a *App) voteRule() string { return a.st.Or("vote_rule", "one") }
func day(t int64) string        { return time.Unix(t, 0).Format("Monday 2 January") }
func (t VoteTitle) Open() bool  { return t.DeletedAt == 0 && (t.Outcome == "go" || t.Outcome == "ask") }
func (b Ballot) ref() string    { return fmt.Sprint("v", b.ID) }
func gb(n int64) string {
	switch {
	case n >= 100e9:
		return fmt.Sprintf("%.0f GB", float64(n)/1e9)
	case n >= 1e9:
		return fmt.Sprintf("%.1f GB", float64(n)/1e9)
	case n > 0:
		return fmt.Sprintf("%d MB", max(1, n/1e6))
	}
	return "0 GB"
}

const maxListed = 10 // titles named one by one in a message

func voteText(texts func(string) string, l []asked, deadline int64, link string) string {
	var names []string
	why, list := "", ""
	for i, x := range l {
		names = append(names, x.Name)
		if i < maxListed {
			list += "\n• " + x.Name
			if x.Why != "" {
				list += ": you " + x.Why
			}
		}
		if x.Why != "" {
			why = "You " + x.Why + "."
		}
	}
	if len(l) > maxListed {
		list += fmt.Sprintf("\n• and %d more", len(l)-maxListed)
	}
	text, what, it := texts("text_vote"), joinAnd(names), "it"
	if len(l) > 1 {
		it = "they"
		switch {
		case strings.Contains(text, "{why}") && (why != "" || len(l) > 3):
			what, why = fmt.Sprintf("these %d titles", len(l)), list
		case len(l) > 3:
			what = fmt.Sprintf("these %d titles", len(l))
		}
	}
	return strings.ReplaceAll(fill(text, map[string]string{"what": what, "why": why, "it": it, "date": day(deadline), "link": link}), " \n", "\n")
}

// launch is a vote that is about to start.
type launch struct {
	Titles []Title
	People []Person
	Days   int
	By     Person // who started it on the public pages. Empty: the admin, in the panel
	Wait   bool   // nothing goes out before the admin says so
}

// startVote saves a vote and queues one message per number, each with its own private link.
func (a *App) startVote(ctx context.Context, titles []Title, people []Person, days int) (int64, error) {
	return a.launch(ctx, launch{Titles: titles, People: people, Days: days})
}

func (a *App) launch(ctx context.Context, l launch) (int64, error) {
	if len(l.Titles) == 0 || len(l.Titles) > 40 {
		return 0, errors.New("pick between 1 and 40 titles")
	}
	size := int64(0)
	names := make([]string, 0, len(l.Titles))
	for _, t := range l.Titles {
		if t.InVote > 0 {
			return 0, fmt.Errorf("%s is already in a running vote", t.Name)
		}
		if t.KeptUntil > now() {
			return 0, fmt.Errorf("%s is kept until %s", t.Name, day(t.KeptUntil))
		}
		names = append(names, t.Name)
		size += t.Size
	}
	// A vote from the vote pages may have nobody to ask: everybody sees it there and can say Keep.
	if l.By.ID == 0 && !slices.ContainsFunc(l.People, canReach) {
		return 0, errors.New("none of these people can be reached. Add a number or an email first")
	}
	admin, _ := a.st.Admin()
	at := now()
	deadline := at + int64(l.Days)*86400
	state := "open"
	if l.Wait {
		state = "waiting"
	}
	var vote int64
	err := a.st.tx(ctx, func(tx *sql.Tx) error {
		if l.By.ID > 0 { // looked at again in here, so pressing twice can't get past the limit
			var running int
			if err := tx.QueryRow(`SELECT count(*) FROM votes WHERE started_by=? AND state IN ('open','waiting')`, l.By.ID).Scan(&running); err != nil {
				return err
			}
			if running >= maxRunning {
				return errors.New(enoughRunning)
			}
		}
		r, err := tx.Exec(`INSERT INTO votes(created,deadline,state,test,started_by) VALUES(?,?,?,?,?)`, at, deadline, state, a.st.Bool("test_mode", true), l.By.ID)
		if err != nil {
			return err
		}
		if vote, err = r.LastInsertId(); err != nil {
			return err
		}
		var titles []VoteTitle
		for _, t := range l.Titles {
			var busy int
			if err := tx.QueryRow(`SELECT count(*) FROM vote_titles t JOIN votes v ON v.id=t.vote_id WHERE t.key=? AND v.state IN ('open','waiting')`, t.Key).Scan(&busy); err != nil {
				return err
			}
			if busy > 0 {
				return fmt.Errorf("%s is already in a running vote", t.Name)
			}
			r, err := tx.Exec(`INSERT INTO vote_titles(vote_id,key,kind,name,size,jellyfin_id,last_watched) VALUES(?,?,?,?,?,?,?)`, vote, t.Key, t.Kind, t.Name, t.Size, t.JellyfinID, t.LastWatched())
			if err != nil {
				return err
			}
			tid, err := r.LastInsertId()
			if err != nil {
				return err
			}
			x := VoteTitle{ID: tid, Name: t.Name, Size: t.Size, Cares: map[int64]string{}}
			for _, p := range l.People {
				if why := cares(t, p.ID); why != "" {
					x.Cares[p.ID] = why
					if _, err := tx.Exec(`INSERT INTO vote_cares(title_id,person_id,why) VALUES(?,?,?)`, tid, p.ID, why); err != nil {
						return err
					}
				}
			}
			titles = append(titles, x)
		}
		if l.Wait {
			return a.post(tx, admin, admin, note{Kind: "vote wait", Subject: l.By.Name + " wants to start a delete vote", Dedupe: fmt.Sprint("wait,", vote), Ref: fmt.Sprint("w", vote),
				Body: fmt.Sprintf("%s wants to start a delete vote: %s (%s).\nLet it go out or cancel it: %s/votes/%d", l.By.Name, joinAnd(names), gb(size), a.cfg.PanelURL, vote)})
		}
		return a.ask(tx, vote, titles, deadline, l.People, l.By)
	})
	if err == nil {
		log.Printf("vote %d started: %d title(s), %d people, %s", vote, len(l.Titles), len(l.People), state)
		a.nudge()
	}
	return vote, err
}

// ask makes the ballots of a vote and queues the messages. Everybody only hears about the titles that concern them.
func (a *App) ask(tx *sql.Tx, vote int64, titles []VoteTitle, deadline int64, people []Person, by Person) error {
	admin, _ := a.st.Admin()
	var names []string
	for _, t := range titles {
		names = append(names, t.Name)
	}
	others := 0
	for _, p := range people {
		if p.ID != by.ID && !p.IsAdmin {
			others++
		}
	}
	ballot := func(p Person, channel, who string) error {
		b := Ballot{Code: randomCode(16)}
		r, err := tx.Exec(`INSERT INTO ballots(vote_id,person_id,channel,who,code) VALUES(?,?,?,?,?)`, vote, p.ID, channel, who, b.Code)
		if err != nil || channel == "none" {
			return err
		}
		if b.ID, err = r.LastInsertId(); err != nil {
			return err
		}
		link := a.cfg.VoteURL + "/v/" + b.Code
		on := about(titles, p.ID, p.IsAdmin)
		var l []asked
		for _, t := range titles {
			if on[t.ID] {
				l = append(l, asked{t.Name, t.Cares[p.ID]})
			}
		}
		n := note{Kind: "vote", Subject: "Do you still want " + map[bool]string{true: "this", false: "these"}[len(l) == 1] + "?",
			Body: voteText(a.text, l, deadline, link), Dedupe: "vote," + b.ref(), Ref: b.ref()}
		if by.ID > 0 && by.ID != p.ID && p.IsAdmin { // the admin also hears who started it
			also := "Nobody else was asked."
			if others == 1 {
				also = "1 other person was asked."
			} else if others > 1 {
				also = fmt.Sprint(others, " others were asked.")
			}
			n.Subject = by.Name + " started a delete vote"
			n.Body = fmt.Sprintf("%s started a delete vote: %s (%s), until %s. %s\nYour answer: %s\nSee or cancel it: %s/votes/%d", by.Name, joinAnd(names), gb(Vote{Titles: titles}.Size()), day(deadline), also, link, a.cfg.PanelURL, vote)
		}
		return a.post(tx, admin, p, n)
	}
	if by.ID > 0 { // starting it is the starter's own "can go"
		if err := a.onPage(tx, vote, by); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO choices(ballot_id,title_id,keep,at) SELECT b.id,t.id,0,? FROM ballots b JOIN vote_titles t ON t.vote_id=b.vote_id WHERE b.vote_id=? AND b.person_id=?`, now(), vote, by.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE ballots SET answered_at=? WHERE vote_id=? AND person_id=?`, now(), vote, by.ID); err != nil {
			return err
		}
	}
	for _, p := range people {
		nums := p.ActiveNumbers()
		var has int // also the ones that aren't asked, so that the vote says which number it was
		if err := tx.QueryRow(`SELECT count(*) FROM numbers WHERE person_id=? AND active=1 AND on_whatsapp<>0`, p.ID).Scan(&has); err != nil {
			return err
		}
		if p.ID == by.ID && len(nums) < 2 { // with several numbers, somebody else may be sharing the account
			continue
		}
		for _, n := range nums {
			one, who := p, p.Name
			one.Numbers = []Number{n}
			if one.EmailMode == "always" {
				one.EmailMode = "backup" // the link is this number's vote, so it goes to one place only
			}
			if n.Label != "" {
				who += " (" + n.Label + ")"
			} else if has > 1 {
				who += " (" + maskPhone(n.Phone) + ")"
			}
			if err := ballot(one, "whatsapp", who); err != nil {
				return err
			}
		}
		if len(nums) == 0 {
			channel := "email"
			if !canReach(p) {
				channel = "none"
			}
			if err := ballot(p, channel, p.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

// onPage makes a ballot for somebody who answers on the vote pages without having been sent a link.
func (a *App) onPage(tx *sql.Tx, vote int64, p Person) error {
	_, err := tx.Exec(`INSERT INTO ballots(vote_id,person_id,channel,who,code) VALUES(?,?,'page',?,?)`, vote, p.ID, p.Name, randomCode(16))
	return err
}

// approve lets a vote go out that was waiting for the admin.
func (a *App) approve(ctx context.Context, v Vote) error {
	by, err := a.st.Person(v.StartedBy)
	if err != nil {
		return errors.New("the person who started it isn't in the list any more. Cancel it instead")
	}
	people, err := a.st.People(`WHERE hidden=0 AND (is_admin=1 OR id IN (SELECT c.person_id FROM vote_cares c JOIN vote_titles t ON t.id=c.title_id WHERE t.vote_id=?)) ORDER BY id`, v.ID)
	if err != nil {
		return err
	}
	deadline := now() + v.Deadline - v.Created
	err = a.st.tx(ctx, func(tx *sql.Tx) error {
		r, err := tx.Exec(`UPDATE votes SET state='open',created=?,deadline=? WHERE id=? AND state='waiting'`, now(), deadline, v.ID)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return errors.New("that vote isn't waiting any more")
		}
		return a.ask(tx, v.ID, v.Titles, deadline, people, by)
	})
	if err == nil {
		log.Printf("vote %d was let out", v.ID)
		a.nudge()
	}
	return err
}

func canReach(p Person) bool {
	return len(p.ActiveNumbers()) > 0 || (p.Email != "" && p.EmailMode != "off")
}

func cares(t Title, person int64) string {
	var why []string
	own := func(s Seen) bool { return s.Person == person }
	if slices.ContainsFunc(t.Requested, own) {
		why = append(why, "requested it")
	}
	if i := slices.IndexFunc(t.Watched, own); i >= 0 { // a date, because people may read this days later
		why = append(why, "watched it on "+time.Unix(t.Watched[i].At, 0).Format("2 Jan 2006"))
	}
	return joinAnd(why)
}

func (a *App) votes(ctx context.Context, where string, args ...any) ([]Vote, error) {
	rows, err := a.st.db.QueryContext(ctx, `SELECT id,created,deadline,closed_at,state,test,started_by,coalesce((SELECT name FROM people WHERE people.id=started_by),'') FROM votes `+where, args...)
	if err != nil {
		return nil, err
	}
	var out []Vote
	for rows.Next() {
		var v Vote
		if err := rows.Scan(&v.ID, &v.Created, &v.Deadline, &v.ClosedAt, &v.State, &v.Test, &v.StartedBy, &v.By); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if err := a.fillVote(ctx, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (a *App) vote(ctx context.Context, id int64) (Vote, error) {
	l, err := a.votes(ctx, `WHERE id=?`, id)
	if err == nil && len(l) == 0 {
		err = sql.ErrNoRows
	}
	if err != nil {
		return Vote{}, err
	}
	return l[0], nil
}

func (a *App) each(ctx context.Context, q string, id int64, row func(*sql.Rows) error) error {
	rows, err := a.st.db.QueryContext(ctx, q, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := row(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (a *App) fillVote(ctx context.Context, v *Vote) error {
	at, bat := map[int64]int{}, map[int64]int{}
	if err := a.each(ctx, `SELECT id,key,kind,name,size,jellyfin_id,last_watched,outcome,why,kept_until,deleted_at FROM vote_titles WHERE vote_id=? ORDER BY id`, v.ID, func(r *sql.Rows) error {
		t := VoteTitle{Cares: map[int64]string{}}
		err := r.Scan(&t.ID, &t.Key, &t.Kind, &t.Name, &t.Size, &t.JellyfinID, &t.LastWatched, &t.Outcome, &t.Why, &t.KeptUntil, &t.DeletedAt)
		at[t.ID] = len(v.Titles)
		v.Titles = append(v.Titles, t)
		return err
	}); err != nil {
		return err
	}
	if err := a.each(ctx, `SELECT c.title_id,c.person_id,c.why FROM vote_cares c JOIN vote_titles t ON t.id=c.title_id WHERE t.vote_id=?`, v.ID, func(r *sql.Rows) error {
		var t, p int64
		var why string
		err := r.Scan(&t, &p, &why)
		v.Titles[at[t]].Cares[p] = why
		return err
	}); err != nil {
		return err
	}
	if err := a.each(ctx, `SELECT id,person_id,channel,who,code,answered_at,coalesce((SELECT is_admin FROM people WHERE people.id=person_id),0),reminded_at FROM ballots WHERE vote_id=? ORDER BY id`, v.ID, func(r *sql.Rows) error {
		b := Ballot{Choices: map[int64]bool{}}
		err := r.Scan(&b.ID, &b.PersonID, &b.Channel, &b.Who, &b.Code, &b.AnsweredAt, &b.Admin, &b.RemindedAt)
		if b.Channel != "page" || b.PersonID == v.StartedBy { // not somebody who said Keep without being asked
			b.About = about(v.Titles, b.PersonID, b.Admin || b.PersonID == v.StartedBy && b.Channel == "page")
		}
		bat[b.ID] = len(v.Ballots)
		v.Ballots = append(v.Ballots, b)
		return err
	}); err != nil {
		return err
	}
	if err := a.each(ctx, `SELECT c.ballot_id,c.title_id,c.keep FROM choices c JOIN ballots b ON b.id=c.ballot_id WHERE b.vote_id=?`, v.ID, func(r *sql.Rows) error {
		var b, t int64
		var keep bool
		err := r.Scan(&b, &t, &keep)
		v.Ballots[bat[b]].Choices[t] = keep
		return err
	}); err != nil {
		return err
	}
	for i := range v.Ballots {
		b := &v.Ballots[i]
		b.Status = "can't be reached"
		if err := a.each(ctx, `SELECT channel,status FROM outbox WHERE kind='vote' AND item_ids=','||'v'||?||',' ORDER BY id`, b.ID, func(r *sql.Rows) error {
			var c, s string
			err := r.Scan(&c, &s)
			switch {
			case b.Reached:
			case c == "whatsapp" && s == "delivered":
				b.Reached, b.Status = true, "got it"
			case c == "email" && s == "sent":
				b.Reached, b.Status = true, "emailed"
			case s == "sent":
				b.Status = "sent, not delivered yet"
			case s == "queued" || s == "sending":
				b.Status = "on its way"
			default:
				b.Status = s
			}
			return err
		}); err != nil {
			return err
		}
		if b.AnsweredAt > 0 {
			b.Reached, b.Status = true, "answered"
			if b.Channel == "page" {
				b.Status = "answered on the vote page"
			}
		}
		for n := range v.Titles {
			t := &v.Titles[n]
			keep, said := b.Choices[t.ID]
			switch {
			case said && keep:
				t.Keep = append(t.Keep, b.Who)
			case said:
				t.Go = append(t.Go, b.Who)
			case t.Cares[b.PersonID] != "" && !b.Reached:
				t.unreached = append(t.unreached, b.Who)
			case t.Cares[b.PersonID] != "":
				t.Silent = append(t.Silent, b.Who)
			}
		}
	}
	return nil
}

// decide turns the answers into a result. Silence only counts from people who got the message in time.
func decide(rule string, t VoteTitle, early bool) (outcome, why string) {
	want := func() string {
		if len(t.Keep) == 1 {
			return t.Keep[0] + " wants to keep it"
		}
		return joinAnd(t.Keep) + " want to keep it"
	}
	switch {
	case len(t.Keep) > 0 && (rule != "majority" || len(t.Keep) >= len(t.Go)):
		return "keep", want()
	case len(t.unreached) > 0:
		return "ask", joinAnd(t.unreached) + " couldn't be reached"
	case early && len(t.Silent) > 0:
		return "ask", "you ended the vote before " + joinAnd(t.Silent) + " answered"
	case len(t.Keep) > 0:
		return "go", want() + ", but more people said it can go"
	case len(t.Go) == 0:
		return "go", "nobody objected"
	case len(t.Go) == 1:
		return "go", t.Go[0] + " said it can go"
	}
	return "go", joinAnd(t.Go) + " said it can go"
}

func (a *App) closeVote(ctx context.Context, v Vote, early bool) error {
	count, size := map[string]int{}, int64(0)
	at := now()
	err := a.st.tx(ctx, func(tx *sql.Tx) error {
		r, err := tx.Exec(`UPDATE votes SET state='closed',closed_at=? WHERE id=? AND state='open'`, at, v.ID)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return errors.New("the vote is already over")
		}
		for _, t := range v.Titles {
			outcome, why := decide(a.voteRule(), t, early)
			count[outcome]++
			kept := int64(0)
			if outcome == "keep" {
				kept = at + int64(a.keepDays())*86400
			}
			if outcome == "go" {
				size += t.Size
			}
			if _, err := tx.Exec(`UPDATE vote_titles SET outcome=?,why=?,kept_until=? WHERE id=?`, outcome, why, kept, t.ID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`UPDATE outbox SET status='cancelled',error='The vote is over' WHERE kind IN ('vote','poll') AND status IN ('queued','held','unsure')
			AND item_ids IN (SELECT ',v'||id||',' FROM ballots WHERE vote_id=?)`, v.ID); err != nil {
			return err
		}
		admin, ok := a.st.Admin()
		if early || !ok {
			return nil // the admin pressed the button
		}
		var parts []string
		if n := count["go"]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d can go (%s)", n, gb(size)))
		}
		if n := count["keep"]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d to keep", n))
		}
		if n := count["ask"]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d for you to decide", n))
		}
		return a.post(tx, admin, admin, note{Kind: "vote result", Subject: "The delete vote is over", Dedupe: fmt.Sprint("result,", v.ID), Ref: fmt.Sprint("r", v.ID),
			Body: "The delete vote is over: " + strings.Join(parts, ", ") + ".\nNothing is deleted until you do it: " + fmt.Sprint(a.cfg.PanelURL, "/votes/", v.ID)})
	})
	if err == nil {
		log.Printf("vote %d is over: %v", v.ID, count)
		a.nudge()
	}
	return err
}

// closeDue ends the votes whose time is up.
func (a *App) closeDue(ctx context.Context) error {
	l, err := a.votes(ctx, `WHERE state='open' AND deadline<=?`, now())
	if err != nil {
		return err
	}
	for _, v := range l {
		if err := a.closeVote(ctx, v, false); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) cancelVote(ctx context.Context, v Vote) error {
	return a.st.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE votes SET state='cancelled',closed_at=? WHERE id=? AND state IN ('open','waiting')`, now(), v.ID); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE outbox SET status='cancelled',error='The vote was cancelled' WHERE kind IN ('vote','poll') AND status IN ('queued','held','unsure')
			AND item_ids IN (SELECT ',v'||id||',' FROM ballots WHERE vote_id=?)`, v.ID)
		return err
	})
}

// choose records one answer. A later answer from the same link replaces the earlier one.
func (a *App) choose(ctx context.Context, code string, title int64, keep bool) error {
	return a.st.tx(ctx, func(tx *sql.Tx) error {
		var ballot int64
		if err := tx.QueryRow(`SELECT b.id FROM ballots b JOIN votes v ON v.id=b.vote_id JOIN vote_titles t ON t.vote_id=v.id
			WHERE b.code=? AND t.id=? AND v.state='open' AND v.deadline>?`, code, title, now()).Scan(&ballot); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO choices(ballot_id,title_id,keep,at) VALUES(?,?,?,?) ON CONFLICT(ballot_id,title_id) DO UPDATE SET keep=excluded.keep,at=excluded.at`, ballot, title, keep, now()); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE ballots SET answered_at=? WHERE id=?`, now(), ballot)
		return err
	})
}

// chooseHere records an answer given on the vote pages. It counts for all of that person's numbers. Somebody
// who wasn't asked can only say Keep, or take that back.
func (a *App) chooseHere(ctx context.Context, p Person, title int64, choice string) error {
	if choice != "keep" && choice != "go" && choice != "none" {
		return errors.New("that isn't an answer")
	}
	return a.st.tx(ctx, func(tx *sql.Tx) error {
		var vote, by int64
		if err := tx.QueryRow(`SELECT v.id,v.started_by FROM vote_titles t JOIN votes v ON v.id=t.vote_id WHERE t.id=? AND v.state='open' AND v.test=0 AND v.deadline>?`, title, now()).Scan(&vote, &by); err != nil {
			return err
		}
		var asked, have int
		if err := tx.QueryRow(`SELECT count(CASE WHEN channel<>'page' THEN 1 END),count(*) FROM ballots WHERE vote_id=? AND person_id=?`, vote, p.ID).Scan(&asked, &have); err != nil {
			return err
		}
		if asked > 0 && !p.IsAdmin { // asked about this title, or only about others in the same vote?
			if err := tx.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM vote_cares c JOIN vote_titles t ON t.id=c.title_id WHERE t.vote_id=?1 AND c.person_id=?2)
				OR EXISTS(SELECT 1 FROM vote_cares WHERE title_id=?3 AND person_id=?2)`, vote, p.ID, title).Scan(&asked); err != nil {
				return err
			}
		}
		invited := asked > 0 || by == p.ID
		if (invited && choice == "none") || (!invited && choice == "go") {
			return errors.New("only people who were asked can say that")
		}
		const mine = `(SELECT id FROM ballots WHERE vote_id=? AND person_id=?)`
		if choice == "none" {
			if _, err := tx.Exec(`DELETE FROM choices WHERE title_id=? AND ballot_id IN `+mine, title, vote, p.ID); err != nil {
				return err
			}
			_, err := tx.Exec(`DELETE FROM ballots WHERE vote_id=? AND person_id=? AND channel='page' AND id NOT IN (SELECT ballot_id FROM choices)`, vote, p.ID)
			if err == nil { // nothing left: the question they were sent is open again
				_, err = tx.Exec(`UPDATE ballots SET answered_at=0 WHERE vote_id=? AND person_id=? AND id NOT IN (SELECT ballot_id FROM choices)`, vote, p.ID)
			}
			return err
		}
		if have == 0 {
			if err := a.onPage(tx, vote, p); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`INSERT INTO choices(ballot_id,title_id,keep,at) SELECT id,?,?,? FROM ballots WHERE vote_id=? AND person_id=? ON CONFLICT(ballot_id,title_id) DO UPDATE SET keep=excluded.keep,at=excluded.at`,
			title, choice == "keep", now(), vote, p.ID); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE ballots SET answered_at=? WHERE vote_id=? AND person_id=?`, now(), vote, p.ID)
		return err
	})
}

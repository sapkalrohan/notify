package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"strings"
	"time"
)

const (
	waPatience    = 30 * time.Minute // after this a WhatsApp message goes by email instead
	emailPatience = 24 * time.Hour
)

// Sender is all the rest of the app knows about a way to reach people. Adding another way means adding
// one of these.
type Sender interface {
	Ready() bool
	Send(ctx context.Context, address, subject, body, id string) error
}

// permanent marks an error that trying again won't fix.
type permanent struct{ error }

type message struct {
	ID, PersonID, NumberID, QueuedAt int64
	Channel, Address, Kind           string
	Subject, Body, WaID, ItemIDs     string
	Attempts                         int
	Test                             bool
}

type note struct {
	Kind, Subject, Body string
	Items               []Item
	Held                bool
	Dedupe              string
	Ref                 string // what the message belongs to, if not to requests
}

func idList(items []Item) string {
	s := ","
	for _, i := range items {
		s += fmt.Sprint(i.ID, ",")
	}
	return s
}

func targets(p Person) string {
	var t []string
	for _, n := range p.ActiveNumbers() {
		s := "WhatsApp " + maskPhone(n.Phone)
		if n.Label != "" {
			s += " (" + n.Label + ")"
		}
		t = append(t, s)
	}
	if p.Email != "" && (p.EmailMode == "always" || (len(t) == 0 && p.EmailMode != "off")) {
		t = append(t, "email")
	}
	if len(t) == 0 {
		return "nobody yet: no number or email"
	}
	return strings.Join(t, ", ")
}

// post puts one note in the outbox for one person, on every number that is switched on. In test mode it
// goes to the admin instead, marked with who would have got it.
func (a *App) post(tx *sql.Tx, admin Person, to Person, n note) error {
	test := a.st.Bool("test_mode", true)
	intended := to.Name
	if test {
		n.Body = "[Test. Would go to " + to.Name + ": " + targets(to) + "]\n" + n.Body
		to = admin
	}
	status, at := "queued", now()
	ref := idList(n.Items)
	if n.Ref != "" {
		ref = "," + n.Ref + ","
	}
	if n.Held {
		status = "held"
	}
	add := func(channel, address string, number any, st, problem string) error {
		var key any
		if n.Dedupe != "" {
			key = fmt.Sprintf("%s|%s|%s|%s", n.Dedupe, intended, channel, address)
		}
		_, err := tx.Exec(`INSERT OR IGNORE INTO outbox(created,queued_at,person_id,number_id,channel,address,intended,kind,subject,body,status,error,item_ids,test,dedupe)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, at, at, to.ID, number, channel, address, intended, n.Kind, n.Subject, n.Body, st, problem, ref, test, key)
		return err
	}
	nums := to.ActiveNumbers()
	for _, x := range nums {
		if err := add("whatsapp", x.Phone, x.ID, status, ""); err != nil {
			return err
		}
	}
	if to.Email != "" && (to.EmailMode == "always" || (len(nums) == 0 && to.EmailMode != "off")) {
		return add("email", to.Email, nil, status, "")
	}
	if len(nums) == 0 {
		return add("none", "", nil, "failed", "No number or email to send to")
	}
	return nil
}

// sayHello queues the hello note for one number only. In test mode it goes to the admin, like everything.
func (a *App) sayHello(ctx context.Context, n Number) (Person, error) {
	to, err := a.st.Person(n.PersonID)
	if err != nil {
		return to, err
	}
	to.Numbers, to.EmailMode = []Number{n}, "off"
	if len(to.ActiveNumbers()) == 0 {
		return to, fmt.Errorf("%s is switched off or not on WhatsApp", n.Pretty())
	}
	admin, _ := a.st.Admin()
	// The minute in the key makes a double click count once.
	hello := note{Kind: "hello", Subject: "Hello", Body: a.text("text_hello"), Dedupe: fmt.Sprintf("hello,%d,%d", n.ID, now()/60)}
	err = a.st.tx(ctx, func(tx *sql.Tx) error { return a.post(tx, admin, to, hello) })
	a.nudge()
	return to, err
}

// recipients are the person who requested it, everyone the admin added, and for a show also everyone who
// ever requested another season of it, unless the admin removed them.
func (a *App) recipients(it Item) ([]Person, error) {
	l, err := a.st.People(`WHERE seerr_id=?1 OR id IN (SELECT person_id FROM also_tell WHERE kind=?2 AND tmdb=?3)
		OR (?2='season' AND hidden=0 AND id NOT IN (SELECT person_id FROM dont_tell WHERE kind=?2 AND tmdb=?3)
			AND seerr_id IN (SELECT seerr_user FROM items WHERE kind='season' AND tmdb=?3 AND state NOT IN ('declined','gone')))
		ORDER BY seerr_id IS NOT ?1, id`, it.SeerrUser, it.Kind, it.TMDB)
	if err == nil && len(l) == 0 {
		err = errors.New("the person who requested this isn't in the list of people")
	}
	return l, err
}

// tell adds a person to a title or takes them off it. Whoever requested it always gets it.
func (a *App) tell(it Item, person int64, on bool) error {
	add, del := "also_tell", "dont_tell"
	if !on {
		add, del = del, add
	}
	return a.st.tx(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM `+del+` WHERE kind=? AND tmdb=? AND person_id=?`, it.Kind, it.TMDB, person); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT OR IGNORE INTO `+add+`(kind,tmdb,person_id) VALUES(?,?,?)`, it.Kind, it.TMDB, person)
		return err
	})
}

// news is what one person gets to hear about.
type news struct {
	to         Person
	done, open []Item
}

// addOnce keeps one entry per season when several people requested the same one, the person's own first.
func addOnce(l []Item, it Item, p Person) []Item {
	for n, x := range l {
		if x.Kind == it.Kind && x.TMDB == it.TMDB && x.Season == it.Season {
			if p.SeerrID.Valid && it.SeerrUser == p.SeerrID.Int64 {
				l[n] = it
			}
			return l
		}
	}
	return append(l, it)
}

// announce writes the messages and marks the items as announced in one step, so a crash in between can
// neither lose nor repeat one.
func (a *App) announce(done, open []Item) error {
	if len(done) == 0 {
		return nil
	}
	admin, _ := a.st.Admin()
	var all []*news
	byID := map[int64]*news{}
	requests, shows := map[string]bool{}, map[int64]bool{}
	for _, it := range done {
		requests[fmt.Sprintf("%d/%s/%d", it.SeerrUser, it.Kind, it.TMDB)] = true
		shows[it.TMDB] = shows[it.TMDB] || it.Kind == "season"
		to, err := a.recipients(it)
		if err != nil {
			log.Printf("nobody to tell about request %d: %v", it.RequestID, err)
		}
		for _, p := range to {
			if byID[p.ID] == nil {
				byID[p.ID] = &news{to: p}
				all = append(all, byID[p.ID])
			}
			byID[p.ID].done = addOnce(byID[p.ID].done, it, p)
		}
	}
	for _, it := range open { // only for "season 5 is still coming"
		if it.Kind != "season" || !shows[it.TMDB] {
			continue
		}
		to, _ := a.recipients(it)
		for _, p := range to {
			if n := byID[p.ID]; n != nil {
				n.open = addOnce(n.open, it, p)
			}
		}
	}
	held := len(requests) > holdAbove
	type letter struct {
		to   Person
		note note
	}
	var letters []letter
	for _, n := range all {
		for _, g := range group(n.done, n.open) {
			link, err := a.st.Link(a.cfg.PublicURL, g.Items[0].JellyfinID, showName(g.Items[0]))
			if err != nil {
				return err
			}
			subject, body := announceText(a.text, g, link)
			letters = append(letters, letter{n.to, note{Kind: "ready", Subject: subject, Body: body, Items: g.Items, Held: held, Dedupe: "ready" + idList(g.Items)}})
		}
	}
	err := a.st.tx(context.Background(), func(tx *sql.Tx) error {
		for _, l := range letters {
			if err := a.post(tx, admin, l.to, l.note); err != nil {
				return err
			}
		}
		for _, i := range done {
			if _, err := tx.Exec(`UPDATE items SET state=?,reason='',title=?,have=?,aired=?,total=?,jellyfin_id=?,done_at=? WHERE id=?`,
				stDone, i.Title, i.Have, i.Aired, i.Total, i.JellyfinID, i.DoneAt, i.ID); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		log.Printf("%d request(s) fulfilled, %d message(s) for %d people, held for approval: %v", len(requests), len(letters), len(all), held)
		a.nudge()
	}
	return err
}

func (a *App) cancelFor(item int64, why string) error {
	_, err := a.st.db.Exec(`UPDATE outbox SET status='cancelled',error=? WHERE status IN ('queued','held','unsure') AND kind IN ('ready','manual') AND item_ids LIKE ?`,
		why, fmt.Sprintf("%%,%d,%%", item))
	return err
}

func (a *App) nudge() {
	for _, c := range []chan struct{}{a.kickWA, a.kickMail} {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

// alert emails the admin about the app itself.
func (a *App) alert(subject, body, dedupe string) {
	addr := a.adminEmail()
	if addr == "" {
		log.Printf("alert with nowhere to send it: %s", subject)
		return
	}
	at := now()
	if _, err := a.st.db.Exec(`INSERT OR IGNORE INTO outbox(created,queued_at,channel,address,intended,kind,subject,body,status,dedupe) VALUES(?,?,'email',?,'You','alert',?,?,'queued',?)`,
		at, at, addr, subject, body, dedupe); err != nil {
		log.Printf("could not queue an alert: %v", err)
	}
	a.nudge()
}

func (a *App) adminEmail() string {
	p, ok := a.st.Admin()
	if !ok {
		return ""
	}
	return p.Email
}

// run sends what is due on one channel, one message at a time.
func (a *App) run(ctx context.Context, channel string, s Sender, patience time.Duration, kick chan struct{}) {
	for {
		pause := 15 * time.Second
		if did := a.sendNext(ctx, channel, s, patience); did {
			pause = time.Second
			if channel == "whatsapp" {
				pause = time.Duration(2500+rand.IntN(4000)) * time.Millisecond // spaced out on purpose
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(pause):
				continue
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		case <-kick:
		}
	}
}

func (a *App) sendNext(ctx context.Context, channel string, s Sender, patience time.Duration) bool {
	var m message
	err := a.st.db.QueryRow(`SELECT id,COALESCE(person_id,0),COALESCE(number_id,0),queued_at,channel,address,kind,subject,body,wa_id,item_ids,attempts,test
		FROM outbox WHERE status='queued' AND channel=? AND next_at<=? ORDER BY kind='poll' DESC, id LIMIT 1`, channel, now()).
		Scan(&m.ID, &m.PersonID, &m.NumberID, &m.QueuedAt, &m.Channel, &m.Address, &m.Kind, &m.Subject, &m.Body, &m.WaID, &m.ItemIDs, &m.Attempts, &m.Test)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err != nil {
		log.Printf("outbox: %v", err)
		return false
	}
	tooOld := now()-m.QueuedAt > int64(patience.Seconds())
	if !s.Ready() {
		if tooOld {
			a.giveUp(m, "not connected")
			return true
		}
		_, _ = a.st.db.Exec(`UPDATE outbox SET next_at=?,error='Waiting for the connection' WHERE id=?`, now()+20, m.ID)
		return true
	}
	if m.WaID == "" {
		m.WaID = a.newMessageID(channel)
	}
	if channel == "whatsapp" && m.Kind != "poll" {
		var first int64
		if a.st.db.QueryRow(`SELECT first_sent_at FROM numbers WHERE id=?`, m.NumberID).Scan(&first) == nil && first == 0 {
			m.Body += "\n\n" + a.text("text_first")
		}
	}
	// Marked before sending: if the app dies in the middle, this one is asked about instead of repeated.
	if _, err := a.st.db.Exec(`UPDATE outbox SET status='sending',attempts=attempts+1,wa_id=? WHERE id=?`, m.WaID, m.ID); err != nil {
		log.Printf("outbox: %v", err)
		return false
	}
	c, cancel := context.WithTimeout(ctx, 60*time.Second)
	if m.Kind == "poll" {
		err = a.sendPoll(c, s, m)
	} else {
		err = s.Send(c, m.Address, m.Subject, m.Body, m.WaID)
	}
	cancel()
	if err == nil {
		_, _ = a.st.db.Exec(`UPDATE outbox SET status='sent',sent_at=?,error='' WHERE id=? AND status='sending'`, now(), m.ID)
		if m.NumberID > 0 {
			_, _ = a.st.db.Exec(`UPDATE numbers SET first_sent_at=? WHERE id=? AND first_sent_at=0`, now(), m.NumberID)
			if m.Kind == "hello" && !m.Test {
				_, _ = a.st.db.Exec(`UPDATE numbers SET hello_at=? WHERE id=?`, now(), m.NumberID)
			}
		}
		if m.Kind == "vote" && channel == "whatsapp" && a.st.Bool("vote_polls", false) { // right after the message, never before it
			if err := a.queuePoll(ctx, m); err != nil {
				log.Printf("no poll for message %d: %v", m.ID, err)
			}
		}
		return true
	}
	log.Printf("message %d on %s failed: %v", m.ID, channel, err)
	var p permanent
	if errors.As(err, &p) || tooOld {
		a.giveUp(m, err.Error())
		return true
	}
	wait := min(int64(30)<<min(m.Attempts, 5), 600)
	_, _ = a.st.db.Exec(`UPDATE outbox SET status='queued',next_at=?,error=? WHERE id=?`, now()+wait, err.Error(), m.ID)
	return true
}

// giveUp marks a message as failed. A WhatsApp message then goes by email, once per person.
func (a *App) giveUp(m message, why string) {
	_, _ = a.st.db.Exec(`UPDATE outbox SET status='failed',error=? WHERE id=?`, why, m.ID)
	if m.Channel != "whatsapp" || m.PersonID == 0 || m.Kind == "hello" || m.Kind == "poll" { // these only make sense on WhatsApp
		return
	}
	p, err := a.st.Person(m.PersonID)
	if err != nil || p.Email == "" || p.EmailMode == "off" || (p.EmailMode == "always" && m.Kind != "vote") {
		return // no email, switched off, or it already gets every message by email (a vote link goes one way only)
	}
	at := now()
	key := fmt.Sprintf("backup|%s|%d|%s|%d", m.Kind, m.PersonID, m.ItemIDs, m.QueuedAt)
	if _, err := a.st.db.Exec(`INSERT OR IGNORE INTO outbox(created,queued_at,person_id,channel,address,intended,kind,subject,body,status,item_ids,test,dedupe)
		SELECT ?,?,person_id,'email',?,intended,kind,subject,body,'queued',item_ids,test,? FROM outbox WHERE id=?`, at, at, p.Email, key, m.ID); err != nil {
		log.Printf("outbox: %v", err)
	}
	a.nudge()
}

// afterCrash finds messages that were being sent when the app stopped. Nobody knows if they arrived.
func (a *App) afterCrash() error {
	r, err := a.st.db.Exec(`UPDATE outbox SET status='unsure',error='The app stopped while sending this' WHERE status='sending'`)
	if err == nil {
		if n, _ := r.RowsAffected(); n > 0 {
			log.Printf("%d message(s) were cut off while sending; the panel asks about them", n)
		}
	}
	return err
}

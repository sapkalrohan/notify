package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

// A vote can also be answered in the chat: right after the message with the link comes a WhatsApp poll.
// It belongs to the same ballot as the link, so a number still has one vote, and the latest answer counts.

const maxPollTitles = 11 // WhatsApp allows 12 choices, and one of them is "none"

// poller is a Sender that can also send polls.
type poller interface {
	Poll(ctx context.Context, address, question string, choices []string, one bool, secret []byte, id string) error
}

type pollOption struct {
	Text  string
	Title int64 // 0: none of them, they can all go
	Keep  bool
}

func shorten(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return strings.TrimSpace(string(r[:n-1])) + "…"
	}
	return s
}

// pollFor turns the titles on a ballot into a question with choices. Choices have to differ, because an
// answer only says which texts were ticked.
func pollFor(titles []VoteTitle) (question string, opts []pollOption, one bool) {
	if len(titles) == 1 {
		return "Keep " + shorten(titles[0].Name, 200) + "?", []pollOption{{"Keep it", titles[0].ID, true}, {"It can go", titles[0].ID, false}}, true
	}
	none := "None, they can all go"
	used := map[string]bool{none: true}
	for _, t := range titles {
		name := shorten(t.Name, 90)
		for i := 2; used[name]; i++ {
			name = fmt.Sprintf("%s (%d)", shorten(t.Name, 90), i)
		}
		used[name] = true
		opts = append(opts, pollOption{name, t.ID, true})
	}
	return "Which ones do you want to keep? Tick all of them, the rest can go.", append(opts, pollOption{Text: none}), false
}

// queuePoll makes the poll that follows a vote message which has just been sent.
func (a *App) queuePoll(ctx context.Context, m message) error {
	var ballot int64
	if _, err := fmt.Sscanf(m.ItemIDs, ",v%d,", &ballot); err != nil {
		return err
	}
	l, err := a.votes(ctx, `WHERE state='open' AND deadline>? AND id=(SELECT vote_id FROM ballots WHERE id=?)`, now(), ballot)
	if err != nil || len(l) == 0 {
		return err
	}
	var titles []VoteTitle
	keeps := []int64{}
	for _, b := range l[0].Ballots {
		if b.ID == ballot { // a reminder only asks about what is still open
			var done bool
			if titles, done = l[0].remindAbout(b); done { // answering again: this poll replaces what they said
				for _, t := range titles {
					if b.Choices[t.ID] {
						keeps = append(keeps, t.ID)
					}
				}
			}
		}
	}
	if len(titles) == 0 || len(titles) > maxPollTitles { // too many for a poll: the link does it
		return nil
	}
	q, opts, one := pollFor(titles)
	return a.addPoll(ctx, m, ballot, q, opts, one, keeps, fmt.Sprintf("poll|%d|%d", ballot, m.ID))
}

func (a *App) addPoll(ctx context.Context, to message, ballot int64, question string, opts []pollOption, one bool, keeps []int64, dedupe string) error {
	raw, err := json.Marshal(opts)
	before, err2 := json.Marshal(append([]int64{}, keeps...))
	if err := errors.Join(err, err2); err != nil {
		return err
	}
	secret := make([]byte, 32) // kept, so that sending again still gives answers that can be read
	if _, err := rand.Read(secret); err != nil {
		return err
	}
	body := question
	for _, o := range opts {
		body += "\n○ " + o.Text
	}
	return a.st.tx(ctx, func(tx *sql.Tx) error {
		r, err := tx.Exec(`INSERT OR IGNORE INTO outbox(created,queued_at,person_id,number_id,channel,address,intended,kind,subject,body,status,item_ids,test,dedupe)
			VALUES(?1,?1,?2,?3,'whatsapp',?4,(SELECT name FROM people WHERE id=?2),'poll',?5,?6,'queued',?7,?8,?9)`, now(), to.PersonID, to.NumberID, to.Address, question, body, to.ItemIDs, to.Test, dedupe)
		if err != nil {
			return err
		}
		if n, _ := r.RowsAffected(); n == 0 {
			return nil
		}
		id, err := r.LastInsertId()
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO polls(outbox_id,ballot_id,options,one,secret,picked) VALUES(?,?,?,?,?,?)`, id, ballot, string(raw), one, secret, string(before))
		return err
	})
}

// testPoll sends the admin a poll that belongs to no vote. Answering it gets a reply, which shows that it works.
func (a *App) testPoll(ctx context.Context) error {
	admin, ok := a.st.Admin()
	if !ok || len(admin.ActiveNumbers()) == 0 {
		return errors.New("add your own WhatsApp number under People first")
	}
	q, opts, one := pollFor([]VoteTitle{{ID: 1, Name: "Example movie 1"}, {ID: 2, Name: "Example movie 2"}, {ID: 3, Name: "Example movie 3"}})
	for _, n := range admin.ActiveNumbers() {
		to := message{PersonID: admin.ID, NumberID: n.ID, Address: n.Phone, ItemIDs: ",", Test: true}
		if err := a.addPoll(ctx, to, 0, "Test. "+q, opts, one, nil, fmt.Sprintf("testpoll|%d|%s", now()/60, n.Phone)); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) sendPoll(ctx context.Context, s Sender, m message) error {
	p, ok := s.(poller)
	if !ok {
		return permanent{errors.New("this way of sending has no polls")}
	}
	var raw string
	var one bool
	var secret []byte
	if err := a.st.db.QueryRow(`SELECT options,one,secret FROM polls WHERE outbox_id=?`, m.ID).Scan(&raw, &one, &secret); err != nil {
		return permanent{errors.New("the poll is gone")}
	}
	var opts []pollOption
	if err := json.Unmarshal([]byte(raw), &opts); err != nil {
		return permanent{err}
	}
	var texts []string
	for _, o := range opts {
		texts = append(texts, o.Text)
	}
	return p.Poll(ctx, m.Address, m.Subject, texts, one, secret, m.WaID)
}

// ourPoll says whether this is a poll we sent to this number.
func (a *App) ourPoll(waID, phone string) (n bool) {
	_ = a.st.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM polls p JOIN outbox o ON o.id=p.outbox_id WHERE o.wa_id=? AND o.wa_id<>'' AND o.address=?)`, waID, phone).Scan(&n)
	return
}

// pollAnswer saves what is ticked in a poll now. Every tap sends the whole selection again, as hashes of the texts.
func (a *App) pollAnswer(ctx context.Context, waID, phone string, picked [][]byte, at int64) (reply string) {
	if !a.ourPoll(waID, phone) {
		return ""
	}
	err := a.st.tx(ctx, func(tx *sql.Tx) error {
		var id, ballot, last int64
		var raw, old string
		var late bool
		if err := tx.QueryRow(`SELECT p.outbox_id,p.ballot_id,p.options,p.picked,p.at,p.late FROM polls p JOIN outbox o ON o.id=p.outbox_id WHERE o.wa_id=? AND o.address=?`, waID, phone).
			Scan(&id, &ballot, &raw, &old, &last, &late); err != nil {
			return err
		}
		if at < last { // arrived out of order
			return nil
		}
		var opts []pollOption
		var before, kept []int64 // ticked last time, ticked now
		if err := errors.Join(json.Unmarshal([]byte(raw), &opts), json.Unmarshal([]byte(old), &before)); err != nil {
			return err
		}
		var texts []string
		goes, any := map[int64]bool{}, false
		for _, o := range opts {
			h := sha256.Sum256([]byte(o.Text))
			if !slices.ContainsFunc(picked, func(p []byte) bool { return bytes.Equal(p, h[:]) }) {
				continue
			}
			any, texts = true, append(texts, o.Text)
			switch {
			case o.Keep:
				kept = append(kept, o.Title)
			case o.Title > 0:
				goes[o.Title] = true
			}
		}
		if ballot == 0 {
			reply = "It works: nothing is ticked now."
			if any {
				reply = "It works: you ticked " + joinAnd(texts) + "."
			}
			reply += "\nThis was only a test. To use polls for real votes, switch them on in Setup → Options:\n" + a.cfg.PanelURL + "/setup#options"
		} else {
			var open bool
			var code string
			if err := tx.QueryRow(`SELECT v.state='open' AND v.deadline>?,b.code FROM ballots b JOIN votes v ON v.id=b.vote_id WHERE b.id=?`, now(), ballot).Scan(&open, &code); err != nil {
				return err
			}
			if !open {
				if !late {
					reply = "This vote is over, so that didn't count. The result:\n" + a.cfg.VoteURL + "/v/" + code
				}
				_, err := tx.Exec(`UPDATE polls SET late=1 WHERE outbox_id=?`, id)
				return err
			}
			for i, o := range opts {
				if o.Title == 0 || slices.ContainsFunc(opts[:i], func(x pollOption) bool { return x.Title == o.Title }) {
					continue
				}
				var keeps bool // a Keep from the link, which this poll doesn't show
				if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM choices WHERE ballot_id=? AND title_id=? AND keep=1)`, ballot, o.Title).Scan(&keeps); err != nil {
					return err
				}
				keep := slices.Contains(kept, o.Title)
				var err error
				switch {
				case !keep && !goes[o.Title] && (len(kept) > 0 || !any) && keeps && !slices.Contains(before, o.Title):
					// not ticked, but they never ticked it here either: their Keep from the link stays
				case any:
					_, err = tx.Exec(`INSERT INTO choices(ballot_id,title_id,keep,at) VALUES(?,?,?,?) ON CONFLICT(ballot_id,title_id) DO UPDATE SET keep=excluded.keep,at=excluded.at`, ballot, o.Title, keep, now())
				default: // everything was unticked: no answer
					_, err = tx.Exec(`DELETE FROM choices WHERE ballot_id=? AND title_id=?`, ballot, o.Title)
				}
				if err != nil {
					return err
				}
			}
			if _, err := tx.Exec(`UPDATE ballots SET answered_at=CASE WHEN EXISTS(SELECT 1 FROM choices WHERE ballot_id=?1) THEN ?2 ELSE 0 END WHERE id=?1`, ballot, now()); err != nil {
				return err
			}
		}
		ticked, err := json.Marshal(append([]int64{}, kept...))
		if err == nil {
			_, err = tx.Exec(`UPDATE polls SET picked=?,at=? WHERE outbox_id=?`, string(ticked), at, id)
		}
		return err
	})
	if err != nil {
		log.Printf("a poll answer couldn't be saved: %v", err)
		return pollTrouble
	}
	return reply
}

const pollTrouble = "Sorry, that tap didn't get through. Please answer with the link in the message above."

// queueTestPoll is the command "notify test-poll". The running app sends it within a few seconds.
func queueTestPoll() error {
	cfg := loadConfig()
	st, err := openStore(cfg.StateDir)
	if err != nil {
		return err
	}
	defer st.db.Close()
	c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return (&App{cfg: cfg, st: st}).testPoll(c)
}

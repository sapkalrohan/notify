package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	_ "golang.org/x/crypto/x509roots/fallback"
	"google.golang.org/protobuf/proto"
)

// WhatsApp links one number, like WhatsApp Web does. It never stores or logs what people write.
type WhatsApp struct {
	app  *App
	box  *sqlstore.Container
	mu   sync.Mutex
	cli  *whatsmeow.Client
	qr   string
	busy bool   // showing QR codes
	note string // the last problem, in plain words
	down time.Time
}

func newWhatsApp(ctx context.Context, a *App) (*WhatsApp, error) {
	store.DeviceProps.Os = proto.String("Sapkalflix notify")
	box := sqlstore.NewWithDB(a.st.db, "sqlite", waLog.Noop)
	if err := box.Upgrade(ctx); err != nil {
		return nil, fmt.Errorf("prepare the WhatsApp tables: %w", err)
	}
	return &WhatsApp{app: a, box: box}, nil
}

func (w *WhatsApp) client(ctx context.Context) (*whatsmeow.Client, error) {
	d, err := w.box.GetFirstDevice(ctx)
	if err != nil {
		return nil, err
	}
	c := whatsmeow.NewClient(d, waLog.Noop)
	c.ManualHistorySyncDownload = true // old chats are none of our business
	c.AddEventHandler(w.handle)
	return c, nil
}

// start reconnects a number that was linked before.
func (w *WhatsApp) start(ctx context.Context) error {
	c, err := w.client(ctx)
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.cli, w.down = c, time.Now()
	w.mu.Unlock()
	if c.Store.ID != nil {
		go func() {
			for ctx.Err() == nil && c.Store.ID != nil && !c.IsConnected() {
				if err := c.Connect(); err == nil || errors.Is(err, whatsmeow.ErrAlreadyConnected) {
					return
				}
				time.Sleep(20 * time.Second)
			}
		}()
	}
	return nil
}

type waStatus struct {
	Linked, Connected, Pairing bool
	QR, Note, Phone            string
	Down                       time.Time
}

func (w *WhatsApp) Status() waStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := waStatus{QR: w.qr, Note: w.note, Pairing: w.busy, Down: w.down}
	if w.cli != nil && w.cli.Store.ID != nil {
		s.Linked, s.Phone = true, w.cli.Store.ID.User
		s.Connected = w.cli.IsLoggedIn()
	}
	return s
}

func (w *WhatsApp) Ready() bool { return w.Status().Connected }

// Pair shows QR codes for about two and a half minutes, or until one is scanned.
func (w *WhatsApp) Pair(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.busy {
		return nil
	}
	if w.cli != nil && w.cli.Store.ID != nil {
		return errors.New("a number is already linked")
	}
	if w.cli != nil {
		w.cli.Disconnect()
	}
	c, err := w.client(ctx)
	if err != nil {
		return err
	}
	ch, err := c.GetQRChannel(ctx)
	if err != nil {
		return err
	}
	w.cli, w.busy, w.qr, w.note = c, true, "", ""
	go func() {
		if err := c.Connect(); err != nil {
			w.mu.Lock()
			w.note, w.busy = "Can't reach WhatsApp: "+err.Error(), false
			w.mu.Unlock()
			return
		}
		for it := range ch {
			w.mu.Lock()
			w.qr = ""
			switch it.Event {
			case "code":
				w.qr = it.Code
			case "success":
				w.note = ""
				log.Print("WhatsApp: a number was linked")
			case "timeout":
				w.note = "Nobody scanned the code in time. Press the button for a new one."
			default:
				w.note = "Linking failed (" + it.Event + "). Press the button to try again."
			}
			w.mu.Unlock()
		}
		w.mu.Lock()
		w.busy, w.qr = false, ""
		w.mu.Unlock()
		if c.Store.ID == nil {
			c.Disconnect()
		}
	}()
	return nil
}

func (w *WhatsApp) Unlink(ctx context.Context) error {
	w.mu.Lock()
	c := w.cli
	w.mu.Unlock()
	if c == nil || c.Store.ID == nil {
		return nil
	}
	if err := c.Logout(ctx); err != nil {
		return fmt.Errorf("WhatsApp didn't confirm it: %v. You can also remove it on the phone, under Linked devices", err)
	}
	w.mu.Lock()
	w.note = ""
	w.mu.Unlock()
	return nil
}

func (w *WhatsApp) set(note string, up bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.note = note
	if up {
		w.down = time.Time{}
	} else if w.down.IsZero() {
		w.down = time.Now()
	}
}

func (w *WhatsApp) handle(e any) {
	switch v := e.(type) {
	case *events.Connected:
		log.Print("WhatsApp: connected")
		w.set("", true)
		w.app.nudge()
	case *events.Disconnected:
		w.set("Reconnecting", false)
	case *events.LoggedOut:
		log.Printf("WhatsApp: unlinked, reason %d", int(v.Reason))
		w.set("WhatsApp unlinked the number. Scan the QR code again.", false)
		w.app.alert("WhatsApp needs a new QR code",
			"WhatsApp unlinked the number, so messages go by email for now.\n\nOpen the panel and scan the QR code again: "+w.app.cfg.PanelURL+"/setup",
			fmt.Sprint("loggedout", time.Now().Format("2006-01-02T15")))
	case *events.TemporaryBan:
		log.Printf("WhatsApp: temporary ban, code %d for %v", int(v.Code), v.Expire)
		w.set(fmt.Sprintf("WhatsApp blocked the number for %v. Messages go by email meanwhile.", v.Expire.Round(time.Minute)), false)
		w.app.alert("WhatsApp blocked the number for a while",
			fmt.Sprintf("WhatsApp blocked the number for %v. Messages go by email meanwhile.", v.Expire.Round(time.Minute)), fmt.Sprint("ban", time.Now().Format("2006-01-02")))
	case *events.ClientOutdated:
		w.set("The app is too old for WhatsApp now. It needs an update.", false)
		w.app.alert("notify needs an update", "WhatsApp doesn't accept this version any more. Messages go by email until it is updated.\n\nFetch the newest whatsmeow, build it again and restart (update.sh on the server).", "outdated"+time.Now().Format("2006-01-02"))
	case *events.StreamReplaced:
		w.set("Another program is using the same link.", false)
	case *events.NotifyAccountReachoutTimelock:
		if v.IsActive {
			w.set("WhatsApp is limiting messages to people who never wrote to this number. Ask them to say hi first.", true)
		} else {
			w.set("", true)
		}
	case *events.Receipt:
		if v.Type == types.ReceiptTypeDelivered || v.Type == types.ReceiptTypeRead {
			for _, id := range v.MessageIDs {
				_, _ = w.app.st.db.Exec(`UPDATE outbox SET status='delivered' WHERE wa_id=? AND status IN ('sent','sending','unsure')`, id)
			}
		}
	case *events.Message:
		w.inbound(v)
	}
}

func (w *WhatsApp) inbound(v *events.Message) {
	if v.Info.IsFromMe || v.Info.IsGroup || v.Info.Chat.Server == types.BroadcastServer || v.Info.Chat.Server == types.NewsletterServer {
		return
	}
	who := v.Info.Sender.ToNonAD()
	if who.Server == types.HiddenUserServer {
		if v.Info.SenderAlt.Server == types.DefaultUserServer {
			who = v.Info.SenderAlt.ToNonAD()
		} else if p, err := w.cli.Store.LIDs.GetPNForLID(context.Background(), who); err == nil && !p.IsEmpty() {
			who = p.ToNonAD()
		} else {
			return
		}
	}
	text := v.Message.GetConversation()
	if text == "" {
		text = v.Message.GetExtendedTextMessage().GetText()
	}
	reply := w.app.heard(who.User, text)
	if u := v.Message.GetPollUpdateMessage(); u != nil {
		reply = w.polled(v, u.GetPollCreationMessageKey().GetID(), who.User, u.GetSenderTimestampMS())
	}
	if reply == "" {
		return
	}
	go func() {
		c, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		if _, err := w.cli.SendMessage(c, v.Info.Chat, &waE2E.Message{Conversation: proto.String(reply)}); err != nil {
			log.Printf("WhatsApp: could not send a reply: %v", err)
		}
	}()
}

var longNumbers = regexp.MustCompile(`\d{6,}`)

// polled reads the answer to one of our polls.
func (w *WhatsApp) polled(v *events.Message, id, phone string, at int64) string {
	if !w.app.ourPoll(id, phone) {
		return ""
	}
	c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	p, err := w.cli.DecryptPollVote(c, v)
	if err != nil { // the reason may name a phone number
		log.Printf("WhatsApp: a poll answer couldn't be read: %s", longNumbers.ReplaceAllString(err.Error(), "…"))
		return pollTrouble
	}
	return w.app.pollAnswer(c, id, phone, p.GetSelectedOptions(), at)
}

// heard notes that a known number wrote to us and handles STOP and START. The text itself is not kept.
func (a *App) heard(phone, text string) (reply string) {
	nums, err := a.st.numbers(`WHERE phone=?`, phone)
	if err != nil || len(nums) == 0 {
		return ""
	}
	n := nums[0]
	_, _ = a.st.db.Exec(`UPDATE numbers SET heard_at=?,on_whatsapp=1 WHERE id=?`, now(), n.ID)
	switch strings.ToUpper(strings.Trim(text, " \t\r\n.!")) {
	case "STOP":
		_, _ = a.st.db.Exec(`UPDATE numbers SET active=0,stopped_at=? WHERE id=?`, now(), n.ID)
		_, _ = a.st.db.Exec(`UPDATE outbox SET status='cancelled',error='Replied STOP' WHERE number_id=? AND status IN ('queued','held','unsure')`, n.ID)
		return "Done, no more messages. Reply START to turn them on again."
	case "START":
		if !n.Active && n.StoppedAt > 0 {
			_, _ = a.st.db.Exec(`UPDATE numbers SET active=1,stopped_at=0 WHERE id=?`, n.ID)
			return "Messages are on again."
		}
	}
	return ""
}

// Check asks WhatsApp whether a number exists there.
func (w *WhatsApp) Check(ctx context.Context, phone string) (jid string, exists bool, err error) {
	if !w.Ready() {
		return "", false, errors.New("WhatsApp isn't connected")
	}
	r, err := w.cli.IsOnWhatsApp(ctx, []string{"+" + phone})
	if err != nil {
		return "", false, fmt.Errorf("WhatsApp couldn't check the number: %v", err)
	}
	for _, x := range r {
		if x.IsIn {
			return x.JID.ToNonAD().String(), true, nil
		}
	}
	return "", false, nil
}

func (w *WhatsApp) Send(ctx context.Context, phone, _, body, id string) error {
	to, err := w.address(ctx, phone)
	if err == nil {
		_, err = w.cli.SendMessage(ctx, to, &waE2E.Message{Conversation: proto.String(body)}, whatsmeow.SendRequestExtra{ID: id})
	}
	return err
}

// Poll sends a poll. The secret is what its answers are encrypted with.
func (w *WhatsApp) Poll(ctx context.Context, phone, question string, choices []string, one bool, secret []byte, id string) error {
	to, err := w.address(ctx, phone)
	if err != nil {
		return err
	}
	most := 0 // as many as they like
	if one {
		most = 1
	}
	m := w.cli.BuildPollCreation(question, choices, most)
	m.MessageContextInfo.MessageSecret = secret
	_, err = w.cli.SendMessage(ctx, to, m, whatsmeow.SendRequestExtra{ID: id})
	return err
}

// address finds where to send to for a number, and remembers it.
func (w *WhatsApp) address(ctx context.Context, phone string) (types.JID, error) {
	nums, err := w.app.st.numbers(`WHERE phone=?`, phone)
	if err != nil {
		return types.EmptyJID, err
	}
	jid := ""
	if len(nums) > 0 {
		jid = nums[0].JID
	}
	if jid == "" {
		j, ok, err := w.Check(ctx, phone)
		if err != nil {
			return types.EmptyJID, err
		}
		if len(nums) > 0 {
			_, _ = w.app.st.db.Exec(`UPDATE numbers SET jid=?,on_whatsapp=? WHERE id=?`, j, ok, nums[0].ID)
		}
		if !ok {
			return types.EmptyJID, permanent{errors.New("this number isn't on WhatsApp")}
		}
		jid = j
	}
	to, err := types.ParseJID(jid)
	if err != nil {
		return types.EmptyJID, permanent{errors.New("the saved WhatsApp address isn't valid")}
	}
	return to, nil
}

func (a *App) newMessageID(channel string) string {
	if channel == "whatsapp" {
		a.wa.mu.Lock()
		defer a.wa.mu.Unlock()
		if a.wa.cli != nil {
			return a.wa.cli.GenerateMessageID()
		}
	}
	return randomCode(24)
}

// guard emails the admin when WhatsApp has been away for a while.
func (w *WhatsApp) guard(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s := w.Status()
		if s.Linked && !s.Connected && !s.Down.IsZero() && time.Since(s.Down) > 15*time.Minute {
			w.app.alert("WhatsApp is disconnected", "The WhatsApp link has been down for 15 minutes, so messages go by email for now. It keeps trying to reconnect.\n\nPanel: "+w.app.cfg.PanelURL+"/setup",
				fmt.Sprint("down", s.Down.Unix()))
		}
	}
}

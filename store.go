package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS sessions (hash TEXT PRIMARY KEY, expires INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS people (
  id INTEGER PRIMARY KEY, name TEXT NOT NULL,
  seerr_id INTEGER UNIQUE, jellyfin_id TEXT UNIQUE,
  email TEXT NOT NULL DEFAULT '', email_mode TEXT NOT NULL DEFAULT 'backup',
  is_admin INTEGER NOT NULL DEFAULT 0, hidden INTEGER NOT NULL DEFAULT 0,
  requests INTEGER NOT NULL DEFAULT 0, email_edited INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS numbers (
  id INTEGER PRIMARY KEY, person_id INTEGER NOT NULL REFERENCES people(id) ON DELETE CASCADE,
  phone TEXT NOT NULL UNIQUE, label TEXT NOT NULL DEFAULT '', jid TEXT NOT NULL DEFAULT '',
  on_whatsapp INTEGER NOT NULL DEFAULT -1, active INTEGER NOT NULL DEFAULT 1,
  added_by TEXT NOT NULL DEFAULT 'admin', stopped_at INTEGER NOT NULL DEFAULT 0,
  hello_at INTEGER NOT NULL DEFAULT 0, heard_at INTEGER NOT NULL DEFAULT 0, first_sent_at INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS items (
  id INTEGER PRIMARY KEY, request_id INTEGER NOT NULL, kind TEXT NOT NULL, season INTEGER NOT NULL DEFAULT -1,
  seerr_user INTEGER NOT NULL, media_id INTEGER NOT NULL, tmdb INTEGER NOT NULL, tvdb INTEGER NOT NULL DEFAULT 0,
  title TEXT NOT NULL DEFAULT '', state TEXT NOT NULL DEFAULT 'open', reason TEXT NOT NULL DEFAULT '',
  have INTEGER NOT NULL DEFAULT 0, aired INTEGER NOT NULL DEFAULT 0, total INTEGER NOT NULL DEFAULT 0,
  seasons_in_show INTEGER NOT NULL DEFAULT 0, jellyfin_id TEXT NOT NULL DEFAULT '',
  complete_since INTEGER NOT NULL DEFAULT 0, manual_at INTEGER NOT NULL DEFAULT 0,
  requested_at INTEGER NOT NULL DEFAULT 0, done_at INTEGER NOT NULL DEFAULT 0,
  UNIQUE(request_id, season));
CREATE TABLE IF NOT EXISTS also_tell (
  kind TEXT NOT NULL, tmdb INTEGER NOT NULL, person_id INTEGER NOT NULL REFERENCES people(id) ON DELETE CASCADE,
  PRIMARY KEY(kind, tmdb, person_id));
CREATE TABLE IF NOT EXISTS dont_tell (
  kind TEXT NOT NULL, tmdb INTEGER NOT NULL, person_id INTEGER NOT NULL REFERENCES people(id) ON DELETE CASCADE,
  PRIMARY KEY(kind, tmdb, person_id));
CREATE TABLE IF NOT EXISTS waits (
  tmdb INTEGER NOT NULL, person_id INTEGER NOT NULL REFERENCES people(id) ON DELETE CASCADE, number_id INTEGER NOT NULL,
  name TEXT NOT NULL, text TEXT NOT NULL, created INTEGER NOT NULL, PRIMARY KEY(tmdb, person_id, number_id));
CREATE TABLE IF NOT EXISTS outbox (
  id INTEGER PRIMARY KEY, created INTEGER NOT NULL, queued_at INTEGER NOT NULL,
  person_id INTEGER, number_id INTEGER, channel TEXT NOT NULL, address TEXT NOT NULL DEFAULT '',
  intended TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL, subject TEXT NOT NULL DEFAULT '', body TEXT NOT NULL,
  status TEXT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0, next_at INTEGER NOT NULL DEFAULT 0,
  error TEXT NOT NULL DEFAULT '', wa_id TEXT NOT NULL DEFAULT '', item_ids TEXT NOT NULL DEFAULT '',
  test INTEGER NOT NULL DEFAULT 0, sent_at INTEGER NOT NULL DEFAULT 0, dedupe TEXT UNIQUE);
CREATE INDEX IF NOT EXISTS outbox_due ON outbox(status, next_at);
CREATE INDEX IF NOT EXISTS outbox_wa ON outbox(wa_id);
CREATE TABLE IF NOT EXISTS votes (
  id INTEGER PRIMARY KEY, created INTEGER NOT NULL, deadline INTEGER NOT NULL, closed_at INTEGER NOT NULL DEFAULT 0,
  state TEXT NOT NULL DEFAULT 'open', test INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS vote_titles (
  id INTEGER PRIMARY KEY, vote_id INTEGER NOT NULL REFERENCES votes(id) ON DELETE CASCADE,
  key TEXT NOT NULL, kind TEXT NOT NULL, name TEXT NOT NULL, size INTEGER NOT NULL, jellyfin_id TEXT NOT NULL DEFAULT '',
  last_watched INTEGER NOT NULL DEFAULT 0, outcome TEXT NOT NULL DEFAULT '', why TEXT NOT NULL DEFAULT '',
  kept_until INTEGER NOT NULL DEFAULT 0, deleted_at INTEGER NOT NULL DEFAULT 0, UNIQUE(vote_id, key));
CREATE TABLE IF NOT EXISTS vote_cares (
  title_id INTEGER NOT NULL REFERENCES vote_titles(id) ON DELETE CASCADE, person_id INTEGER NOT NULL, why TEXT NOT NULL,
  PRIMARY KEY(title_id, person_id));
CREATE TABLE IF NOT EXISTS ballots (
  id INTEGER PRIMARY KEY, vote_id INTEGER NOT NULL REFERENCES votes(id) ON DELETE CASCADE, person_id INTEGER NOT NULL,
  channel TEXT NOT NULL, who TEXT NOT NULL, code TEXT NOT NULL UNIQUE, answered_at INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS choices (
  ballot_id INTEGER NOT NULL REFERENCES ballots(id) ON DELETE CASCADE, title_id INTEGER NOT NULL REFERENCES vote_titles(id) ON DELETE CASCADE,
  keep INTEGER NOT NULL, at INTEGER NOT NULL, PRIMARY KEY(ballot_id, title_id));
CREATE TABLE IF NOT EXISTS polls (
  outbox_id INTEGER PRIMARY KEY REFERENCES outbox(id) ON DELETE CASCADE, ballot_id INTEGER NOT NULL, options TEXT NOT NULL,
  one INTEGER NOT NULL, secret BLOB NOT NULL, picked TEXT NOT NULL DEFAULT '[]', at INTEGER NOT NULL DEFAULT 0, late INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS visitors (
  hash TEXT PRIMARY KEY, person_id INTEGER NOT NULL REFERENCES people(id) ON DELETE CASCADE, expires INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS links (code TEXT PRIMARY KEY, jellyfin_id TEXT NOT NULL UNIQUE, title TEXT NOT NULL DEFAULT '');
`

// Store is the one database file. Keys and passwords are sealed with a key kept in a second file, so a
// copy of the database alone does not reveal them.
type Store struct {
	db   *sql.DB
	aead cipher.AEAD
}

func openStore(dir string) (*Store, error) {
	keyPath := filepath.Join(dir, "secret.key")
	key, err := os.ReadFile(keyPath)
	if errors.Is(err, os.ErrNotExist) {
		key = make([]byte, 32)
		if _, err = rand.Read(key); err != nil {
			return nil, err
		}
		if err = os.WriteFile(keyPath, key, 0o600); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	dsn := "file:" + filepath.Join(dir, "notify.db") +
		"?_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if _, err = db.Exec(schema); err != nil {
		return nil, fmt.Errorf("prepare database: %w", err)
	}
	for _, c := range [][2]string{{"votes", "started_by INTEGER NOT NULL DEFAULT 0"}, {"people", "no_votes INTEGER NOT NULL DEFAULT 0"},
		{"ballots", "reminded_at INTEGER NOT NULL DEFAULT 0"}} { // added later
		name, _, _ := strings.Cut(c[1], " ")
		var n int
		if err = db.QueryRow(`SELECT count(*) FROM pragma_table_info(?) WHERE name=?`, c[0], name).Scan(&n); err == nil && n == 0 {
			_, err = db.Exec(`ALTER TABLE ` + c[0] + ` ADD COLUMN ` + c[1])
		}
		if err != nil {
			return nil, fmt.Errorf("prepare database: %w", err)
		}
	}
	_ = os.Chmod(filepath.Join(dir, "notify.db"), 0o600)
	return &Store{db: db, aead: aead}, nil
}

func (s *Store) Get(key string) string {
	var v string
	_ = s.db.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v)
	return v
}

func (s *Store) Or(key, def string) string {
	if v := s.Get(key); v != "" {
		return v
	}
	return def
}

func (s *Store) Set(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

func (s *Store) SetSecret(key, value string) error {
	if value == "" {
		return s.Set("secret:"+key, "")
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	sealed := s.aead.Seal(nonce, nonce, []byte(value), []byte(key))
	return s.Set("secret:"+key, base64.StdEncoding.EncodeToString(sealed))
}

func (s *Store) Secret(key string) string {
	raw, err := base64.StdEncoding.DecodeString(s.Get("secret:" + key))
	if err != nil || len(raw) < s.aead.NonceSize() {
		return ""
	}
	n := s.aead.NonceSize()
	plain, err := s.aead.Open(nil, raw[:n], raw[n:], []byte(key))
	if err != nil {
		return ""
	}
	return string(plain)
}

// Bool options default to the given value until they are saved once.
func (s *Store) Bool(key string, def bool) bool {
	switch s.Get(key) {
	case "1":
		return true
	case "0":
		return false
	}
	return def
}

func (s *Store) SetBool(key string, v bool) error {
	if v {
		return s.Set(key, "1")
	}
	return s.Set(key, "0")
}

type Person struct {
	ID         int64
	Name       string
	SeerrID    sql.NullInt64
	JellyfinID sql.NullString
	Email      string
	EmailMode  string // backup, always, off
	IsAdmin    bool
	Hidden     bool
	Requests   int
	NoVotes    bool // can't start delete votes
	Numbers    []Number
}

type Number struct {
	ID, PersonID                           int64
	Phone, Label, JID                      string
	OnWhatsApp                             int // -1 not checked, 0 no, 1 yes
	Active                                 bool
	AddedBy                                string
	StoppedAt, HelloAt, HeardAt, FirstSent int64
}

func (n Number) Pretty() string { return prettyPhone(n.Phone) }

func (p Person) ActiveNumbers() (out []Number) {
	for _, n := range p.Numbers {
		if n.Active && n.OnWhatsApp != 0 {
			out = append(out, n)
		}
	}
	return
}

const personCols = `id,name,seerr_id,jellyfin_id,email,email_mode,is_admin,hidden,requests,no_votes`

func (s *Store) People(where string, args ...any) ([]Person, error) {
	rows, err := s.db.Query(`SELECT `+personCols+` FROM people `+where, args...)
	if err != nil {
		return nil, err
	}
	var out []Person
	for rows.Next() {
		var p Person
		if err := rows.Scan(&p.ID, &p.Name, &p.SeerrID, &p.JellyfinID, &p.Email, &p.EmailMode, &p.IsAdmin, &p.Hidden, &p.Requests, &p.NoVotes); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	byID := map[int64]int{}
	for i := range out {
		byID[out[i].ID] = i
	}
	nums, err := s.numbers(`ORDER BY id`)
	if err != nil {
		return nil, err
	}
	for _, n := range nums {
		if i, ok := byID[n.PersonID]; ok {
			out[i].Numbers = append(out[i].Numbers, n)
		}
	}
	return out, nil
}

func (s *Store) Person(id int64) (Person, error) {
	l, err := s.People(`WHERE id=?`, id)
	if err == nil && len(l) == 0 {
		err = sql.ErrNoRows
	}
	if err != nil {
		return Person{}, err
	}
	return l[0], nil
}

func (s *Store) Admin() (Person, bool) {
	l, err := s.People(`WHERE is_admin=1 LIMIT 1`)
	if err != nil || len(l) == 0 {
		return Person{}, false
	}
	return l[0], true
}

func (s *Store) numbers(where string, args ...any) ([]Number, error) {
	rows, err := s.db.Query(`SELECT id,person_id,phone,label,jid,on_whatsapp,active,added_by,stopped_at,hello_at,heard_at,first_sent_at FROM numbers `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Number
	for rows.Next() {
		var n Number
		if err := rows.Scan(&n.ID, &n.PersonID, &n.Phone, &n.Label, &n.JID, &n.OnWhatsApp, &n.Active, &n.AddedBy, &n.StoppedAt, &n.HelloAt, &n.HeardAt, &n.FirstSent); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Store) Number(id int64) (Number, error) {
	l, err := s.numbers(`WHERE id=?`, id)
	if err == nil && len(l) == 0 {
		err = sql.ErrNoRows
	}
	if err != nil {
		return Number{}, err
	}
	return l[0], nil
}

// Item is one thing somebody asked for: a movie, or one season of a show.
type Item struct {
	ID, RequestID, SeerrUser, MediaID, TMDB, TVDB int64
	Kind                                          string // movie, season
	Season                                        int
	Title, State, Reason, JellyfinID              string
	Have, Aired, Total, SeasonsInShow             int
	CompleteSince, ManualAt, RequestedAt, DoneAt  int64
}

const itemCols = `id,request_id,kind,season,seerr_user,media_id,tmdb,tvdb,title,state,reason,have,aired,total,seasons_in_show,jellyfin_id,complete_since,manual_at,requested_at,done_at`

func (s *Store) Items(where string, args ...any) ([]Item, error) {
	rows, err := s.db.Query(`SELECT `+itemCols+` FROM items `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Item
	for rows.Next() {
		var i Item
		if err := rows.Scan(&i.ID, &i.RequestID, &i.Kind, &i.Season, &i.SeerrUser, &i.MediaID, &i.TMDB, &i.TVDB, &i.Title, &i.State, &i.Reason,
			&i.Have, &i.Aired, &i.Total, &i.SeasonsInShow, &i.JellyfinID, &i.CompleteSince, &i.ManualAt, &i.RequestedAt, &i.DoneAt); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

func (s *Store) Item(id int64) (Item, error) {
	l, err := s.Items(`WHERE id=?`, id)
	if err == nil && len(l) == 0 {
		err = sql.ErrNoRows
	}
	if err != nil {
		return Item{}, err
	}
	return l[0], nil
}

func (s *Store) SaveItem(i Item) error {
	_, err := s.db.Exec(`UPDATE items SET title=?,state=?,reason=?,have=?,aired=?,total=?,seasons_in_show=?,jellyfin_id=?,complete_since=?,done_at=? WHERE id=?`,
		i.Title, i.State, i.Reason, i.Have, i.Aired, i.Total, i.SeasonsInShow, i.JellyfinID, i.CompleteSince, i.DoneAt, i.ID)
	return err
}

// Link gives a Jellyfin title a short code on the public address, always the same one for the same title.
func (s *Store) Link(base, jellyfinID, title string) (string, error) {
	if jellyfinID == "" {
		return "", errors.New("no Jellyfin title to link to")
	}
	var code string
	err := s.db.QueryRow(`SELECT code FROM links WHERE jellyfin_id=?`, jellyfinID).Scan(&code)
	for tries := 0; errors.Is(err, sql.ErrNoRows) && tries < 5; tries++ {
		code = randomCode(7)
		if _, e := s.db.Exec(`INSERT INTO links(code,jellyfin_id,title) VALUES(?,?,?)`, code, jellyfinID, title); e == nil {
			err = nil
		}
	}
	if err != nil {
		return "", err
	}
	return strings.TrimRight(base, "/") + "/t/" + code, nil
}

func randomCode(n int) string {
	const abc = "abcdefghjkmnpqrstuvwxyz23456789" // no look-alikes
	b := make([]byte, n)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = abc[int(b[i])%len(abc)]
	}
	return string(b)
}

func (s *Store) tx(ctx context.Context, f func(*sql.Tx) error) error {
	t, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := f(t); err != nil {
		_ = t.Rollback()
		return err
	}
	return t.Commit()
}

func now() int64 { return time.Now().Unix() }

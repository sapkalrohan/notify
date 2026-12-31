package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

//go:embed web
var webFiles embed.FS

const cookieName = "__Host-notify"

type Panel struct {
	a     *App
	tmpl  *template.Template
	mu    sync.Mutex
	flash []flashNote
	tries Tries
}

type flashNote struct {
	Bad  bool
	Text string
}

func ago(t int64) string {
	if t == 0 {
		return "never"
	}
	d := time.Since(time.Unix(t, 0))
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return plural(int(d.Minutes()), "minute") + " ago"
	case d < 48*time.Hour:
		return plural(int(d.Hours()), "hour") + " ago"
	case d < 60*24*time.Hour:
		return plural(int(d.Hours()/24), "day") + " ago"
	}
	return time.Unix(t, 0).Format("2 Jan 2006")
}

func plural(n int, w string) string {
	if n == 1 {
		return "1 " + w
	}
	return fmt.Sprint(n, " ", w, "s")
}

// assetVersion changes when the script or the styles do, so that no browser shows a new page with an old script.
func assetVersion() string {
	h := sha256.New()
	for _, f := range []string{"web/app.js", "web/style.css"} {
		b, _ := webFiles.ReadFile(f)
		_, _ = h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))[:8]
}

func newPanel(a *App) *Panel {
	version := assetVersion()
	f := template.FuncMap{"version": func() string { return version }, "ago": ago, "plural": plural, "show": showName, "stop": func(s string) string { return strings.TrimRight(s, ".") + "." }, "cap": func(s string) string {
		if s == "" {
			return s
		}
		return strings.ToUpper(s[:1]) + s[1:]
	}, "gb": gb, "day": day, "join": joinAnd, "date": func(t int64) string { return time.Unix(t, 0).Format("2 Jan") },
		"when": func(t int64) string { return time.Unix(t, 0).Format("Mon 2 Jan, 15:04") }}
	return &Panel{a: a, tmpl: template.Must(template.New("").Funcs(f).ParseFS(webFiles, "web/*.html"))}
}

func (p *Panel) say(format string, args ...any) { p.add(false, format, args...) }
func (p *Panel) bad(format string, args ...any) { p.add(true, format, args...) }
func (p *Panel) add(bad bool, format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := fmt.Sprintf(format, args...)
	if s != "" {
		s = strings.ToUpper(s[:1]) + s[1:]
	}
	p.flash = append(p.flash, flashNote{bad, s})
}

type view struct {
	Page      string
	Title     string
	Flash     []flashNote
	TestMode  bool
	WA        waStatus
	Connected bool
	Held      int
	Votes     bool // one of the vote pages
	Data      any
}

func (p *Panel) show(w http.ResponseWriter, page, title string, data any) {
	p.mu.Lock()
	fl := p.flash
	p.flash = nil
	p.mu.Unlock()
	v := view{Page: page, Title: title, Flash: fl, TestMode: p.a.st.Bool("test_mode", true), WA: p.a.wa.Status(), Connected: p.a.connected(), Data: data}
	v.Votes = page == "votes" || page == "pick" || page == "ask" || page == "askmore" || page == "remind" || page == "vote" || page == "remove"
	_ = p.a.st.db.QueryRow(`SELECT count(*) FROM outbox WHERE status IN ('held','unsure')`).Scan(&v.Held)
	p.render(w, "layout", v)
}

func (p *Panel) render(w http.ResponseWriter, name string, data any) {
	var b bytes.Buffer
	if err := p.tmpl.ExecuteTemplate(&b, name, data); err != nil {
		log.Printf("page %s: %v", name, err)
		http.Error(w, "This page couldn't be shown.", 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b.Bytes())
}

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

func (p *Panel) signedIn(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	var exp int64
	return p.a.st.db.QueryRow(`SELECT expires FROM sessions WHERE hash=?`, hashToken(c.Value)).Scan(&exp) == nil && exp > now()
}

func (p *Panel) handler() http.Handler {
	in := http.NewServeMux() // needs a sign-in
	in.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		to := "/requests"
		if !p.a.connected() || !p.a.st.Bool("guide_done", false) {
			to = "/setup"
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
	})
	in.HandleFunc("POST /logout", p.logout)
	in.HandleFunc("GET /setup", p.setup)
	in.HandleFunc("GET /setup/wa", p.setupWA)
	in.HandleFunc("POST /setup/app/{name}", p.saveApp)
	in.HandleFunc("POST /setup/test/{name}", p.testApp)
	in.HandleFunc("POST /setup/wa/{do}", p.doWA)
	in.HandleFunc("POST /setup/mail", p.saveMail)
	in.HandleFunc("POST /setup/mail/test", p.testMail)
	in.HandleFunc("POST /setup/options", p.saveOptions)
	in.HandleFunc("POST /setup/text/{key}", p.saveText)
	in.HandleFunc("POST /setup/testmode", p.testMode)
	in.HandleFunc("POST /setup/done", p.guideDone)
	in.HandleFunc("GET /people", p.people)
	in.HandleFunc("GET /people/contacts.csv", p.contacts)
	in.HandleFunc("POST /people/paste", p.paste)
	in.HandleFunc("POST /people/{id}", p.savePerson)
	in.HandleFunc("POST /numbers/{id}/{do}", p.doNumber)
	in.HandleFunc("GET /requests", p.requests)
	in.HandleFunc("POST /requests/check", p.checkNow)
	in.HandleFunc("GET /requests/{id}", p.request)
	in.HandleFunc("POST /requests/{id}/notify", p.notifyNow)
	in.HandleFunc("POST /requests/{id}/tell", p.alsoTell)
	in.HandleFunc("GET /movies", p.movies)
	in.HandleFunc("GET /movies/{id}", p.movie)
	in.HandleFunc("POST /movies/{id}", p.tellMovie)
	in.HandleFunc("POST /movies/{id}/cancel", p.cancelWait)
	in.HandleFunc("POST /setup/qbittorrent", p.saveQBit)
	in.HandleFunc("POST /setup/deleting", p.saveDeleting)
	in.HandleFunc("GET /votes", p.votes)
	in.HandleFunc("GET /votes/new", p.pickTitles)
	in.HandleFunc("GET /votes/ask", p.askWho)
	in.HandleFunc("POST /votes/start", p.startVote)
	in.HandleFunc("GET /votes/{id}", p.vote)
	in.HandleFunc("POST /votes/{id}/end", p.endVote)
	in.HandleFunc("POST /votes/{id}/cancel", p.cancelVote)
	in.HandleFunc("POST /votes/{id}/approve", p.approveVote)
	in.HandleFunc("GET /votes/{id}/remind", p.whoToRemind)
	in.HandleFunc("POST /votes/{id}/remind", p.remind)
	in.HandleFunc("GET /votes/{id}/ask", p.whoElse)
	in.HandleFunc("POST /votes/{id}/ask", p.askMore)
	in.HandleFunc("GET /votes/{id}/delete", p.previewDelete)
	in.HandleFunc("POST /votes/{id}/delete", p.delete)
	in.HandleFunc("GET /messages", p.messages)
	in.HandleFunc("POST /messages/approve", p.approveAll)
	in.HandleFunc("POST /messages/{id}/{do}", p.doMessage)

	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	m.HandleFunc("GET /web/{file}", func(w http.ResponseWriter, r *http.Request) {
		f := r.PathValue("file")
		if strings.HasSuffix(f, ".html") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=300")
		http.ServeFileFS(w, r, webFiles, "web/"+f)
	})
	m.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) {
		if p.signedIn(r) {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		p.render(w, "login", map[string]any{"User": p.a.cfg.AdminUser})
	})
	m.HandleFunc("POST /login", p.login)
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !p.signedIn(r) {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		in.ServeHTTP(w, r)
	})
	guard := http.NewCrossOriginProtection()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Robots-Tag", "noindex, nofollow")
		r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
		guard.Handler(m).ServeHTTP(w, r)
	})
}

func (p *Panel) login(w http.ResponseWriter, r *http.Request) {
	user, pass := strings.TrimSpace(r.FormValue("user")), r.FormValue("pass")
	oops := func(code int, msg string) {
		w.WriteHeader(code)
		p.render(w, "login", map[string]any{"User": p.a.cfg.AdminUser, "Error": msg})
	}
	takeBack, ok := p.tries.begin(limit{"panel", 4}) // fewer than Jellyfin allows, so this page can't lock the account
	if !ok {
		oops(429, "Too many wrong tries. Wait 15 minutes.")
		return
	}
	if !strings.EqualFold(user, p.a.cfg.AdminUser) {
		oops(401, "Only "+p.a.cfg.AdminUser+" can open this panel.")
		return
	}
	jf := p.a.jellyfin()
	l, err := jf.Login(context.WithoutCancel(r.Context()), user, pass) // hanging up doesn't give the try back
	if wrongPassword(err) {
		oops(401, "Jellyfin didn't accept that password.")
		return
	}
	if err != nil {
		takeBack()
		oops(502, "Can't sign you in right now: "+err.Error())
		return
	}
	defer jf.Logout(context.WithoutCancel(r.Context()), l.AccessToken)
	known := p.a.st.Get("jellyfin_admin_id")
	if !l.User.Policy.IsAdministrator || (known != "" && known != l.User.ID) {
		oops(401, "That isn't the admin account.")
		return
	}
	takeBack()
	if known == "" {
		_ = p.a.st.Set("jellyfin_admin_id", l.User.ID)
	}
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	tok := base64.RawURLEncoding.EncodeToString(raw)
	exp := time.Now().Add(30 * 24 * time.Hour)
	_, _ = p.a.st.db.Exec(`DELETE FROM sessions WHERE expires<?`, now())
	if _, err := p.a.st.db.Exec(`INSERT INTO sessions(hash,expires) VALUES(?,?)`, hashToken(tok), exp.Unix()); err != nil {
		oops(500, "Couldn't save the sign-in.")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: tok, Path: "/", Expires: exp, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	p.connect(r.Context(), l.AccessToken, user, pass)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// connect fetches the app's own keys once, using the sign-in that just happened. The password is not kept.
func (p *Panel) connect(ctx context.Context, token, user, pass string) {
	st := p.a.st
	if st.Get("jellyfin_server") == "" {
		var info struct {
			ID string `json:"Id"`
		}
		if call(ctx, plainClient, "Jellyfin", "GET", p.a.jellyfin().Base+"/System/Info/Public", nil, nil, &info) == nil {
			_ = st.Set("jellyfin_server", info.ID)
		}
	}
	if st.Secret("jellyfin_key") == "" {
		if k, err := p.a.jellyfin().EnsureKey(ctx, token); err != nil {
			p.bad("Couldn't get a Jellyfin key by itself: %v. You can paste one below.", err)
		} else {
			_ = st.SetSecret("jellyfin_key", k)
		}
	}
	if st.Secret("seerr_key") == "" || st.Secret("sonarr_key") == "" || st.Secret("radarr_key") == "" {
		key, sonarr, radarr, err := p.a.seerr().Fetch(ctx, user, pass)
		if key != "" && st.Secret("seerr_key") == "" {
			_ = st.SetSecret("seerr_key", key)
		}
		for name, s := range map[string]arrSettings{"sonarr": sonarr, "radarr": radarr} {
			if s.APIKey != "" && st.Secret(name+"_key") == "" {
				_ = st.SetSecret(name+"_key", s.APIKey)
				_ = st.Set(name+"_url", s.URL())
			}
		}
		if err != nil {
			p.bad("Couldn't get everything from Seerr by itself: %v. You can paste the missing keys below.", err)
		}
	}
	if p.a.connected() {
		p.poke()
	}
}

func (p *Panel) poke() {
	select {
	case p.a.wake <- struct{}{}:
	default:
	}
}

func (p *Panel) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		_, _ = p.a.st.db.Exec(`DELETE FROM sessions WHERE hash=?`, hashToken(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/", MaxAge: -1, Secure: true, HttpOnly: true})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---- Setup ----

type appRow struct {
	Name, Label, URL string
	HasKey           bool
}

type textRow struct{ Key, Label, Text, Example, Words string }

type setupData struct {
	TestOn                          bool
	Apps                            []appRow
	WA                              waCard
	Host, Port, User, From, Sender  string
	HasPass, MailTested             bool
	AdminEmail                      string
	WaitFull                        bool
	Texts                           []textRow
	Missing, Total                  int
	LastCheck                       int64
	CheckError                      string
	Done                            []bool
	DoneCount                       int
	GuideDone                       bool
	QBitURL, QBitUser, VoteRule     string
	QBitOK, QBitHasPass, DeleteReal bool
	VoteDays, KeepDays              int
	PeopleVotes, VotesWait, Polls   bool
	VoteURL                         string
}

type waCard struct {
	waStatus
	Img    template.URL
	Pretty string
}

func (p *Panel) waCard() waCard {
	c := waCard{waStatus: p.a.wa.Status()}
	if c.QR != "" {
		if b, err := qrcode.Encode(c.QR, qrcode.Medium, 320); err == nil {
			c.Img = template.URL("data:image/png;base64," + base64.StdEncoding.EncodeToString(b))
		}
	}
	if c.Phone != "" {
		c.Pretty = prettyPhone(c.Phone)
	}
	return c
}

func (p *Panel) apps() []appRow {
	a := p.a
	row := func(name, label, url string) appRow { return appRow{name, label, url, a.st.Secret(name+"_key") != ""} }
	return []appRow{row("jellyfin", "Jellyfin", a.jellyfin().Base), row("seerr", "Seerr", a.seerr().Base),
		row("sonarr", "Sonarr", a.sonarr().Base), row("radarr", "Radarr", a.radarr().Base)}
}

func (p *Panel) setup(w http.ResponseWriter, r *http.Request) {
	st := p.a.st
	d := setupData{TestOn: st.Bool("test_mode", true), Apps: p.apps(), WA: p.waCard(), Host: st.Get("smtp_host"), Port: st.Or("smtp_port", "465"), User: st.Get("smtp_user"),
		From: st.Get("smtp_from"), Sender: st.Or("smtp_name", "Sapkalflix"), HasPass: st.Secret("smtp_pass") != "", MailTested: st.Bool("mail_tested", false),
		AdminEmail: p.a.adminEmail(), WaitFull: st.Bool("wait_full_season", false), GuideDone: st.Bool("guide_done", false),
		QBitURL: p.a.qbit().Base, QBitUser: st.Get("qbit_user"), QBitHasPass: st.Secret("qbit_pass") != "", QBitOK: p.a.qbitReady(), DeleteReal: st.Bool("delete_real", false),
		VoteRule: p.a.voteRule(), VoteDays: p.a.voteDays(), KeepDays: p.a.keepDays(),
		PeopleVotes: st.Bool("people_votes", true), VotesWait: st.Bool("votes_wait", false), Polls: st.Bool("vote_polls", false), VoteURL: p.a.cfg.VoteURL}
	d.LastCheck, _ = strconv.ParseInt(st.Get("last_check"), 10, 64)
	d.CheckError = st.Get("last_check_error")
	if l, err := st.People(`WHERE hidden=0`); err == nil {
		d.Total = len(l)
		for _, x := range l {
			if len(x.Numbers) == 0 && x.Email == "" {
				d.Missing++
			}
		}
	}
	ex := exampleItems()
	link := p.a.cfg.PublicURL + "/t/abc2345"
	example := func(key string) string {
		t := p.a.text
		var s string
		switch key {
		case "text_movie":
			_, s = announceText(t, Announcement{Items: ex[:1]}, link)
		case "text_season":
			_, s = announceText(t, Announcement{Items: ex[1:2], Rest: ex[2:3]}, link)
		case "text_airing":
			_, s = announceText(t, Announcement{Items: ex[3:4]}, link)
		case "text_manual":
			s = manualText(t, ex[4], link)
		case "text_vote":
			s = voteText(t, []asked{{"St. Vincent", "watched it on 12 Apr 2026"}}, now()+7*86400, p.a.cfg.VoteURL+"/v/…")
		default:
			s = t(key)
		}
		return s
	}
	for _, x := range [][2]string{{"text_movie", "A movie is ready"}, {"text_season", "A season is complete"}, {"text_airing", "A season that is still airing"},
		{"text_manual", "“Notify now” button"}, {"text_hello", "“Say hello” button"}, {"text_vote", "Delete vote"}, {"text_first", "Added to the first message to a number"}} {
		words := ""
		for _, s := range textWords[x[0]] {
			words += "{" + s + "} "
		}
		d.Texts = append(d.Texts, textRow{x[0], x[1], p.a.text(x[0]), example(x[0]), words})
	}
	d.Done = []bool{d.Apps[0].HasKey && d.Apps[1].HasKey, d.Apps[2].HasKey && d.Apps[3].HasKey, d.WA.Linked, d.HasPass && d.MailTested, d.Total > 0 && d.Missing < d.Total}
	for _, x := range d.Done {
		if x {
			d.DoneCount++
		}
	}
	p.show(w, "setup", "Setup", d)
}

func exampleItems() []Item {
	return []Item{{Kind: "movie", Title: "St. Vincent"},
		{Kind: "season", Title: "The Young Offenders", Season: 4, Have: 6, Aired: 6, Total: 6, SeasonsInShow: 5},
		{Kind: "season", Title: "The Young Offenders", Season: 5, SeasonsInShow: 5},
		{Kind: "season", Title: "Harry Potter", Season: 1, Have: 2, Aired: 2, Total: 8, SeasonsInShow: 1},
		{Kind: "season", Title: "Chumbak", Season: 1, Have: 11, Aired: 16, Total: 16, SeasonsInShow: 1}}
}

func (p *Panel) setupWA(w http.ResponseWriter, _ *http.Request) { p.render(w, "wa", p.waCard()) }

func back(w http.ResponseWriter, r *http.Request, to string) {
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (p *Panel) saveApp(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	defer back(w, r, "/setup#apps")
	ok := false
	for _, x := range p.apps() {
		ok = ok || x.Name == name
	}
	u, err := url.Parse(trimURL(r.FormValue("url")))
	if !ok || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		p.bad("that address isn't valid. It looks like http://sonarr:8989")
		return
	}
	_ = p.a.st.Set(name+"_url", u.String())
	if k := strings.TrimSpace(r.FormValue("key")); k != "" {
		_ = p.a.st.SetSecret(name+"_key", k)
	}
	p.test(r.Context(), name)
}

func (p *Panel) testApp(w http.ResponseWriter, r *http.Request) {
	p.test(r.Context(), r.PathValue("name"))
	back(w, r, "/setup#apps")
}

func (p *Panel) test(ctx context.Context, name string) {
	a := p.a
	var err error
	var found string
	switch name {
	case "jellyfin":
		var u []jfUser
		u, err = a.jellyfin().Users(ctx)
		found = "Jellyfin works, " + plural(len(u), "user")
	case "seerr":
		var u map[int64]seerrUser
		u, err = a.seerr().Users(ctx)
		found = "Seerr works, " + plural(len(u), "user")
	case "sonarr", "radarr":
		x := a.sonarr()
		if name == "radarr" {
			x = a.radarr()
		}
		var s struct{ Version string }
		err = x.get(ctx, "/system/status", &s)
		found = x.Name + " works, version " + s.Version
	default:
		return
	}
	if err != nil {
		p.bad("%v", err)
		return
	}
	p.say("%s", found)
}

func (p *Panel) doWA(w http.ResponseWriter, r *http.Request) {
	defer back(w, r, "/setup#whatsapp")
	switch r.PathValue("do") {
	case "pair":
		if err := p.a.wa.Pair(context.WithoutCancel(r.Context())); err != nil {
			p.bad("%v", err)
		}
	case "unlink":
		if err := p.a.wa.Unlink(r.Context()); err != nil {
			p.bad("%v", err)
		} else {
			p.say("the number is unlinked")
		}
	case "test":
		admin, ok := p.a.st.Admin()
		if !ok || len(admin.ActiveNumbers()) == 0 {
			p.bad("add your own number under People first, then the test goes there")
			return
		}
		p.queueTest(admin, "whatsapp")
	case "testpoll":
		if err := p.a.testPoll(r.Context()); err != nil {
			p.bad("%v", err)
			return
		}
		p.a.nudge()
		p.say("a test poll is on its way to your own number. Tick something in it and you get a reply")
	}
}

func (p *Panel) queueTest(admin Person, channel string) {
	at := now()
	add := func(addr string, num any) {
		if _, err := p.a.st.db.Exec(`INSERT INTO outbox(created,queued_at,person_id,number_id,channel,address,intended,kind,subject,body,status) VALUES(?,?,?,?,?,?,?,'test',?,?,'queued')`,
			at, at, admin.ID, num, channel, addr, admin.Name, "Test from Sapkalflix", "This is a test from your notify panel. If you can read this, it works."); err != nil {
			p.bad("couldn't queue the test: %v", err)
			return
		}
	}
	if channel == "email" {
		add(admin.Email, nil)
	} else {
		for _, n := range admin.ActiveNumbers() {
			add(n.Phone, n.ID)
		}
	}
	p.a.nudge()
	p.say("test on its way. Messages shows whether it arrived.")
}

func (p *Panel) saveMail(w http.ResponseWriter, r *http.Request) {
	defer back(w, r, "/setup#email")
	st := p.a.st
	from := realEmail(r.FormValue("from"))
	port, err := strconv.Atoi(r.FormValue("port"))
	host := strings.TrimSpace(r.FormValue("host"))
	if from == "" || err != nil || port < 1 || port > 65535 || host == "" {
		p.bad("check the server, the port and the sender address")
		return
	}
	_ = st.Set("smtp_host", host)
	_ = st.Set("smtp_port", fmt.Sprint(port))
	_ = st.Set("smtp_user", strings.TrimSpace(r.FormValue("user")))
	_ = st.Set("smtp_from", from)
	_ = st.Set("smtp_name", strings.TrimSpace(r.FormValue("sender")))
	if v := r.FormValue("pass"); v != "" {
		_ = st.SetSecret("smtp_pass", v)
	}
	_ = st.SetBool("mail_tested", false)
	p.say("saved. Send a test to check it.")
}

func (p *Panel) testMail(w http.ResponseWriter, r *http.Request) {
	defer back(w, r, "/setup#email")
	to := p.a.adminEmail()
	if to == "" {
		p.bad("add your own email under People first")
		return
	}
	c, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	if err := p.a.mail.Send(c, to, "Test from Sapkalflix", "This is a test from your notify panel. If you can read this, it works.\n\nIf it was in your spam folder, mark it as not spam.", randomCode(24)); err != nil {
		p.bad("%v", err)
		return
	}
	_ = p.a.st.SetBool("mail_tested", true)
	p.say("sent to %s. Look in the spam folder too.", to)
}

func (p *Panel) saveOptions(w http.ResponseWriter, r *http.Request) {
	_ = p.a.st.SetBool("wait_full_season", r.FormValue("wait_full") == "1")
	_ = p.a.st.SetBool("people_votes", r.FormValue("people_votes") == "1")
	_ = p.a.st.SetBool("votes_wait", r.FormValue("votes_wait") == "1")
	_ = p.a.st.SetBool("vote_polls", r.FormValue("vote_polls") == "1")
	for _, k := range []string{"vote_days", "keep_days"} {
		if _, err := strconv.Atoi(r.FormValue(k)); err == nil {
			_ = p.a.st.Set(k, r.FormValue(k)) // a number that makes no sense is ignored where it is used
		}
	}
	if v := r.FormValue("vote_rule"); v == "one" || v == "majority" {
		_ = p.a.st.Set("vote_rule", v)
	}
	p.say("saved")
	back(w, r, "/setup#options")
}

func (p *Panel) saveText(w http.ResponseWriter, r *http.Request) {
	defer back(w, r, "/setup#texts")
	key := r.PathValue("key")
	if _, ok := defaultTexts[key]; !ok {
		return
	}
	if r.FormValue("reset") != "" {
		_ = p.a.st.Set(key, "")
		p.say("back to the original text")
		return
	}
	t := strings.TrimSpace(strings.ReplaceAll(r.FormValue("text"), "\r\n", "\n"))
	if err := checkText(key, t); err != nil {
		p.bad("not saved: %v", err)
		return
	}
	_ = p.a.st.Set(key, t)
	p.say("text saved")
}

func (p *Panel) testMode(w http.ResponseWriter, r *http.Request) {
	on := r.FormValue("on") == "1"
	_ = p.a.st.SetBool("test_mode", on)
	if on {
		p.say("test mode is on. Everything goes to you.")
	} else {
		p.say("test mode is off. Messages now go to the real people.")
	}
	back(w, r, "/setup")
}

func (p *Panel) guideDone(w http.ResponseWriter, r *http.Request) {
	_ = p.a.st.SetBool("guide_done", true)
	back(w, r, "/requests")
}

// ---- People ----

func (p *Panel) people(w http.ResponseWriter, r *http.Request) {
	l, err := p.a.st.People(`ORDER BY requests DESC, name COLLATE NOCASE`)
	if err != nil {
		p.bad("%v", err)
	}
	var missing, ready, hidden []Person
	for _, x := range l {
		switch {
		case x.Hidden:
			hidden = append(hidden, x)
		case len(x.Numbers) == 0:
			missing = append(missing, x)
		default:
			ready = append(ready, x)
		}
	}
	p.show(w, "people", "People", map[string]any{"Missing": missing, "Ready": ready, "Hidden": hidden, "Linked": p.a.wa.Status().Linked})
}

func id(r *http.Request) int64 {
	n, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return n
}

func (p *Panel) savePerson(w http.ResponseWriter, r *http.Request) {
	x, err := p.a.st.Person(id(r))
	defer func() { back(w, r, fmt.Sprintf("/people#p%d", x.ID)) }()
	if err != nil {
		return
	}
	raw := strings.TrimSpace(r.FormValue("email"))
	mail := realEmail(raw)
	if raw != "" && mail == "" {
		p.bad("%s isn't a valid email address", raw)
		return
	}
	mode := r.FormValue("mode")
	if mode != "backup" && mode != "always" && mode != "off" {
		mode = "backup"
	}
	edited := mail != x.Email
	if _, err := p.a.st.db.Exec(`UPDATE people SET email=?,email_mode=?,hidden=?,no_votes=?,email_edited=MAX(email_edited,?) WHERE id=?`, mail, mode, r.FormValue("hidden") == "1", r.FormValue("no_votes") == "1", edited, x.ID); err != nil {
		p.bad("%v", err)
		return
	}
	if phone := strings.TrimSpace(r.FormValue("phone")); phone != "" {
		if err := p.newNumber(r.Context(), x, phone, r.FormValue("label")); err != nil {
			p.bad("%v", err)
			return
		}
	}
	p.say("saved %s", x.Name)
}

// newNumber saves a number and asks WhatsApp whether it exists.
func (p *Panel) newNumber(ctx context.Context, person Person, raw, label string) error {
	d, err := cleanPhone(raw)
	if err != nil {
		return fmt.Errorf("%s: %v", strings.TrimSpace(raw), err)
	}
	if n, err := p.a.st.numbers(`WHERE phone=?`, d); err == nil && len(n) > 0 {
		who := "someone else"
		if o, err := p.a.st.Person(n[0].PersonID); err == nil {
			who = o.Name
		}
		return fmt.Errorf("%s already belongs to %s", prettyPhone(d), who)
	}
	jid, on := "", -1
	if p.a.wa.Ready() {
		j, exists, err := p.a.wa.Check(ctx, d)
		if err == nil {
			jid, on = j, 0
			if exists {
				on = 1
			}
		}
	}
	if _, err := p.a.st.db.Exec(`INSERT INTO numbers(person_id,phone,label,jid,on_whatsapp) VALUES(?,?,?,?,?)`, person.ID, d, strings.TrimSpace(label), jid, on); err != nil {
		return err
	}
	if on == 0 {
		return fmt.Errorf("saved %s for %s, but it isn't on WhatsApp. Check it for a typo", prettyPhone(d), person.Name)
	}
	return nil
}

// paste reads lines like: name, email, +91 98765 43210, +91 91234 56789 (Mum)
func (p *Panel) paste(w http.ResponseWriter, r *http.Request) {
	defer back(w, r, "/people")
	l, err := p.a.st.People("")
	if err != nil {
		p.bad("%v", err)
		return
	}
	byName := map[string]Person{}
	for _, x := range l {
		byName[strings.ToLower(x.Name)] = x
	}
	numbers, emails := 0, 0
	for _, line := range strings.Split(r.FormValue("list"), "\n") {
		parts := strings.FieldsFunc(line, func(c rune) bool { return c == ',' || c == ';' || c == '\t' })
		if len(parts) == 0 || strings.TrimSpace(line) == "" {
			continue
		}
		x, ok := byName[strings.ToLower(strings.TrimSpace(parts[0]))]
		if !ok {
			p.bad("nobody is called “%s”. Use the Seerr or Jellyfin name.", strings.TrimSpace(parts[0]))
			continue
		}
		for _, s := range parts[1:] {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			if m := realEmail(s); m != "" {
				if _, err := p.a.st.db.Exec(`UPDATE people SET email=?,email_edited=1 WHERE id=?`, m, x.ID); err == nil {
					emails++
				}
				continue
			}
			label := ""
			if a, b := strings.LastIndexByte(s, '('), strings.LastIndexByte(s, ')'); b == len(s)-1 && a > 6 {
				label, s = s[a+1:b], s[:a]
			}
			if err := p.newNumber(r.Context(), x, s, label); err != nil {
				p.bad("%s: %v", x.Name, err)
				continue
			}
			numbers++
		}
	}
	p.say("added %s and %s", plural(numbers, "number"), plural(emails, "email"))
}

func (p *Panel) doNumber(w http.ResponseWriter, r *http.Request) {
	n, err := p.a.st.Number(id(r))
	to := fmt.Sprintf("/people#p%d", n.PersonID)
	defer func() { back(w, r, to) }()
	if err != nil {
		p.bad("that number is gone")
		return
	}
	db := p.a.st.db
	switch r.PathValue("do") {
	case "on":
		_, _ = db.Exec(`UPDATE numbers SET active=1,stopped_at=0 WHERE id=?`, n.ID)
	case "off":
		_, _ = db.Exec(`UPDATE numbers SET active=0 WHERE id=?`, n.ID)
	case "label":
		_, _ = db.Exec(`UPDATE numbers SET label=? WHERE id=?`, strings.TrimSpace(r.FormValue("label")), n.ID)
	case "delete":
		_, _ = db.Exec(`UPDATE outbox SET status='cancelled',error='The number was removed' WHERE number_id=? AND status IN ('queued','held','unsure')`, n.ID)
		_, _ = db.Exec(`DELETE FROM numbers WHERE id=?`, n.ID)
		p.say("removed %s", n.Pretty())
	case "check":
		j, ok, err := p.a.wa.Check(r.Context(), n.Phone)
		if err != nil {
			p.bad("%v", err)
			return
		}
		_, _ = db.Exec(`UPDATE numbers SET jid=?,on_whatsapp=? WHERE id=?`, j, ok, n.ID)
		if !ok {
			p.bad("%s isn't on WhatsApp", n.Pretty())
		} else {
			p.say("%s is on WhatsApp", n.Pretty())
		}
	case "hello":
		if !p.a.wa.Status().Linked {
			p.bad("link the spare number in Setup first")
			return
		}
		x, err := p.a.sayHello(r.Context(), n)
		switch {
		case err != nil:
			p.bad("%v", err)
		case p.a.st.Bool("test_mode", true):
			p.say("test mode is on, so the hello for %s goes to you instead", x.Name)
		default:
			p.say("hello to %s is on its way", x.Name)
		}
	}
}

func (p *Panel) contacts(w http.ResponseWriter, _ *http.Request) {
	l, err := p.a.st.People(`ORDER BY name COLLATE NOCASE`)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", `attachment; filename="notify-contacts-`+time.Now().Format("2006-01-02")+`.csv"`)
	c := csv.NewWriter(w)
	_ = c.Write([]string{"name", "email", "numbers"})
	safe := func(s string) string { // a spreadsheet must not run a name as a formula
		if s != "" && strings.ContainsRune("=+-@", rune(s[0])) {
			return "'" + s
		}
		return s
	}
	for _, x := range l {
		var n []string
		for _, y := range x.Numbers {
			s := "+" + y.Phone
			if y.Label != "" {
				s += " (" + y.Label + ")"
			}
			n = append(n, s)
		}
		_ = c.Write([]string{safe(x.Name), safe(x.Email), strings.Join(n, "; ")})
	}
	c.Flush()
}

// ---- Requests ----

type reqRow struct {
	Item
	Who string
}

func (p *Panel) names() map[int64]string {
	m := map[int64]string{}
	l, _ := p.a.st.People("")
	for _, x := range l {
		if x.SeerrID.Valid {
			m[x.SeerrID.Int64] = x.Name
		}
	}
	return m
}

func (p *Panel) requests(w http.ResponseWriter, _ *http.Request) {
	items, err := p.a.st.Items(`WHERE state='open' ORDER BY requested_at DESC, title, season`)
	if err != nil {
		p.bad("%v", err)
	}
	names := p.names()
	var part, lost, wait []reqRow
	for _, i := range items {
		x := reqRow{i, names[i.SeerrUser]}
		switch {
		case i.Kind == "season" && i.Have > 0:
			part = append(part, x)
		case strings.HasPrefix(i.Reason, "Lost") || strings.HasPrefix(i.Reason, "Deleted") || strings.HasPrefix(i.Reason, "Seerr couldn't"):
			lost = append(lost, x)
		default:
			wait = append(wait, x)
		}
	}
	recent, _ := p.a.st.Items(`WHERE state='done' ORDER BY done_at DESC LIMIT 15`)
	var done []reqRow
	for _, i := range recent {
		done = append(done, reqRow{i, names[i.SeerrUser]})
	}
	last, _ := strconv.ParseInt(p.a.st.Get("last_check"), 10, 64)
	p.show(w, "requests", "Requests", map[string]any{"Partly": part, "Lost": lost, "Waiting": wait, "Done": done, "Last": last,
		"Error": p.a.st.Get("last_check_error"), "First": !p.a.st.Bool("baseline_done", false)})
}

func (p *Panel) checkNow(w http.ResponseWriter, r *http.Request) {
	defer back(w, r, "/requests")
	if !p.a.connected() {
		p.bad("connect the apps in Setup first")
		return
	}
	c, cancel := context.WithTimeout(r.Context(), 100*time.Second)
	defer cancel()
	err := p.a.cycle(c)
	p.a.noteCheck(err)
	if err != nil {
		p.bad("%v", err)
		return
	}
	p.say("checked")
}

func (p *Panel) request(w http.ResponseWriter, r *http.Request) {
	it, err := p.a.st.Item(id(r))
	if err != nil {
		p.bad("that request isn't in the list any more")
		back(w, r, "/requests")
		return
	}
	c, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	fresh, err := p.a.refresh(c, it)
	if err != nil {
		p.bad("couldn't look it up just now: %v", err)
		fresh = it
	}
	text := ""
	if can := fresh.JellyfinID != "" && (fresh.Kind == "movie" || fresh.Have > 0); can {
		if link, err := p.a.st.Link(p.a.cfg.PublicURL, fresh.JellyfinID, showName(fresh)); err == nil {
			if fresh.Kind == "movie" {
				_, text = announceText(p.a.text, Announcement{Items: []Item{fresh}}, link)
			} else {
				text = manualText(p.a.text, fresh, link)
			}
		}
	}
	to, _ := p.a.recipients(fresh)
	is := map[int64]bool{}
	type dest struct {
		Person
		Targets string
		Extra   bool
		Why     string
		Later   bool // ticked under "Tell people about a movie"
	}
	var dests []dest
	for _, x := range to {
		is[x.ID] = true
		d := dest{Person: x, Targets: targets(x), Extra: !x.SeerrID.Valid || x.SeerrID.Int64 != fresh.SeerrUser, Why: "requested it"}
		if d.Extra {
			d.Why = "added by you"
			if fresh.Kind == "season" && x.SeerrID.Valid {
				if l, _ := p.a.st.Items(`WHERE kind='season' AND tmdb=? AND seerr_user=? AND state NOT IN ('declined','gone') ORDER BY season`, fresh.TMDB, x.SeerrID.Int64); len(l) > 0 {
					d.Why = "requested " + seasonList(l)
				}
			}
		}
		dests = append(dests, d)
	}
	if fresh.Kind == "movie" {
		saved, _ := waits(c, p.a.st.db, `WHERE w.tmdb=?`, fresh.TMDB)
		lines, _ := p.a.askable(c, Vote{})
		for _, x := range whoWaits(saved, lines) {
			if !is[x.ID] {
				is[x.ID] = true
				dests = append(dests, dest{Person: x, Targets: targets(x), Why: "added by you", Later: true})
			}
		}
	}
	all, _ := p.a.st.People(`WHERE hidden=0 ORDER BY name COLLATE NOCASE`)
	var others []Person
	for _, x := range all {
		if !is[x.ID] {
			others = append(others, x)
		}
	}
	p.show(w, "request", showName(fresh), map[string]any{"Item": fresh, "Text": text, "To": dests, "Others": others, "Who": p.names()[fresh.SeerrUser]})
}

func (p *Panel) notifyNow(w http.ResponseWriter, r *http.Request) {
	it, err := p.a.st.Item(id(r))
	defer back(w, r, "/requests")
	if err != nil {
		p.bad("that request isn't in the list any more")
		return
	}
	text := strings.TrimSpace(strings.ReplaceAll(r.FormValue("text"), "\r\n", "\n"))
	if text == "" || len(text) > 3000 {
		p.bad("the message is empty or too long")
		return
	}
	if now()-it.ManualAt < 60 {
		p.bad("that was sent less than a minute ago")
		return
	}
	to, err := p.a.recipients(it)
	if err != nil {
		p.bad("%v", err)
		return
	}
	admin, _ := p.a.st.Admin()
	at := now()
	err = p.a.st.tx(r.Context(), func(tx *sql.Tx) error {
		for _, x := range to {
			if err := p.a.post(tx, admin, x, note{Kind: "manual", Subject: showName(it), Body: text, Items: []Item{it}, Dedupe: fmt.Sprintf("manual,%d,%d", it.ID, at)}); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`UPDATE items SET manual_at=? WHERE id=?`, at, it.ID)
		return err
	})
	if err != nil {
		p.bad("%v", err)
		return
	}
	p.a.nudge()
	p.say("message about %s is on its way", showName(it))
}

func (p *Panel) alsoTell(w http.ResponseWriter, r *http.Request) {
	it, err := p.a.st.Item(id(r))
	if err != nil {
		back(w, r, "/requests")
		return
	}
	defer back(w, r, fmt.Sprint("/requests/", it.ID))
	who, _ := strconv.ParseInt(r.FormValue("person"), 10, 64)
	if err := p.a.tell(it, who, r.FormValue("remove") == ""); err != nil {
		p.bad("couldn't change that")
	}
}

// ---- Messages ----

type msgRow struct {
	ID, Created, SentAt              int64
	Channel, Address, Intended, Kind string
	Subject, Body, Status, Error     string
	Test                             bool
}

func (p *Panel) messages(w http.ResponseWriter, _ *http.Request) {
	rows, err := p.a.st.db.Query(`SELECT id,created,sent_at,channel,address,intended,kind,subject,body,status,error,test FROM outbox ORDER BY id DESC LIMIT 200`)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	var ask, rest []msgRow
	held := 0
	for rows.Next() {
		var m msgRow
		if err := rows.Scan(&m.ID, &m.Created, &m.SentAt, &m.Channel, &m.Address, &m.Intended, &m.Kind, &m.Subject, &m.Body, &m.Status, &m.Error, &m.Test); err != nil {
			continue
		}
		if m.Channel == "whatsapp" {
			m.Address = prettyPhone(m.Address)
		}
		if m.Status == "held" {
			held++
		}
		if m.Status == "held" || m.Status == "unsure" {
			ask = append(ask, m)
		} else {
			rest = append(rest, m)
		}
	}
	rows.Close()
	sort.SliceStable(ask, func(x, y int) bool { return ask[x].ID < ask[y].ID })
	p.show(w, "messages", "Messages", map[string]any{"Ask": ask, "Rest": rest, "HeldCount": held})
}

// release sends a held message, unless its title has been deleted meanwhile.
func (p *Panel) release(ctx context.Context, where string, args ...any) (int, error) {
	rows, err := p.a.st.db.Query(`SELECT id,item_ids FROM outbox WHERE status='held' AND `+where, args...)
	if err != nil {
		return 0, err
	}
	todo := map[int64]string{}
	for rows.Next() {
		var n int64
		var s string
		if rows.Scan(&n, &s) == nil {
			todo[n] = s
		}
	}
	rows.Close()
	lib, err := p.a.jellyfin().Library(ctx)
	if err != nil {
		return 0, fmt.Errorf("couldn't check that the titles are still there: %v", err)
	}
	sent := 0
	for n, ids := range todo {
		there := true
		for _, s := range strings.Split(strings.Trim(ids, ","), ",") {
			k, _ := strconv.ParseInt(s, 10, 64)
			it, err := p.a.st.Item(k)
			if err != nil {
				continue
			}
			if it.Kind == "movie" {
				there = there && lib.Movie[fmt.Sprint("tmdb:", it.TMDB)] != ""
			} else {
				show := lib.Show[fmt.Sprint("tvdb:", it.TVDB)]
				if show == "" {
					show = lib.Show[fmt.Sprint("tmdb:", it.TMDB)]
				}
				eps := 0
				if show != "" {
					if _, eps, err = p.a.jellyfin().Season(ctx, show, it.Season); err != nil {
						return sent, err
					}
				}
				there = there && eps > 0
			}
		}
		if !there {
			_, _ = p.a.st.db.Exec(`UPDATE outbox SET status='cancelled',error='The title was deleted' WHERE id=?`, n)
			continue
		}
		if _, err := p.a.st.db.Exec(`UPDATE outbox SET status='queued',queued_at=?,next_at=0 WHERE id=? AND status='held'`, now(), n); err == nil {
			sent++
		}
	}
	p.a.nudge()
	return sent, nil
}

func (p *Panel) approveAll(w http.ResponseWriter, r *http.Request) {
	defer back(w, r, "/messages")
	n, err := p.release(r.Context(), "1=1")
	if err != nil {
		p.bad("%v", err)
		return
	}
	p.say("%s on the way", plural(n, "message"))
}

func (p *Panel) doMessage(w http.ResponseWriter, r *http.Request) {
	defer back(w, r, "/messages")
	n := id(r)
	db := p.a.st.db
	switch r.PathValue("do") {
	case "send":
		if k, err := p.release(r.Context(), "id=?", n); err != nil {
			p.bad("%v", err)
		} else if k == 0 {
			p.bad("not sent: the title was deleted meanwhile")
		} else {
			p.say("on its way")
		}
	case "again":
		if x, err := db.Exec(`UPDATE outbox SET status='queued',queued_at=?,next_at=0,attempts=0,error='',wa_id='' WHERE id=? AND channel<>'none' AND status IN ('failed','unsure','sent','cancelled')`, now(), n); err == nil {
			if k, _ := x.RowsAffected(); k > 0 {
				p.say("sending it again")
				p.a.nudge()
			}
		}
	case "arrived":
		_, _ = db.Exec(`UPDATE outbox SET status='sent',error='' WHERE id=? AND status='unsure'`, n)
	case "cancel":
		_, _ = db.Exec(`UPDATE outbox SET status='cancelled',error='You cancelled it' WHERE id=? AND status IN ('held','queued','unsure')`, n)
	}
}

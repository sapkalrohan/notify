// notify tells people on WhatsApp and by email when what they requested on Seerr can be watched.
// One program: a watcher, an outbox, senders, the admin panel and the public links.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata"
)

type Config struct {
	StateDir, AdminUser                         string
	PanelURL, PublicURL, WatchURL, VoteURL      string // as seen from outside
	JellyfinURL, SeerrURL, SonarrURL, RadarrURL string // as seen from this container
	QBitURL, SweepSocket, TorrentsFolder        string
	PanelAddr, PublicAddr                       string
	Every                                       time.Duration
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func loadConfig() Config {
	every, err := time.ParseDuration(env("CHECK_EVERY", "5m"))
	if err != nil || every < 10*time.Second {
		every = 5 * time.Minute
	}
	return Config{
		StateDir: env("STATE_DIR", "/state"), AdminUser: env("ADMIN_USER", ""),
		PanelURL: env("PANEL_URL", ""), PublicURL: env("PUBLIC_URL", ""),
		WatchURL:    env("WATCH_URL", ""),
		VoteURL:     env("VOTE_URL", ""),
		QBitURL:     env("QBIT_URL", "http://qbittorrent:8081"),
		SweepSocket: env("SWEEP_SOCKET", "/sweep/sweep.sock"),
		JellyfinURL: env("JELLYFIN_URL", "http://jellyfin:8096"), SeerrURL: env("SEERR_URL", "http://seerr:5055"),
		SonarrURL: env("SONARR_URL", "http://sonarr:8989"), RadarrURL: env("RADARR_URL", "http://radarr:7878"),
		PanelAddr: env("PANEL_ADDR", ":5261"), PublicAddr: env("PUBLIC_ADDR", ":5262"), Every: every,
	}
}

type App struct {
	cfg              Config
	st               *Store
	wa               *WhatsApp
	mail             Mail
	wake             chan struct{}
	kickWA, kickMail chan struct{}
	cycleMu          sync.Mutex
	panel            *Panel
	shelfMu          sync.Mutex
	lastShelf        *Shelf
	deleting         sync.Mutex
	door             Door
}

func newApp(cfg Config) (*App, error) {
	st, err := openStore(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	a := &App{cfg: cfg, st: st, mail: Mail{st}, wake: make(chan struct{}, 1), kickWA: make(chan struct{}, 1), kickMail: make(chan struct{}, 1)}
	a.panel = newPanel(a)
	return a, nil
}

func server(addr string, h http.Handler) *http.Server {
	return &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 120 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10}
}

func serve() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	cfg := loadConfig()
	for k, v := range map[string]string{"ADMIN_USER": cfg.AdminUser, "PANEL_URL": cfg.PanelURL, "PUBLIC_URL": cfg.PublicURL, "WATCH_URL": cfg.WatchURL, "VOTE_URL": cfg.VoteURL} {
		if v == "" { // better not to start than to send people links that go nowhere
			return fmt.Errorf("%s isn't set. See compose.example.yaml", k)
		}
	}
	a, err := newApp(cfg)
	if err != nil {
		return err
	}
	if err := a.afterCrash(); err != nil {
		return err
	}
	if a.wa, err = newWhatsApp(ctx, a); err != nil {
		return err
	}
	if err := a.wa.start(ctx); err != nil {
		return err
	}
	go a.wa.guard(ctx)
	go a.watch(ctx)
	var senders sync.WaitGroup
	senders.Add(2)
	go func() { defer senders.Done(); a.run(ctx, "whatsapp", a.wa, waPatience, a.kickWA) }()
	go func() { defer senders.Done(); a.run(ctx, "email", a.mail, emailPatience, a.kickMail) }()

	panel, public := server(a.cfg.PanelAddr, a.panel.handler()), server(a.cfg.PublicAddr, a.publicHandler())
	fail := make(chan error, 2)
	for _, s := range []*http.Server{panel, public} {
		go func() {
			if err := s.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				fail <- err
			}
		}()
	}
	log.Printf("notify is running, test mode %v", a.st.Bool("test_mode", true))
	select {
	case err = <-fail:
	case <-ctx.Done():
	}
	stop()
	c, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_ = panel.Shutdown(c)
	_ = public.Shutdown(c)
	senders.Wait() // let a message that is on its way finish
	if a.wa.cli != nil {
		a.wa.cli.Disconnect()
	}
	_ = a.st.db.Close()
	return err
}

func health() error {
	c := &http.Client{Timeout: 4 * time.Second}
	for _, p := range []string{"5261", "5262"} {
		r, err := c.Get("http://127.0.0.1:" + p + "/healthz")
		if err != nil {
			return err
		}
		r.Body.Close()
		if r.StatusCode != 200 {
			return fmt.Errorf("port %s answered %d", p, r.StatusCode)
		}
	}
	return nil
}

// importSMTP reads mail settings as JSON on standard input, so the password never appears in a command.
func importSMTP() error {
	var m struct{ Host, Port, User, Pass, From string }
	if err := json.NewDecoder(os.Stdin).Decode(&m); err != nil {
		return errors.New("that wasn't readable")
	}
	if m.Host == "" || m.Pass == "" || realEmail(m.From) == "" {
		return errors.New("host, password or sender address is missing")
	}
	st, err := openStore(loadConfig().StateDir)
	if err != nil {
		return err
	}
	defer st.db.Close()
	for k, v := range map[string]string{"smtp_host": m.Host, "smtp_port": m.Port, "smtp_user": m.User, "smtp_from": m.From} {
		if err := st.Set(k, v); err != nil {
			return err
		}
	}
	return st.SetSecret("smtp_pass", m.Pass)
}

func main() {
	log.SetFlags(log.LstdFlags)
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve()
	case "health":
		err = health()
	case "sweeper":
		err = sweep()
	case "sweeper-health":
		err = (&App{cfg: loadConfig()}).askSweeper(context.Background(), "GET", "/ok", nil, nil)
	case "import-smtp":
		if err = importSMTP(); err == nil {
			fmt.Println("mail settings saved")
		}
	case "test-poll":
		if err = queueTestPoll(); err == nil {
			fmt.Println("a test poll is on its way to the admin")
		}
	default:
		err = fmt.Errorf("unknown command %q: use serve, health, sweeper, sweeper-health, import-smtp or test-poll", cmd)
	}
	if err != nil {
		log.Fatal(err)
	}
}

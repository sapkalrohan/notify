package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"
)

type httpError struct {
	Code int
	What string
}

func (e httpError) Error() string { return e.What }

var plainClient = &http.Client{Timeout: 25 * time.Second}

// call does one JSON request. Errors name the app and the problem, never the address with its key.
func call(ctx context.Context, c *http.Client, app, method, addr string, headers map[string]string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, addr, body)
	if err != nil {
		return fmt.Errorf("the address for %s isn't valid", app)
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := c.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("can't reach %s: %v", app, err)
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
		what := fmt.Sprintf("%s answered with an error (%d)", app, res.StatusCode)
		switch res.StatusCode {
		case 401, 403:
			what = app + " refused the key or login"
		case 404:
			what = app + " doesn't have that (404)"
		}
		return httpError{res.StatusCode, what}
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 32<<20)).Decode(out); err != nil {
		return fmt.Errorf("%s sent something unexpected", app)
	}
	return nil
}

func trimURL(s string) string { return strings.TrimRight(strings.TrimSpace(s), "/") }

// ---- Jellyfin ----

type Jellyfin struct{ Base, Key, UserID string }

func jfHeader(token string) map[string]string {
	h := `MediaBrowser Client="notify", Device="server", DeviceId="notify-panel", Version="1"`
	if token != "" {
		h += `, Token="` + token + `"`
	}
	return map[string]string{"Authorization": h}
}

type jfLogin struct {
	AccessToken string
	User        struct {
		ID     string `json:"Id"`
		Name   string
		Policy struct{ IsAdministrator bool }
	}
}

func (j Jellyfin) Login(ctx context.Context, user, pass string) (l jfLogin, err error) {
	err = call(ctx, plainClient, "Jellyfin", "POST", j.Base+"/Users/AuthenticateByName", jfHeader(""),
		map[string]string{"Username": user, "Pw": pass}, &l)
	return
}

// Who asks which account a sign-in belongs to. Only the token is sent along: with a name for the app or the
// device, Jellyfin would rename the person's own device to that.
func (j Jellyfin) Who(ctx context.Context, token string) (string, error) {
	var u struct {
		ID string `json:"Id"`
	}
	err := call(ctx, plainClient, "Jellyfin", "GET", j.Base+"/Users/Me", map[string]string{"Authorization": `MediaBrowser Token="` + token + `"`}, nil, &u)
	return u.ID, err
}

func (j Jellyfin) Logout(ctx context.Context, token string) {
	_ = call(ctx, plainClient, "Jellyfin", "POST", j.Base+"/Sessions/Logout", jfHeader(token), nil, nil)
}

// EnsureKey finds this app's own API key in Jellyfin, or makes one.
func (j Jellyfin) EnsureKey(ctx context.Context, adminToken string) (string, error) {
	find := func() (string, error) {
		var r struct {
			Items []struct{ AccessToken, AppName string }
		}
		if err := call(ctx, plainClient, "Jellyfin", "GET", j.Base+"/Auth/Keys", jfHeader(adminToken), nil, &r); err != nil {
			return "", err
		}
		for _, k := range r.Items {
			if k.AppName == "notify" {
				return k.AccessToken, nil
			}
		}
		return "", nil
	}
	if k, err := find(); err != nil || k != "" {
		return k, err
	}
	if err := call(ctx, plainClient, "Jellyfin", "POST", j.Base+"/Auth/Keys?app=notify", jfHeader(adminToken), nil, nil); err != nil {
		return "", err
	}
	k, err := find()
	if err == nil && k == "" {
		err = errors.New("Jellyfin didn't create the key")
	}
	return k, err
}

type jfItem struct {
	ID            string `json:"Id"`
	Name          string
	Type          string
	LocationType  string
	ProviderIds   map[string]string
	IndexNumber   *int
	IndexNumberEn *int `json:"IndexNumberEnd"`
}

type Library struct{ Movie, Show map[string]string } // provider id -> Jellyfin id

func (j Jellyfin) get(ctx context.Context, path string, q url.Values, out any) error {
	if j.UserID != "" {
		q.Set("userId", j.UserID)
	}
	return call(ctx, plainClient, "Jellyfin", "GET", j.Base+path+"?"+q.Encode(), jfHeader(j.Key), nil, out)
}

func (j Jellyfin) Library(ctx context.Context) (Library, error) {
	var r struct{ Items []jfItem }
	err := j.get(ctx, "/Items", url.Values{"recursive": {"true"}, "includeItemTypes": {"Movie,Series"}, "fields": {"ProviderIds"},
		"enableImages": {"false"}, "enableUserData": {"false"}, "enableTotalRecordCount": {"false"}}, &r)
	l := Library{map[string]string{}, map[string]string{}}
	for _, i := range r.Items {
		if i.LocationType == "Virtual" {
			continue
		}
		m := l.Movie
		if i.Type == "Series" {
			m = l.Show
		}
		for k, v := range i.ProviderIds {
			if k = strings.ToLower(k); v != "" && (k == "tmdb" || k == "tvdb" || k == "imdb") {
				m[k+":"+v] = i.ID
			}
		}
	}
	return l, err
}

// Season returns the season's Jellyfin id and how many episodes can be played.
func (j Jellyfin) Season(ctx context.Context, series string, season int) (id string, episodes int, err error) {
	q := url.Values{"enableImages": {"false"}, "enableUserData": {"false"}}
	var s struct{ Items []jfItem }
	if err = j.get(ctx, "/Shows/"+series+"/Seasons", q, &s); err != nil {
		return
	}
	for _, i := range s.Items {
		if i.IndexNumber != nil && *i.IndexNumber == season {
			id = i.ID
		}
	}
	if id == "" {
		return
	}
	var e struct{ Items []jfItem }
	q = url.Values{"season": {fmt.Sprint(season)}, "enableImages": {"false"}, "enableUserData": {"false"}}
	if err = j.get(ctx, "/Shows/"+series+"/Episodes", q, &e); err != nil {
		return
	}
	for _, i := range e.Items {
		if i.LocationType == "Virtual" {
			continue
		}
		episodes++
		if i.IndexNumber != nil && i.IndexNumberEn != nil && *i.IndexNumberEn > *i.IndexNumber {
			episodes += *i.IndexNumberEn - *i.IndexNumber // one file holding several episodes
		}
	}
	return
}

type jfUser struct {
	ID     string `json:"Id"`
	Name   string
	Policy struct{ IsDisabled, IsAdministrator bool }
}

func (j Jellyfin) Users(ctx context.Context) (u []jfUser, err error) {
	err = call(ctx, plainClient, "Jellyfin", "GET", j.Base+"/Users", jfHeader(j.Key), nil, &u)
	return
}

// ---- Seerr ----

type Seerr struct{ Base, Key string }

func (s Seerr) get(ctx context.Context, path string, out any) error {
	return call(ctx, plainClient, "Seerr", "GET", s.Base+"/api/v1"+path, map[string]string{"X-Api-Key": s.Key}, nil, out)
}

type arrSettings struct {
	Hostname  string
	Port      int
	APIKey    string `json:"apiKey"`
	UseSsl    bool   `json:"useSsl"`
	BaseURL   string `json:"baseUrl"`
	IsDefault bool   `json:"isDefault"`
}

func (a arrSettings) URL() string {
	p := "http"
	if a.UseSsl {
		p = "https"
	}
	return trimURL(fmt.Sprintf("%s://%s:%d/%s", p, a.Hostname, a.Port, strings.Trim(a.BaseURL, "/")))
}

// Fetch signs in to Seerr once with the admin's Jellyfin login and reads the keys Seerr already has.
func (s Seerr) Fetch(ctx context.Context, user, pass string) (key string, sonarr, radarr arrSettings, err error) {
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Timeout: 25 * time.Second, Jar: jar}
	if err = call(ctx, c, "Seerr", "POST", s.Base+"/api/v1/auth/jellyfin", nil, map[string]string{"username": user, "password": pass}, nil); err != nil {
		return
	}
	defer call(ctx, c, "Seerr", "POST", s.Base+"/api/v1/auth/logout", nil, nil, nil)
	var m struct {
		APIKey string `json:"apiKey"`
	}
	if err = call(ctx, c, "Seerr", "GET", s.Base+"/api/v1/settings/main", nil, nil, &m); err != nil {
		return
	}
	if key = m.APIKey; key == "" {
		err = errors.New("Seerr didn't give this account its key")
		return
	}
	pick := func(kind string) (arrSettings, error) {
		var l []arrSettings
		if err := call(ctx, c, "Seerr", "GET", s.Base+"/api/v1/settings/"+kind, nil, nil, &l); err != nil {
			return arrSettings{}, err
		}
		for _, a := range l {
			if a.IsDefault {
				return a, nil
			}
		}
		if len(l) > 0 {
			return l[0], nil
		}
		return arrSettings{}, fmt.Errorf("Seerr has no %s set up", kind)
	}
	if sonarr, err = pick("sonarr"); err == nil {
		radarr, err = pick("radarr")
	}
	return
}

type seerrUser struct {
	ID               int64
	DisplayName      string `json:"displayName"`
	JellyfinUsername string `json:"jellyfinUsername"`
	JellyfinUserID   string `json:"jellyfinUserId"`
	Email            string
	RequestCount     int `json:"requestCount"`
	Permissions      int
}

func (u seerrUser) Name() string {
	if u.JellyfinUsername != "" {
		return u.JellyfinUsername
	}
	return u.DisplayName
}

type seerrMedia struct {
	ID        int64
	TmdbID    int64 `json:"tmdbId"`
	TvdbID    int64 `json:"tvdbId"`
	MediaType string
	Status    int
	Seasons   []seerrSeason
}

type seerrSeason struct {
	SeasonNumber int `json:"seasonNumber"`
	Status       int
}

type seerrRequest struct {
	ID          int64
	Status      int
	Type        string
	Is4k        bool `json:"is4k"`
	CreatedAt   time.Time
	Media       seerrMedia
	Seasons     []seerrSeason
	RequestedBy seerrUser `json:"requestedBy"`
}

type seerrPage[T any] struct {
	PageInfo struct{ Results int }
	Results  []T
}

func seerrAll[T any](ctx context.Context, s Seerr, path string, id func(T) int64) (map[int64]T, error) {
	all := map[int64]T{}
	for skip := 0; ; {
		var p seerrPage[T]
		if err := s.get(ctx, fmt.Sprintf("%stake=100&skip=%d", path, skip), &p); err != nil {
			return nil, err
		}
		for _, r := range p.Results {
			all[id(r)] = r
		}
		skip += len(p.Results)
		if len(p.Results) == 0 || skip >= p.PageInfo.Results {
			if len(all) < p.PageInfo.Results {
				return nil, errors.New("Seerr's list came back incomplete")
			}
			return all, nil
		}
	}
}

func (s Seerr) Requests(ctx context.Context) (map[int64]seerrRequest, error) {
	return seerrAll(ctx, s, "/request?filter=all&sort=added&", func(r seerrRequest) int64 { return r.ID })
}

// Request has the per-season status that the list leaves out.
func (s Seerr) Request(ctx context.Context, id int64) (r seerrRequest, err error) {
	err = s.get(ctx, fmt.Sprintf("/request/%d", id), &r)
	return
}

func (s Seerr) Users(ctx context.Context) (map[int64]seerrUser, error) {
	return seerrAll(ctx, s, "/user?", func(u seerrUser) int64 { return u.ID })
}

func (s Seerr) Title(ctx context.Context, kind string, tmdb int64) (string, error) {
	var t struct{ Title, Name string }
	path := "/tv/"
	if kind == "movie" {
		path = "/movie/"
	}
	err := s.get(ctx, fmt.Sprint(path, tmdb), &t)
	if t.Title == "" {
		t.Title = t.Name
	}
	return t.Title, err
}

// ---- Sonarr and Radarr ----

type Arr struct{ Name, Base, Key string }

func (a Arr) get(ctx context.Context, path string, out any) error {
	return call(ctx, plainClient, a.Name, "GET", a.Base+"/api/v3"+path, map[string]string{"X-Api-Key": a.Key}, nil, out)
}

type sonarrSeries struct {
	ID      int64
	Title   string
	TmdbID  int64  `json:"tmdbId"`
	ImdbID  string `json:"imdbId"`
	Seasons []struct {
		SeasonNumber int `json:"seasonNumber"`
	}
}

type sonarrEpisode struct {
	SeasonNumber int        `json:"seasonNumber"`
	HasFile      bool       `json:"hasFile"`
	AirDateUtc   *time.Time `json:"airDateUtc"`
}

func (a Arr) Series(ctx context.Context, tvdb int64) (*sonarrSeries, []sonarrEpisode, error) {
	var l []sonarrSeries
	if err := a.get(ctx, fmt.Sprint("/series?tvdbId=", tvdb), &l); err != nil || len(l) == 0 {
		return nil, nil, err
	}
	var e []sonarrEpisode
	err := a.get(ctx, fmt.Sprint("/episode?seriesId=", l[0].ID), &e)
	return &l[0], e, err
}

type radarrMovie struct {
	Title       string
	HasFile     bool `json:"hasFile"`
	Monitored   bool
	IsAvailable bool `json:"isAvailable"`
	Status      string
}

func (a Arr) Movie(ctx context.Context, tmdb int64) (*radarrMovie, error) {
	var l []radarrMovie
	if err := a.get(ctx, fmt.Sprint("/movie?tmdbId=", tmdb), &l); err != nil || len(l) == 0 {
		return nil, err
	}
	return &l[0], nil
}

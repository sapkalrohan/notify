package main

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Seerr's numbers.
const (
	reqPending   = 1
	reqApproved  = 2
	reqDeclined  = 3
	reqFailed    = 4
	reqCompleted = 5

	mediaAvailable = 5
	mediaDeleted   = 7
)

// Item states. Only "open" is ever looked at again.
const (
	stOpen     = "open"
	stDone     = "done"     // announced
	stBaseline = "baseline" // was already there when the app started
	stDeleted  = "deleted"
	stDeclined = "declined"
	stGone     = "gone" // the request was removed from Seerr
)

// Facts is everything known about one item right now.
type Facts struct {
	ReqStatus   int
	MediaStatus int // the season's own status for shows, 0 if unknown
	InArr       bool
	// movies
	MovieHasFile   bool
	MovieMonitored bool
	MovieReleased  bool
	MovieStatus    string
	// seasons, from Sonarr
	Total, Aired, Have int
	// what can really be played
	JellyfinID       string
	JellyfinEpisodes int
}

// settleTime is how long Jellyfin may show fewer episodes than Sonarr before we stop waiting for it.
// Now and then the two number a season differently and would never agree.
const settleTime = 2 * time.Hour

// judge decides what an open item is now. It never says "done" because Seerr says so: the title has to be
// playable in Jellyfin. Seerr also marks a request completed when the title was deleted.
func judge(it Item, f Facts, waitFull bool, t time.Time) Item {
	it.JellyfinID = f.JellyfinID
	if it.Kind == "season" {
		it.Have, it.Aired, it.Total = f.Have, f.Aired, f.Total
		if f.JellyfinEpisodes < it.Have {
			it.Have = f.JellyfinEpisodes
		}
		if !f.InArr {
			it.Have = f.JellyfinEpisodes
		}
	}
	switch {
	case f.ReqStatus == reqDeclined:
		it.State, it.Reason = stDeclined, "Declined in Seerr"
		return it
	case f.MediaStatus == mediaDeleted && f.ReqStatus == reqCompleted:
		it.State, it.Reason = stDeleted, "Deleted"
		return it
	case f.MediaStatus == mediaDeleted:
		it.Reason = "Deleted before it was finished. Approve it again in Seerr."
		return it
	}
	if it.Kind == "movie" {
		return judgeMovie(it, f)
	}
	return judgeSeason(it, f, waitFull, t)
}

func judgeMovie(it Item, f Facts) Item {
	switch {
	case f.JellyfinID != "":
		it.State, it.Reason = stDone, ""
	case f.ReqStatus == reqPending:
		it.Reason = "Waiting for your approval in Seerr"
	case f.ReqStatus == reqFailed:
		it.Reason = "Seerr couldn't pass it to Radarr. Retry it in Seerr."
	case !f.InArr:
		it.Reason = "Lost: approved in Seerr but not in Radarr. Approve it again in Seerr."
	case f.MovieHasFile:
		it.Reason = "Downloaded, waiting for Jellyfin to pick it up"
	case !f.MovieReleased:
		it.Reason = "Not released yet"
	case !f.MovieMonitored:
		it.Reason = "Radarr isn't looking for it (not monitored)"
	default:
		it.Reason = "Released, but not found yet"
	}
	return it
}

func judgeSeason(it Item, f Facts, waitFull bool, t time.Time) Item {
	complete := f.InArr && f.Aired > 0 && f.Have >= f.Aired
	if waitFull {
		complete = f.InArr && f.Total > 0 && f.Have >= f.Total
	}
	if !complete {
		it.CompleteSince = 0
	} else if it.CompleteSince == 0 {
		it.CompleteSince = t.Unix()
	}
	switch {
	case complete && f.JellyfinEpisodes > 0 &&
		(f.JellyfinEpisodes >= f.Have || t.Sub(time.Unix(it.CompleteSince, 0)) >= settleTime):
		it.State, it.Reason, it.Have = stDone, "", f.Have
	case f.JellyfinEpisodes > 0 && f.MediaStatus == mediaAvailable && (!f.InArr || f.ReqStatus == reqCompleted):
		// Sonarr doesn't know the season, or lists more episodes than Seerr does. Seerr counted them
		// and they can be played.
		it.State, it.Reason = stDone, ""
		if it.Total == 0 {
			it.Total, it.Aired = it.Have, it.Have
		}
	case complete:
		it.Reason = "Downloaded, waiting for Jellyfin to pick it up"
	case f.ReqStatus == reqPending:
		it.Reason = "Waiting for your approval in Seerr"
	case f.ReqStatus == reqFailed:
		it.Reason = "Seerr couldn't pass it to Sonarr. Retry it in Seerr."
	case !f.InArr:
		it.Reason = "Lost: approved in Seerr but not in Sonarr. Approve it again in Seerr."
	case f.Aired == 0:
		it.Reason = "Nothing has aired yet"
	case waitFull && f.Have >= f.Aired:
		it.Reason = fmt.Sprintf("%d of %d episodes still to air", f.Total-f.Aired, f.Total)
	default:
		it.Reason = fmt.Sprintf("%d of %d aired episodes missing", f.Aired-f.Have, f.Aired)
	}
	return it
}

// Announcement is one message's worth of news for one person.
type Announcement struct {
	Items []Item
	Rest  []Item // other requested seasons of the show that are still open
}

// group takes one person's news and puts seasons of the same show that finished together into one message. A season that is still
// airing gets its own message, because its text is different.
func group(done []Item, open []Item) []Announcement {
	key := func(i Item) string {
		k := fmt.Sprintf("%s/%d", i.Kind, i.TMDB)
		if i.Kind == "season" && i.Total > i.Aired {
			k += fmt.Sprintf("/airing%d", i.Season)
		}
		return k
	}
	idx := map[string]int{}
	var out []Announcement
	for _, i := range done {
		k := key(i)
		n, ok := idx[k]
		if !ok {
			n = len(out)
			idx[k] = n
			out = append(out, Announcement{})
		}
		out[n].Items = append(out[n].Items, i)
	}
	for n := range out {
		a := &out[n]
		sort.Slice(a.Items, func(x, y int) bool { return a.Items[x].Season < a.Items[y].Season })
		for _, o := range open {
			if o.Kind == "season" && a.Items[0].Kind == "season" && o.TMDB == a.Items[0].TMDB && o.Season > 0 {
				a.Rest = append(a.Rest, o)
			}
		}
		sort.Slice(a.Rest, func(x, y int) bool { return a.Rest[x].Season < a.Rest[y].Season })
	}
	return out
}

func seasonList(items []Item) string {
	var specials bool
	var n []string
	seen := map[int]bool{}
	for _, i := range items {
		if seen[i.Season] {
			continue
		}
		seen[i.Season] = true
		if i.Season == 0 {
			specials = true
			continue
		}
		n = append(n, fmt.Sprint(i.Season))
	}
	s := ""
	if len(n) == 1 {
		s = "season " + n[0]
	} else if len(n) > 1 {
		s = "seasons " + joinAnd(n)
	}
	if specials {
		if s == "" {
			return "specials"
		}
		return s + " and the specials"
	}
	return s
}

func joinAnd(s []string) string {
	if len(s) < 2 {
		return strings.Join(s, "")
	}
	return strings.Join(s[:len(s)-1], ", ") + " and " + s[len(s)-1]
}

// Default message texts. {words} are filled in; everything else is sent as written.
var defaultTexts = map[string]string{
	"text_movie":  "{title} is ready to watch on Sapkalflix.\n{link}",
	"text_season": "{title} {seasons} {is} ready ({have} {episodes}).{more}\n{link}",
	"text_airing": "{title} {seasons}: {have} of {total} episodes {is} ready. New ones are added as they air.{more}\n{link}",
	"text_manual": "{show}: {have} of {total} episodes available\n{link}",
	"text_hello":  "Hi, it's Rohan. Sapkalflix will message you from this number when something you requested is ready to watch. Please reply Hi and save this number, so the links in the messages work.",
	"text_vote":   "Do you still want {what}? {why}\nPlease answer by {date}. No answer means {it} can go.\n{link}",
	"text_first":  "From Rohan's Sapkalflix. Reply STOP to turn these off.",
}

var textWords = map[string][]string{
	"text_movie":  {"title", "link"},
	"text_season": {"title", "seasons", "is", "have", "episodes", "more", "link"},
	"text_airing": {"title", "seasons", "is", "have", "total", "episodes", "more", "link"},
	"text_manual": {"show", "title", "have", "total", "link"},
	"text_hello":  {},
	"text_vote":   {"what", "why", "date", "it", "link"},
	"text_first":  {},
}

func fill(text string, words map[string]string) string {
	pairs := make([]string, 0, len(words)*2)
	for k, v := range words {
		pairs = append(pairs, "{"+k+"}", v)
	}
	return strings.TrimSpace(strings.NewReplacer(pairs...).Replace(text))
}

// checkText makes sure an edited text still works: no unknown {words}, and the link is still there.
func checkText(key, text string) error {
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("the text can't be empty")
	}
	allowed := map[string]bool{}
	needsLink := false
	for _, w := range textWords[key] {
		allowed[w] = true
		needsLink = needsLink || w == "link"
	}
	rest := text
	for {
		a := strings.IndexByte(rest, '{')
		if a < 0 {
			break
		}
		b := strings.IndexByte(rest[a:], '}')
		if b < 0 {
			return fmt.Errorf("there is a { without a }")
		}
		if w := rest[a+1 : a+b]; !allowed[w] {
			return fmt.Errorf("{%s} isn't something this message can fill in", w)
		}
		rest = rest[a+b+1:]
	}
	if needsLink && !strings.Contains(text, "{link}") {
		return fmt.Errorf("keep {link} in the text, or people can't open it")
	}
	return nil
}

func announceText(texts func(string) string, a Announcement, link string) (subject, body string) {
	first := a.Items[0]
	if first.Kind == "movie" {
		return first.Title + " is ready", fill(texts("text_movie"), map[string]string{"title": first.Title, "link": link})
	}
	have, total, airing := 0, 0, false
	for _, i := range a.Items {
		have += i.Have
		total += i.Total
		airing = airing || i.Total > i.Aired
	}
	is, eps := "are", "episodes"
	if len(a.Items) == 1 && first.Season > 0 {
		is = "is"
	}
	if have == 1 {
		eps = "episode"
	}
	more := ""
	if len(a.Rest) > 0 {
		s := seasonList(a.Rest)
		verb := "is"
		if len(a.Rest) > 1 {
			verb = "are"
		}
		more = " " + strings.ToUpper(s[:1]) + s[1:] + " " + verb + " still coming."
	}
	key := "text_season"
	if airing {
		key, is = "text_airing", "are"
		if have == 1 {
			is = "is"
		}
	}
	seasons := seasonList(a.Items)
	return first.Title + " " + seasons + " " + map[bool]string{true: "is", false: "are"}[len(a.Items) == 1 && first.Season > 0] + " ready",
		fill(texts(key), map[string]string{"title": first.Title, "seasons": seasons, "is": is, "have": fmt.Sprint(have),
			"total": fmt.Sprint(total), "episodes": eps, "more": more, "link": link})
}

// showName adds the season only when the show has more than one.
func showName(i Item) string {
	if i.Kind == "movie" || (i.SeasonsInShow <= 1 && i.Season == 1) {
		return i.Title
	}
	if i.Season == 0 {
		return i.Title + " specials"
	}
	return fmt.Sprintf("%s season %d", i.Title, i.Season)
}

func manualText(texts func(string) string, i Item, link string) string {
	return fill(texts("text_manual"), map[string]string{"show": showName(i), "title": i.Title,
		"have": fmt.Sprint(i.Have), "total": fmt.Sprint(max(i.Total, i.Have)), "link": link})
}

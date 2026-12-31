# notify

Tells people on WhatsApp (with email as a backup) when what they requested on Seerr can be watched in Jellyfin, and asks them
before something is deleted from the library.

One Go program, one container, one SQLite file. It uses about 40 MB of memory. Everything is set up in its own admin panel.

- **"It's ready" messages** to whoever requested a movie or a season, and to anybody else you pick, with a link that opens it in Jellyfin.
- **Delete votes:** "Do you still want St. Vincent? You watched it on 12 Apr 2026." People answer in a WhatsApp poll or on a private page.
- **Vote pages** where everybody can see running votes and start one, without a new account: they are signed in through Jellyfin.
- **Careful deleting** through Radarr, Sonarr and qBittorrent, only by hand, off until you switch it on.

> **WhatsApp is linked unofficially** with [whatsmeow](https://github.com/tulir/whatsmeow), the way WhatsApp Web is. WhatsApp could block
> the number, so use a spare one, and only write to people who know you. This project has nothing to do with WhatsApp or Meta.

It was made for one home server. The name on the pages and in the messages ("Sapkalflix") is written in the code and in `web/`.

## What it looks like
These are the app's real pages, filled with invented movies, people and numbers. Each slideshow moves on by itself. Open the list below it to see every
screen on its own.

### The admin panel
![Slideshow of the admin panel: requests, telling people about a movie, delete votes, messages, people and setup](docs/panel.gif)

<details>
<summary><b>All 20 screens of the panel</b></summary>

<table>
<tr>
<td width="50%" valign="top"><b>Requests</b><br>What people asked for on Seerr, what is still missing and why.<br><br><a href="docs/panel/requests.png"><img src="docs/panel/requests.png" alt="Requests"></a></td>
<td width="50%" valign="top"><b>Notify now</b><br>Tell everybody that part of a season is there already.<br><br><a href="docs/panel/notify.png"><img src="docs/panel/notify.png" alt="Notify now"></a></td>
</tr>
<tr>
<td width="50%" valign="top"><b>Tell people about a movie</b><br>Everything in Radarr, also what nobody requested or what isn't here yet.<br><br><a href="docs/panel/movies.png"><img src="docs/panel/movies.png" alt="Tell people about a movie"></a></td>
<td width="50%" valign="top"><b>Pick who hears about it</b><br>One line per WhatsApp number, with who requested or watched it.<br><br><a href="docs/panel/tell.png"><img src="docs/panel/tell.png" alt="Pick who hears about it"></a></td>
</tr>
<tr>
<td width="50%" valign="top"><b>Tell them when it's here</b><br>The message waits for the movie, then goes out by itself.<br><br><a href="docs/panel/later.png"><img src="docs/panel/later.png" alt="Tell them when it's here"></a></td>
<td width="50%" valign="top"><b>Delete votes</b><br>Ask before something is deleted. Nothing goes by itself.<br><br><a href="docs/panel/votes.png"><img src="docs/panel/votes.png" alt="Delete votes"></a></td>
</tr>
<tr>
<td width="50%" valign="top"><b>Start a vote</b><br>The biggest or longest unwatched titles first.<br><br><a href="docs/panel/pick.png"><img src="docs/panel/pick.png" alt="Start a vote"></a></td>
<td width="50%" valign="top"><b>Find a title</b><br>What you ticked stays ticked while you search.<br><br><a href="docs/panel/search.png"><img src="docs/panel/search.png" alt="Find a title"></a></td>
</tr>
<tr>
<td width="50%" valign="top"><b>Who to ask</b><br>Whoever requested or watched it is suggested.<br><br><a href="docs/panel/ask.png"><img src="docs/panel/ask.png" alt="Who to ask"></a></td>
<td width="50%" valign="top"><b>A running vote</b><br>Who wants to keep what, and who hasn't answered.<br><br><a href="docs/panel/vote.png"><img src="docs/panel/vote.png" alt="A running vote"></a></td>
</tr>
<tr>
<td width="50%" valign="top"><b>Send a reminder</b><br>To single numbers, also to those who answered.<br><br><a href="docs/panel/remind.png"><img src="docs/panel/remind.png" alt="Send a reminder"></a></td>
<td width="50%" valign="top"><b>Ask more people</b><br>Bring somebody else into a running vote.<br><br><a href="docs/panel/askmore.png"><img src="docs/panel/askmore.png" alt="Ask more people"></a></td>
</tr>
<tr>
<td width="50%" valign="top"><b>The result</b><br>One Keep saves a title. You decide about the rest.<br><br><a href="docs/panel/over.png"><img src="docs/panel/over.png" alt="The result"></a></td>
<td width="50%" valign="top"><b>See what deleting would do</b><br>Library, torrents and the space it really frees.<br><br><a href="docs/panel/delete.png"><img src="docs/panel/delete.png" alt="See what deleting would do"></a></td>
</tr>
<tr>
<td width="50%" valign="top"><b>Messages</b><br>Everything that went out, and whether it arrived.<br><br><a href="docs/panel/messages.png"><img src="docs/panel/messages.png" alt="Messages"></a></td>
<td width="50%" valign="top"><b>People</b><br>Filled from Jellyfin and Seerr. You add the numbers.<br><br><a href="docs/panel/people.png"><img src="docs/panel/people.png" alt="People"></a></td>
</tr>
<tr>
<td width="50%" valign="top"><b>Setup</b><br>Apps, WhatsApp and email, all in the panel.<br><br><a href="docs/panel/setup.png"><img src="docs/panel/setup.png" alt="Setup"></a></td>
<td width="50%" valign="top"><b>Options</b><br>How votes work, and the switch for real deleting.<br><br><a href="docs/panel/options.png"><img src="docs/panel/options.png" alt="Options"></a></td>
</tr>
<tr>
<td width="50%" valign="top"><b>Message texts</b><br>Every message can be changed.<br><br><a href="docs/panel/texts.png"><img src="docs/panel/texts.png" alt="Message texts"></a></td>
<td width="50%" valign="top"><b>Sign in</b><br>Only the admin, with the Jellyfin login.<br><br><a href="docs/panel/login.png"><img src="docs/panel/login.png" alt="Sign in"></a></td>
</tr>
</table>

</details>

### The vote pages for everybody
![Slideshow of the vote pages on a phone: running votes, the link in the message, starting a vote and the result](docs/votes.gif)

<details>
<summary><b>All 8 vote pages</b></summary>

<table>
<tr>
<td width="25%" valign="top"><b>All running votes</b><br>Everybody sees them, and anybody can say Keep. Nobody sees names, only numbers.<br><br><a href="docs/votes/home.png"><img src="docs/votes/home.png" alt="All running votes"></a></td>
<td width="25%" valign="top"><b>The link in the message</b><br>Each WhatsApp number gets a private page, only about what that person requested or watched.<br><br><a href="docs/votes/link.png"><img src="docs/votes/link.png" alt="The link in the message"></a></td>
<td width="25%" valign="top"><b>One tap is enough</b><br>The answer is saved at once and can be changed until the vote ends.<br><br><a href="docs/votes/answered.png"><img src="docs/votes/answered.png" alt="One tap is enough"></a></td>
<td width="25%" valign="top"><b>Start a vote</b><br>Your own requests come first. A hint shows if others watched a title recently.<br><br><a href="docs/votes/pick.png"><img src="docs/votes/pick.png" alt="Start a vote"></a></td>
</tr>
<tr>
<td width="25%" valign="top"><b>Before it goes out</b><br>Who will be asked, until when, and what happens at the end.<br><br><a href="docs/votes/check.png"><img src="docs/votes/check.png" alt="Before it goes out"></a></td>
<td width="25%" valign="top"><b>The result</b><br>The same link shows how the vote ended.<br><br><a href="docs/votes/over.png"><img src="docs/votes/over.png" alt="The result"></a></td>
<td width="25%" valign="top"><b>Earlier results</b><br>All finished votes in one list.<br><br><a href="docs/votes/results.png"><img src="docs/votes/results.png" alt="Earlier results"></a></td>
<td width="25%" valign="top"><b>Sign in</b><br>With the Jellyfin account. People who come from Jellyfin's menu are signed in already.<br><br><a href="docs/votes/login.png"><img src="docs/votes/login.png" alt="Sign in"></a></td>
</tr>
</table>

</details>

## Running it
You need Docker, Jellyfin, Seerr, Sonarr and Radarr, and something in front that serves HTTPS. qBittorrent is needed for deleting.

```
mkdir -p out data sweep
docker run --rm -v "$PWD":/src:ro -v "$PWD/out":/out -w /src -e CGO_ENABLED=0 golang:1.27-alpine \
  sh -c "go vet ./... && go test ./... && go build -trimpath -ldflags='-s -w' -o /out/notify ."
docker build -t notify -f Dockerfile out
sudo chown 10002:10002 data && sudo chown 1000:10002 sweep && sudo chmod 750 sweep
cp compose.example.yaml compose.yaml      # then fill in your addresses and folders
docker compose up -d
```
Then open the panel. It starts in **test mode**: every message goes to you, marked with who would have got it.

| Setting | What it is |
|---|---|
| `ADMIN_USER` | the Jellyfin user who may open the panel |
| `PANEL_URL` | address of the panel, port 5261. **Put a second login in front of it** (for example Cloudflare Access) |
| `VOTE_URL` | address of the vote pages, port 5262 |
| `PUBLIC_URL` | address for title links, `/t/<code>` on port 5262. It can be Jellyfin's own address with a path rule |
| `WATCH_URL` | address of Jellyfin as people open it |
| `JELLYFIN_URL`, `SEERR_URL`, `SONARR_URL`, `RADARR_URL`, `QBIT_URL` | the apps as this container sees them. Default: their usual names and ports |
| `CHECK_EVERY` | how often to look for something new. Default `5m` |

For the sign-in through Jellyfin, `/votes` on Jellyfin's address has to reach port 5262 too. Without it people sign in with their name and password.

## How it decides
Every 5 minutes it reads all requests from Seerr and looks at what is really there.

- **Movie:** ready when it is in Jellyfin.
- **Season:** each requested season counts by itself. Ready when every episode aired so far is in Sonarr and in Jellyfin.
  "Wait for the full season" in Setup changes that.
- **Who hears about it:** the person who requested it, and for a show everyone who ever requested any season of it. "Remove" on the
  request's page takes someone off that show; "Add" puts anybody on a title. Each person gets one message, also when several requests finish together.
- **Seerr's own request status is not trusted.** It can say "completed" when a title is *deleted*, and leave finished ones "open".
- **Deleting never sends anything**, and cancels a message that hasn't gone out yet. A new request for the same title counts as new.
- **Once per request.** The message and "this was announced" are saved in one step.
- **More than 5 at once wait** under Messages until they are approved.
- **If any app can't be read, nothing is decided** until the next check.
- The first check only takes stock. Whatever was already there is never announced.

## Telling people by hand
- **A movie** (`tell.go`): Requests → "Tell people about a movie" lists the movies in Radarr, newest first. Nobody needs to have requested it. Pick one, tick who
  should hear about it, change the text if you like, send. It is one line per number, nothing is ticked by itself, and each line says whether that person
  requested it, watched it or already got a message about it. Nothing changes in Seerr or Radarr, and nobody becomes a requester. For movies only.
- **A movie that isn't here yet** (`later.go`): the same page, "Tell people when it's here". Who you ticked is saved together with the text, and the first check that
  finds the movie in Jellyfin sends it, once. Until then you can change or cancel it under "Waiting for the movie". Whoever requested the movie gets a message anyway,
  and nobody hears twice, also not somebody who requests it later.
- **"Notify now"** on an open request: for a season that is only partly there. It goes to everyone on that request's page.

## How messages go out
- WhatsApp goes to every active number of a person. If it fails for 30 minutes, the same message goes by email.
- A message that was being sent when the app stopped is not repeated. The panel asks.
- STOP and START replies switch a number off and on. Nothing else people write is stored, logged or answered.
- Numbers added in the panel need no verification.
- "Say hello" sends a short note from the spare number to that one number. It never falls back to email.

## Delete votes
Votes → Start a vote: tick movies or single seasons (there is a search box), choose who to ask, send. Whoever requested or watched it is suggested, with one
line per WhatsApp number, so you can ask only one of somebody's numbers. The others can still be asked later with "Ask more people".

- **One vote per WhatsApp number**, or per person who only has email. Answering again replaces the earlier answer. Opening the link is not an answer.
- **One Keep saves a title** for 60 days. No answer after 7 days counts as "can go", but only if the message arrived. Otherwise the title
  is marked "you decide". All three numbers and the rule are in Setup → Options.
- **Nothing is deleted by itself.** After a vote you see exactly what deleting would do, and only then a Delete button.
- **Real deleting is off until you switch it on** in Setup → Deleting. A test vote (test mode on) can never delete.
- Just before deleting, everything is looked up again. It refuses if someone watched or requested the title since the vote started, if its
  files can't be seen (drive not open), or if anything differs from the page you confirmed.
- **Order:** torrents with their files first, then ticked second copies, then Radarr (movie and files) or Sonarr (stop looking for the season, then its files). If a later
  step fails, the title is still in the library and can be tried again.
- **Which torrent belongs to a title** is decided by exact file size. A torrent that also
  holds other library titles always stays. One that holds big files from outside the library stays unless you tick it.
- **"Wouldn't be freed":** the file has a second name in the torrents folder that no torrent knows about.
  Before a delete there is a checkbox per title to remove that copy too. It is never ticked by itself.
- **The helper (`sweeper`)** removes those copies. It is a second container of the same image, without a network, and the only part with write
  access to `/data/torrents`. The web app asks it over a socket file. It checks right before removing that the file is
  the very same one (same inode) as a file still in the library, so it can't remove the last copy of anything. To find a copy it looks only in
  files and folders of `/data/torrents` that qBittorrent doesn't list, likely names first, at most 4,000 files.

## Vote pages for everybody
People start delete votes and answer running ones there. The panel stays only for the admin.
- **Getting in:** `/votes` on Jellyfin's address, for example from a link in Jellyfin's menu (`menuLinks` in its `config.json`). That page is this app, on Jellyfin's address, so its script can read the
  sign-in the browser already has (`localStorage`, `jellyfin_credentials`). The app asks Jellyfin once who that is, doesn't store it, and passes
  the person on with a code that works once, for a minute. No sign-in there: name and password, once per device (180 days).
- **Only the token is sent to Jellyfin** (`Jellyfin.Who`). With an app or device name in the header, Jellyfin renames the person's own device.
- **Only with https:** whoever comes without it is sent to the same address with https before they see a page, and browsers remember that for `VOTE_URL` (HSTS).
  The server in front has to say how somebody came: `X-Forwarded-Proto`, or Cloudflare's `Cf-Visitor`.
- **Wrong passwords** (`tries.go`): within 15 minutes 6 per name, 12 per address (an IPv6 network counts as one) and 60 for everybody together. The panel
  allows 4. A try counts before Jellyfin is asked and is taken back if the password was right, so many at once don't get past the limit.
- **Separate from the panel:** own cookie, own table (`visitors`). Neither sign-in opens the other side, and nothing public can delete.
- **What somebody requested comes first** on every page, then what they were asked about, then the rest. Titles that can't be picked are folded away at the end.
- **No names, anywhere.** A title says "2 others watched it recently" (90 days; any play counts, however short), a result says "1 keep, 2 can go".
  The link in a message shows the same result once the vote is over.
- **Everybody is only asked about what they requested or watched themselves,** and the message says why: "Do you still want St. Vincent? You watched it on
  12 Apr 2026." The link is the last line. Several titles become a list (10 at most, then "and 2 more"). The link page, "x of y answered" and "can go" follow the same rule (`about()` in
  `votes.go`). Two exceptions get everything: the admin, and people ticked by hand in the panel who did neither. `{why}` in the text is that reason or list.
- **Remind** (`remind.go`, on a running vote in the panel, only by hand): a page with one line per number, also those that already answered. Nothing is ticked by
  itself and there is no limit, only a minute's guard against double clicks. Without an answer they get the question again, only about the titles still open. With
  an answer they hear what they said and can answer again; that new poll replaces the old answer. Always the same ballot, so still one vote. Never to somebody who
  said STOP, and not in test mode.
- **Ask more people** (same page): puts a running vote to numbers that weren't asked, for example when only the admin requested the title. Also one line per
  number; two numbers of one person are two votes. Who requested or watched nothing in it gets the question without a reason, and their silence doesn't hold
  anything up. Who answered on the vote pages has a say with all their numbers, so they are on the Remind page instead.
- **WhatsApp polls** (`polls.go`, off until switched on in Setup → Options): right after the message comes a poll for the same ballot, so a number still has one
  vote and the latest answer counts. One title: "Keep it" or "It can go". Several: tick what should stay, the rest can go. A Keep given on the link page stays
  unless they tick "None". More than 11 titles: only the link, because WhatsApp allows 12 choices. If a poll can't be sent, nothing else happens: the link is
  there. Answers are encrypted with a key per poll (table `polls`); the same key is used when sending again. Try it: Setup → WhatsApp → Send test poll, or
  `docker compose exec notify /notify test-poll`. It only goes to the admin.
- **Who is asked:** everyone who requested or watched the title, and the admin, who also hears who started it. Starting counts as "can go". If the starter's
  account has several numbers, those get the question too, because somebody may be sharing it. If there is nobody to ask, the vote starts all the same:
  everybody sees it on the page.
- **Anyone may say Keep** on a running vote, also without being asked, but not "can go". An answer there counts for all of that person's numbers.
- **Limits:** 10 running votes per person, 5 titles in each, no limit per day, nothing that is in a vote, kept, or already voted on and still here.
  Not in test mode. Switches: Setup → Options (everybody, or "wait for my OK") and People ("Can't start votes").

## Code
| File | Part |
|---|---|
| `rules.go` | when something is ready, and the message texts |
| `watcher.go` | reads the apps and applies the rules |
| `tell.go` | telling anybody about a movie by hand |
| `later.go` | the messages that wait until a movie is here |
| `outbox.go` | messages waiting to go out. `Sender` is all a new channel has to provide |
| `wa.go`, `mail.go` | the two senders |
| `shelf.go` | what is on disk: sizes, who requested and watched it, torrents |
| `votes.go` | starting, answering, counting and ending votes |
| `polls.go` | the WhatsApp poll that goes with a vote message |
| `remind.go` | "Remind" and "Ask more people" |
| `visitors.go` | the vote pages for everybody, and how people get in |
| `tries.go` | the limit on wrong passwords |
| `sweeper.go` | the helper that removes second copies |
| `remove.go` | everything that can delete. Every such call goes through `change()`, which refuses while deleting is off |
| `panel.go`, `panel_votes.go`, `public.go`, `web/` | the pages |
| `clients.go` | Jellyfin, Seerr, Sonarr and Radarr (qBittorrent is in `shelf.go`) |
| `store.go` | the database |
| `*_test.go` | tests against stand-in apps |

## Good to know
- **WhatsApp is linked unofficially** (library: whatsmeow, like WhatsApp Web), so WhatsApp could block the number. Open WhatsApp on the
  spare phone at least every two weeks, or the link expires.
- The saved keys and passwords are encrypted in the database, but the **WhatsApp link itself is not**. Treat `notify.db` like a password.
- There is no automatic backup. "Download contacts" in the panel saves the contacts.

## License and credits
The code in this repository is under the [MIT license](LICENSE). A built program also contains
[libsignal](https://github.com/tulir/libsignal-protocol-go) (through whatsmeow), which is under GPL-3.0. So if you pass on the finished program or
a Docker image, the GPL's rules apply to that.

The robot (`web/logo.png`, `web/favicon.png`) is from [Twemoji](https://github.com/twitter/twemoji) (`1f916.svg`), copyright 2020 Twitter, Inc and
other contributors, [CC-BY 4.0](https://creativecommons.org/licenses/by/4.0/), made into small icons.

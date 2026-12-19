# The username hover card — Architecture Design

Status: **complete** (2026-08-02) — the card, its endpoint, the per-connection
watch protocol, and the mini board extracted out of the home grid to serve both.
Verified end to end in a real browser (see *What was verified*).

Hovering any username on the site opens a small readout of that player: their
ratings, their overall record, whether they are here, and — when they are at a
board — a **live** mini board of the game they are playing, moving in step with
the real game.

## The shape of the problem

A username is the site's most repeated piece of UI. It is on a room's two
clocks and its match timeline, on the home page's roster and leaderboard, on
every row of a profile's game history, on `/staff`, and through the moderation
trails. Every one of them is already a link to `/@/<username>`, and that page is
the full answer: ratings, curves, formations, history.

What the link cannot do is answer the small question without spending a
navigation on it. A player looking at the roster and wondering "who is this,
and are they any good" leaves the page to find out, and comes back. The card is
that question answered in place.

### The card must be able to open anywhere

This is what shapes almost every decision below. The card is not a feature of
one page; it belongs to a *link*, and those links are everywhere. Three
consequences follow, and each is a constraint the rest of the design answers:

- It cannot be bound per surface, or each new surface has to remember it.
- It cannot assume the page loaded a board renderer, because most pages do not.
- It cannot open a WebSocket of its own, because every page already holds
  exactly one and that invariant is what the whole `presence` package reads.

## What the card shows *(locked 2026-08-02)*

Name and title, a status line with its presence dot, up to three rating tiles,
the lifetime win/draw/loss record, when they joined, and the live game.

Two things were considered and left out. A **recent form strip** was cut as
redundant beside the record bar at this size. A **last-played date** was cut
because it answers a different question than the one the status line asks — see
*Last seen is bounded on purpose*.

## Trigger and platform

**Every `/@/` link, through one delegated listener** *(locked)*. `lio-card.js`
binds a single `pointerover` on the document and matches
`a[href^="/@/"]`. A surface gets the card by linking a name the way the site
already links names. `data-nocard` on a link or any ancestor opts out; nothing
uses it yet, and it exists so a future surface can decline without the card
having to know about it.

**Pointer only** *(locked)*. Touch has no hover worth faking. A tap that opened
the card would either eat the navigation or flash and vanish when the tap
ended — the same trap the profile page's tapped readouts hit, which had to be
solved there with explicit pinning. Here the escape is better: the full version
of everything on the card is one tap away on the profile page the link already
points to. Touch pointers are ignored outright.

**Keyboard focus does open it**, because there it is purely additive: Tab still
moves and Enter still follows the link. Escape closes it.

## The live board

**The board is the home grid's card, not a lookalike** *(locked)*. The
home-page live-games grid already renders a game as a small board with seat
strips, ticking clocks, the blind-deploy covers, the pre-game countdown dial and
the end-of-game result overlay. That is exactly what this card needs, so the
renderer was **extracted** from `lio-tv.js` into `lio-miniboard.js` and both now
drive it. This is the second caller the extraction was deliberately deferred for.

Every class name in the extracted component is still `tv-*`. The grid's
stylesheet *is* this component's stylesheet; renaming would have made the change
a rename rather than an extraction, and the two surfaces would have been free to
drift on what a hidden rank or a finished game looks like.

The component owns its two animation loops rather than leaving them to callers —
the shared 250ms clock ticker and the dial's own rAF loop, both self-arming and
both stopping when the last board unmounts. A page holding no board (every page,
until a card opens one) pays for neither.

### Board assets are fetched on demand

`octadground.js` plus its two stylesheets is ~62KB, and only the room, home,
`/about` and `/learn` pages load them. A card can open a board on any page, so
`lio-miniboard.js` fetches them the first time one is actually needed and the
pages that already ship them never reach that path.

The URLs are content-hashed, so they cannot be spelled in the script. They are
published as three `<meta>` tags in `layout.templ`, which is what that file
already does for the build version and the session uid.

### The board is live, over the page's existing socket

**Live, not a snapshot** *(locked)*. A frozen position under a status line
saying "Playing now" is a small lie, and the interesting thing about a game in
progress is that it progresses.

The stream is a **per-connection watch** on the home hub (`proto.WatchTag`,
`home/watch.go`):

- The hub is already the right owner and needed no new plumbing. It receives
  *every* room's lifecycle events, not only the featured ones, and `h.games` is
  the full live set. The grid's featured slots are one view over that state; a
  watch is a second, per-connection view over the same state.
- The frames travel under a **tag of their own** rather than as another
  `TVPayload` field, because on the home page the grid shares this socket and
  must not mistake a watched room for a featured one.
- Inbound routing is by message tag and is global across channels
  (`www/ws/routes`), so the watch works on whatever socket the page holds — the
  room's, the home page's, or `/socket/me`. Each of the three owners hands the
  card a sender and forwards `wg` frames to it, the same pattern already used
  for the notification badge, the reconnect bar and the following count.

Rejected: **a second WebSocket per card**. It would have broken the "every page
holds exactly one socket" invariant that `presence` derives the site-wide roster
from. Rejected: **joining the room's own channel**, which would make hovering a
name register as spectating and inflate that room's watcher count — a card is a
glance, not an audience.

### Watches are keyed by (channel, uid), and self-prune

The inbound handler receives a `channel.SocketContext`, which names the channel
and the session but not the individual connection, so this is the finest
identity available without widening `channel.Handler` for one caller. Two tabs
of one session on one channel therefore share a watch. The worst that produces
is a card whose board stops updating while it is open, which the snapshot it
opened with already covers.

Cleanup cannot depend on the client saying goodbye — a page navigating away just
closes its socket. Delivery resolves the key through the channel directory, so a
dead key finds no sockets, and that is the moment it is dropped. A closed room
releases its watchers explicitly, because no later event could ever arrive for
it to prune on.

## The HTTP surface

`GET /api/card/:username` returns the whole card, **including a snapshot of the
live game**, so the card paints a complete board from one request and the socket
only has to keep it moving. The snapshot comes from the hub
(`home.LiveGameFor`), so the card's first frame and its updates are the same
struct resolved the same way and cannot disagree.

Everything a client would otherwise decide is resolved server-side — the status
line's words, the relative dates, which ratings to show. The card and the
profile page it links to must not reach different conclusions about one account.

A **closed (banned) account publishes nothing**, exactly as its profile page
does: the name resolves, and the card makes no claim about the player behind it.
An unknown name is a 404, which the client renders as nothing at all — the
username simply stays a plain link.

Rate-limited on its own budget (`middleware.CardLimiter`, 240/min/IP). It is the
one endpoint in the group a *pointer* can trigger rather than a decision, so the
budget has to cover someone reading down a roster. The client's 320ms dwell and
its 60s per-name cache are what actually keep the number small; the limiter is
there for a script, which the cache does nothing about.

### Which ratings

Selection is by games played — the card should lead with what somebody actually
plays — but the tiles are then put back in **canonical time-control order**, so
the row reads bullet-to-rapid rather than reshuffling itself as they play.

Tiles are labelled by **time control**, not speed class. Two of the four
categories are rapid, so a row of speed labels can label two tiles identically
and say nothing about either. (This was caught in visual verification, not in
design.)

### Last seen is bounded on purpose

`presence.LastSeen` answers only from the channel layer's departure stamps, so
its reach is bounded by how long those are retained. Beyond that the answer is
genuinely unknown to the process, and the card says something durable instead
("Member since March 2026").

Rejected: **deriving it from the last archived game**. That reports the last time
somebody was *playing*, which is a different claim from the last time they were
here, and presenting one as the other would be wrong on exactly the accounts
where the difference matters. No `users.last_seen` column exists, and adding one
means a write on a hot path to serve a hover.

## No board while you are already watching that game

The card leaves the board out when the reader is already on that room's page.
The game is on the screen behind the card at full size, and a thumbnail of what
you are already watching is noise.

The test is client-side and is exactly the right one: room pages and their
archives live at `/<room id>`, so the card compares its room against the first
path segment. Room ids are unique generated codes, so this cannot false-positive.

## Placement

The card is one fixed-position element reused for every name on the page,
pinned to whichever link it currently describes, re-pinned on scroll and resize.

**It is assembled invisibly and revealed once, at its final size.** The board is
most of the card's height and its renderer may not be loaded yet, so a card
revealed first and grown afterwards is placed against the wrong height. Both
failures this produced were seen in verification before they were fixed: the
card was placed below its link at its pre-board height, then grew off the bottom
of the viewport.

Placement flips above the link when below cannot hold it, and then **clamps to
the viewport on both axes**. The clamp is not redundant with the flip: a card
carrying a board is tall enough that on a short window neither side fits, and a
fixed-position element that overflows cannot be scrolled into view.

## What was verified

Driven in a real browser over CDP, two browser contexts (a player and a
stranger), against the live server with Postgres:

- The card opens from a **real** home-roster link, not a test fixture.
- Mid blind-deploy: both rank covers up, countdown dial running, the bot seat
  showing its persona and its lock state.
- **Live**: after the deploy reveal the covers cleared and the board's pieces
  changed on the stranger's card. Nothing but the watch stream could have moved
  it.
- No board while viewing that same room; no board for an idle player.
- A touch pointer opens nothing.
- Card height stable after it appears (393px → 393px), and fully inside the
  viewport at both 1280×900 and 1280×420 — the second being a window shorter
  than the card, where neither flip direction fits.
- No client console errors on any path.

## Files

| Area | File |
| --- | --- |
| Card client | `cmd/lio/static/lio-card.js` |
| Shared mini board | `cmd/lio/static/lio-miniboard.js` |
| Grid, now a consumer | `cmd/lio/static/lio-tv.js` |
| Socket bridges | `lio.js`, `lio-tv.js`, `lio-notify.js` |
| Endpoint | `www/handlers/api/card/card.go` |
| Watch protocol | `www/ws/proto/proto_watch.go`, `www/ws/handlers/handle_watch.go` |
| Hub watch registry | `home/watch.go` |
| Last-seen | `presence/presence.go` (`LastSeen`) |
| Styles | `view/app.css` (`.pcard*`) |
| Asset URLs + script tags | `view/layout.templ` |

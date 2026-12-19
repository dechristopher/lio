# Home Activity Streaming — Architecture Design

Status: **complete** (2026-07-31) — design reviewed, every open question
answered, and all four phases built and verified the same day. This document
records a review of the home page's `/home/activity` htmx poll, the case for
replacing it with a push stream over the socket the page already holds, and the
decisions taken.

One decision came out different from the review and is recorded where it
belongs: the Following section is a per-socket frame computed in process, not a
client-side partition (see *The Following section is a per-socket frame*). Three
things the design did not anticipate are recorded under *As built*.

Decisions marked *(locked)* come from that review pass. The five questions this
document opened are answered under *Open questions*, and each answer is folded
into the decision it settles.

The headline: the home page's live region moves from a per-viewer htmx poll to
a broadcast digest on the socket the page already holds. `/home/activity` is
**removed**, not kept as a fallback.

## The shape of the problem

The home page keeps two independent live surfaces open at once.

The **TV grid** streams. It holds one read-only WebSocket (`/socket/tv`), gets a
snapshot on connect, and then receives add/move/crowd/remove deltas from a
single hub goroutine that is event-sourced from the rooms (`tv/tv.go`,
`cmd/lio/static/lio-tv.js`).

Everything else **polls**. `view.HomeActivity` (`view/home.templ`) carries
`hx-get="/home/activity"`, `hx-trigger="every 5s"`, `hx-swap="outerHTML"`, and
replaces itself twelve times a minute with a freshly rendered fragment: the
three stat tiles, the open challenges, and the players card (online roster, the
viewer's followed players, newest members, leaderboard).

The two surfaces answer the same question — "what is happening on this site
right now" — through two transports with different cost curves. One of them
does not scale.

### What one poll costs

`HomeActivityHandler` → `homeActivity` (`www/handlers/handle_index.go`) does
this work, per viewer, per five seconds:

| Step | Cost |
| --- | --- |
| `room.HomeListing()` | `rooms.Range` over the whole registry; each `Instance.snapshot()` takes **`stateMu`** (`room/snapshot.go:110`) |
| `presence.Online(seated, 8)` | `channel.Connected()` walks the entire channel `Directory`, taking each `SockMap`'s mutex |
| `db.FollowedAmong(viewerID, ids)` | one Postgres query, for every signed-in viewer |
| `db.TotalGames()` / `NewestMembers()` / `TopRated()` | cheap — an atomic load and two TTL caches |
| session resolve | cheap — `auth.FromRequest` hits `cacheGet` before the store |
| templ render + HTTP round trip | a full fragment render and a cookie-bearing request |

Two of those are the problem.

**Presence is quadratic.** `presence.Online` walks every socket on the site. It
is called once per viewer per poll, and the viewers *are* most of the sockets.
With `V` home viewers the walk costs `O(V)` and runs `12·V` times a minute:
**`O(V²)`**. Note that `presence.OnlineIDs` has a 2-second TTL cache (`idsTTL`)
and `presence.Online` deliberately does not — the cache was added for the
follow dialog, not for this path.

**The poll contends with the game hot path.** `Instance.snapshot()` takes
`stateMu`, the same lock the move path needs. Home viewers therefore take the
state lock of every live room twelve times a minute each. With `V` viewers and
`R` live rooms that is `12·V·R` acquisitions per minute — 100 viewers and 20
live rooms is about 24,000 per minute, on locks whose real job is serialising
moves and clock flips.

Neither term is a fire at the site's current size. Both are structural: they
grow with the square of the audience, and the audience is the thing we want to
grow.

### The question that sets the design

> How much work does the site do to keep every home page current, and does that
> work grow with the number of viewers?

Under the poll, the answer is "one full recompute per viewer per five seconds",
and yes. Under a push stream the answer is "one full recompute per change,
shared by everybody", and no — fan-out is `O(V)` enqueues on a payload that was
built once.

That is the whole argument. It is not about bandwidth.

## Decisions

### htmx's WebSocket extension is not the transport *(locked)*

htmx does have WebSocket support, and it is the wrong tool here for three
independent reasons.

**It is an extension, not core.** WebSockets moved out of htmx core in 2.x. The
repo bundles htmx 2.0.4 (`cmd/lio/static/htmx.min.js`); the `htmx-ext-ws`
extension that provides `hx-ext="ws"`, `ws-connect` and `ws-send` is not
present. Adopting it means a new vendored asset and a new pinned `ARG` in
`src/Dockerfile`. CSP is not a blocker — `connect-src 'self'`
(`www/middleware/security.go:38`) already permits a same-origin `wss:`
connection.

**`ws-connect` opens its own socket.** The home page already holds
`/socket/tv`. An `hx-ext="ws"` region would open a second connection beside it,
against the invariant the whole `presence` package rests on — *"Every page
holds exactly one socket"* (`channel/common.go:59`, `presence/presence.go`
header). It would not double-count people (the presence fold is on account id,
so two sockets from one session collapse), but it doubles the connection count,
adds a second lifecycle to manage, and spends a new socket to carry data the
existing socket could have carried.

**The extension cannot share `/socket/tv`.** Our wire is tagged JSON —
`proto.Message{Tag, Data}` with client-side dispatch. The ws extension installs
its own `onmessage` that treats *every* inbound frame as an HTML fragment to
swap by out-of-band id. It has no tag or routing concept, so a JSON frame on
that socket is meaningless to it. Demultiplexing HTML and JSON on one
connection means bypassing the extension's message handling entirely, at which
point we have re-written `lio-tv.js` with extra steps.

Rejected alongside it: server-rendered HTML fragments over the socket in *any*
form. See the next decision for why that fails independently of htmx.

### The digest is JSON deltas, not HTML *(locked)*

Even with a hand-written client, HTML-over-socket does not fit this fragment,
because **the fragment is viewer-specific**. `followedOnline(viewerID, …)` and
`rosterFor(all, followed, viewerID)` in `handle_index.go` produce different
markup for every viewer: their followed players are lifted into their own
section, and the viewer's own row is removed from the general roster.

A broadcast sends one payload to everybody. HTML would force one of:

- render `V` fragments per tick — the round trip and the walks are gone, but the
  render is not, and the render was never the expensive part;
- split the region into a broadcast half and a per-viewer half, which is the
  right answer and does not need HTML to express it.

JSON deltas also match every other realtime surface in the codebase, keep the
payload small, and let the client patch in place.

**A secondary win:** `hx-swap="outerHTML"` destroys and rebuilds that whole
subtree twice a minute. That is already why the TV grid had to be moved out of
the polled region (see the comment on `view/home.templ`'s `HomeActivity`), and
it is the same class of problem as the bfcache open-popover issue — anything
stateful inside the region is thrown away on a fixed timer. Targeted patching
removes the class, not just the instance.

### The channel is `/socket/home`, and the TV grid is one family on it *(locked)*

The home page's one socket carries both the TV grid and the site digest, so the
page keeps exactly one connection and presence keeps its invariant.

The channel is therefore **renamed** from `tv` to `home`, and the package with
it: `home.Channel`, `home.IsHome`, `home.Publish`, `home.Event`. The grid
becomes one payload family within that channel rather than the whole of it.

Rejected: keeping the name `tv`. The channel would carry the site digest, the
roster and the challenge list, none of which is television. A name that
under-describes what a channel carries is how a channel ends up with a second
channel beside it a year later.

Also rejected: a separate `/socket/home` beside `/socket/tv`. Two sockets on one
page breaks the invariant the `presence` package is built on.

The grid's **wire types keep their `TV*` names** (`proto.TVGame`, `TVPayload`,
`TVSeat`, `TVCrowd`). They describe the featured-game grid specifically, which
is still exactly what they are, and the rename would touch `lio-tv.js`'s entire
render path for no gain.

No other page needs this stream. A page that is not the home page holds either a
room socket or `/socket/me`, and neither renders the activity region.

#### The digest source is injected

The hub must not import `room` — `room` imports the hub, and that direction is
load-bearing (`tv/tv.go`'s header states it). But the digest needs
`room.HomeListing()`.

The digest source is therefore a **closure injected at wiring time**, which is
the idiom `channel/handlers/crowd.go` already uses for exactly this reason (*"a
closure provided by the room so this package never has to import it"*). The hub
calls it on each wakeup and never learns what is behind it.

It is wired from `www`, which already imports `room`, `presence` and `db`, and
which runs before the listener accepts connections.

### The update trigger is a coalesced tick, not pure event sourcing *(locked)*

The TV hub is event-sourced: rooms `Publish` on Start/Deploy/Move/End/Crowd/
RoomClosed, and the hub mutates its registry from that stream. The temptation
is to do the same for the digest.

The recommendation is the **weaker and more robust** pattern that the crowd
handler already uses: a coalesced dirty signal that wakes a single goroutine,
which then **re-derives the whole digest from live state** and broadcasts only
if it changed. `channel/handlers/crowd.go` states the reason plainly — *"Each
receive is a wakeup: re-derive presence and the spectator count from the live
SockMap rather than trusting the (coalesced) count payload."*

Why the weaker pattern wins here:

- The digest has **many** inputs — room lifecycle, seat claims, socket connect
  and disconnect, sign-in, the newest-member and leaderboard caches. Event
  sourcing all of them means every one of those paths must remember to publish,
  forever. A missed publish is a silently stale home page for everyone.
- A full re-derive is **self-healing**, which is the poll's one genuine virtue.
  We keep it, and only stop paying for it per viewer.
- The expensive part of the recompute is not the recompute. It is doing it `V`
  times. Once per tick is cheap at any `V`.

The trigger is the union of: the `SockMap` dirty signal (`Listen()`, already
built and already coalescing), the room events the grid hub is already fed, and
a floor timer so a change nothing published still surfaces.

**The floor is 1 second.** The poll's 5-second cadence was never a freshness
decision — it was the largest cost the old model could bear, and the cost was
paid `12·V` times a minute. Once the recompute is shared, the cadence is free to
be chosen on merit, and a roster that reflects an arrival within a second reads
as live rather than as lagging. The floor bounds the work regardless of churn:
at most one re-derive and one broadcast per second, at any audience size.

This costs the room hot path nothing new: `HomeListing` still takes `stateMu`
per room, but once per tick for the whole site instead of once per room per
viewer per five seconds.

### The Following section is a per-socket frame, computed in process *(locked, revised during build)*

The shared digest — stat tiles, open challenges, the capped online roster,
newest members — is identical for everyone and is broadcast.

The Following section is not. It needs the intersection of "who is online" with
"who does this viewer follow".

**The review chose a client-side partition** — send the viewer their follow set
at connect and let the client split the broadcast roster. That was recommended
on the grounds that it costs the server nothing per viewer. **Implementation
showed it does not work**, and the decision was revised. The reason is recorded
here because the rejected option still looks correct from the outside:

> The broadcast roster is **capped** (`onlineShown` = 8). `presence.Snapshot`
> deliberately carries a capped `Members` *and* an uncapped `Accounts` map, and
> `followedOnline` reads the uncapped one — because "a followed player who is
> fortieth in the site-wide order still belongs in this section"
> (`arch/FOLLOWING.md`). A client partitioning a capped roster cannot see that
> player at all, so the feature would silently regress for exactly the accounts
> it was built for.
>
> Broadcasting the roster **uncapped** instead fixes the correctness problem and
> replaces it with a worse one: every viewer receives every online name on every
> roster change, which is `O(V·S)` bytes. At the scale this whole exercise is
> about, that is more traffic than the poll it replaces. The quadratic moves
> from CPU to bandwidth rather than going away.

**What is built instead:** the hub holds the uncapped `Accounts` map it already
built for the broadcast, each socket carries its own follow set (resolved once,
at connect), and the hub intersects the two per socket on the tick.

The cost that made this look expensive is not there. The intersection is a
handful of **map lookups per socket** — no query, no render, no allocation
beyond the result — and a per-socket comparison means a frame is only sent to a
viewer whose own section actually changed. At 500 viewers following 20 accounts
each that is 10,000 map lookups a second, against a `Snapshot` that was built
once.

So the per-viewer term is `O(V · follows)` hash lookups, not `O(V)` queries and
not `O(V)` renders. That is affordable in a way the poll's per-viewer Postgres
query never was, which was the actual thing worth removing.

**The graph stays server-side** as a side effect, which the rejected option had
to argue its way around.

Still rejected: leaving this one section on a slow poll — two transports on one
page permanently, for work that is now nearly free.

**Consequence for the client.** The client receives its Following list as
resolved chips, and must remove those players (and itself) from the broadcast
roster before rendering it — the two lists are one roster split by whether the
viewer cares, and a name in both would read as two people. So the client still
builds chips, and combined with the JSON-delta decision it is still the renderer
for the whole region. See *What we give up*.

### Account ids never reach the client *(locked, pre-existing)*

Whatever shape the Following section takes, `message.OnlineMember.ID` stays
server-side. Its own doc comment is explicit: *"This struct is rendered by templ
and never marshalled, so the id does not reach a client; keep it that way."*

A JSON wire makes this easy to violate by accident — the struct becomes
marshallable the moment it is put on a payload. The digest therefore gets its
**own** wire types in `www/ws/proto`, projected from `message.OnlineMember`,
rather than marshalling the internal struct directly. Usernames and the display
flags go out; ids do not.

### The follow intersection inverts *(locked, independently valuable)*

Today `db.FollowedAmong(viewerID, onlineIDs)` runs once per signed-in viewer
per five seconds. That is `12·V` queries a minute — 100 signed-in viewers is 20
queries per second to answer a question whose answer almost never changes.

Under push it inverts. A presence change concerns **one** account, so the
question becomes "which online viewers follow the account that just arrived or
left" — one query per presence *event*, not per viewer per tick. Presence
events are far rarer than `12·V` per minute on any plausible site.

Under option 1 above it disappears from the tick entirely: the follow set is
resolved once per socket at connect, and re-resolved only when that viewer
writes a follow.

**This is worth doing regardless of what happens to the transport.** It is the
single largest database win available on this page and it is not coupled to the
socket work.

### Snapshot on connect, deltas after *(locked)*

The same contract `tv.Connect` already implements: a newly connected socket
routes a request through the hub and receives the full current digest built
from the authoritative single-owner state; everything after that is a delta.
Reconnect re-snapshots, so a dropped frame or a missed tick self-corrects
within one reconnect. `lio-tv.js` already carries the reconnect machinery.

The initial page render still comes from the server (`view.Index` →
`view.HomeActivity`), so there is no empty-then-populate flash.

### Multi-instance: this helps *(locked)*

`arch/STATE_PERSISTENCE_SCALING.md` Layer 2 already calls for exactly this
seam — *"Cross-instance surfaces (all off the hot path): home/TV digests
published to Redis per instance and aggregated by whoever renders; … site-wide
presence aggregated from per-instance digests."*

Both the poll and the push are equally wrong across instances today: each
instance sees only its own rooms and its own sockets, so each would render a
partial picture. The difference is where the fix goes. Under the poll there is
no single owner of the digest — every request re-derives it, so every request
would need to do the aggregation. Under a hub there is exactly one place per
instance that owns the digest, publishes it, and merges the peers' before
broadcasting.

A hub is therefore a prerequisite the Layer 2 sketch already assumes, not a
complication added to it.

## What the hub owns

Sketch only; the shape follows `tv/tv.go`.

```
digest {
    stats        SiteStats          // playing / live / total games
    challenges   []OpenChallenge    // open, public, human-vs-human
    online       []OnlineMember     // capped roster, ids stripped
    anon         int
    newest       []NewMember        // from the existing TTL cache
    top          []RatedMember      // from the existing TTL cache
}
```

One goroutine owns it. It wakes on the coalesced trigger, re-derives via the
existing `room.HomeListing` and `presence.Online` calls, compares against the
last digest, and broadcasts only the parts that changed. A newly connected
socket gets the whole thing.

The comparison is what keeps a quiet site quiet: today a home page with nothing
happening still costs twelve requests a minute per viewer. Under this it costs
zero frames.

## Phases

Sized so each is independently useful and independently revertible.

**Phase 0 — invert the follow intersection.** Resolve the viewer's follow set
at socket connect instead of per poll. No transport change, no new channel.
Removes `12·V` queries a minute on its own.

**Phase 1 — rename the channel.** `tv` becomes `home`: the package, the channel
constant, `IsTV` → `IsHome`, the room call sites, the WS handler's special-case,
and the client's connect URL. No behaviour change — the grid streams exactly as
it did. Landing it on its own keeps the mechanical diff out of the phase that
changes how the page works.

**Phase 2 — the digest hub.** The `Digest` type and its wire projection, the
injected source, the coalesced tick with its 1-second floor, change comparison,
snapshot on connect and deltas after.

**Phase 3 — the client.** Render the digest into `#home-activity` and partition
the roster from the connect-time follow set.

**Phase 4 — remove the poll.** Delete the `/home/activity` route and
`HomeActivityHandler`, the `hx-*` attributes on `view.HomeActivity`, and the
`htmx:beforeRequest` hidden-tab gate in `lio-tv.js` that exists only to stop
that poll. No fallback (see *Open questions*, 4).

## What we give up

- **Self-healing becomes conditional.** The poll cannot drift for more than five
  seconds. Push relies on the digest goroutine being alive and the client
  reconnect being correct. Mitigated by re-deriving on every wakeup rather than
  mutating incrementally, by the floor timer, and by snapshot-on-reconnect —
  but it is a real transfer of risk from a stateless mechanism to a stateful
  one.
- **A no-JS home page stops updating.** It does not update meaningfully today
  either (htmx is JS), and the server-rendered first paint is unchanged.
- **More client state.** `lio-tv.js` grows a second payload family, or a new
  file joins the `for f in …` minify list in `src/Dockerfile:65`.
- **The region's markup exists twice.** This is the real cost, and it emerged
  during the build rather than in the design. templ renders the first paint;
  the client renders every update after it. So a stat tile, a challenge row and
  a roster chip each have a templ component *and* a JS builder, and the two can
  drift — a class change in `app.css`, a new badge, a copy fix applied to one
  and not the other.

  It is not avoidable given the two decisions above: HTML frames were rejected
  because the fragment is viewer-specific, and client-side partitioning requires
  the client to be able to build a chip. `lio-tv.js` already carries the same
  duplication for the grid, so this is an established (if unloved) shape in the
  codebase rather than a new one.

  Mitigations: the JS builders live in one file beside the payload they render,
  they mirror the templ component names one-for-one so a reader can find the
  pair, and `view/smoke_test.go` covers the server half. A real fix — one
  renderer for both paints — is out of scope here and is noted under *Deferred*.

## Urgency

Low at the time of writing, and this was said plainly in review: the `O(V²)`
term does not bite until a few hundred concurrent home viewers, and the site is
nowhere near that.

The work was approved anyway, on the grounds that the marginal cost is unusually
low. The hub pattern, the channel, the client reconnect logic, the coalescing
dirty signal and the room event stream all exist and are all proven. This is
assembly, not invention.

## Open questions

All five were answered in the review pass on 2026-07-31. Kept here with their
answers, because the answer is only meaningful beside the alternatives.

**1. Channel identity.** → **Rename to `home`.** The channel becomes
`/socket/home` and the grid becomes one payload family on it. Rejected: reusing
the name `tv` for a channel that carries the site digest; a second socket beside
it. See *The channel is `/socket/home`*.

**2. Trigger.** → **Coalesced tick, 1-second floor.** Full re-derive per wakeup,
broadcast only on change. Rejected: pure event sourcing (every input path must
publish forever, and a miss is silent); a 5-second floor (the old cadence was a
cost ceiling, not a freshness decision, and the cost is now shared). See *The
update trigger is a coalesced tick*.

**3. The Following section.** → answered "client-side partition from a
connect-time username set", **revised during the build** to a per-socket frame
computed in process. The client-side partition cannot see a followed player
ranked past the roster cap, and uncapping the broadcast to fix that costs
`O(V·S)` bytes per change. The follow set is still resolved once per socket at
connect, which was the part of the answer that mattered. See *The Following
section is a per-socket frame*.

**4. The fallback.** → **No fallback. `/home/activity` is removed.** The
reasoning given: the WebSocket architecture is robust and already heals itself
past outages, so a second live path would be a second thing to keep correct
against a failure mode the socket already handles. This matches the grid's
precedent — `lio-tv.js` reconnects rather than degrading. The route, the
handler, and the hidden-tab poll gate all go in Phase 4.

**5. Scheduling.** → **Build all four phases now.**

## As built

Three things the design did not anticipate.

### `channel.Generation` — a connection-change counter

The tick has to know whether presence moved, and the only way to find out was
the walk it was trying to avoid. `channel.Generation()` is an atomic counter
bumped by `SockMap.notify` on every Track and UnTrack, site-wide. The tick
compares it against the value it last saw; unchanged means no socket anywhere
was added or removed, so any view derived from the socket directory is still
current.

The value is meaningless in itself — only "same as last time I looked" is. It
says nothing about *room* state, which changes without any connection changing,
which is why room events mark the digest dirty separately.

### Rooms mark the digest dirty directly

A room being created and a seat being claimed both change the home page — a
public room adds an open challenge, and either marks its occupants busy — but
neither publishes a grid event, because the game has not started. Both call
`home.MarkDirty()`.

Without them the digest would still correct itself, via the creator's own socket
arriving a moment later or via the backstop. Publishing directly is what makes a
new seek appear at once rather than coincidentally.

### Arrivals gained presence, and the chip renderers collapsed into one

Added after the streaming work landed. The Arrivals section listed a name and a
join date and could not say whether that new player was even on the site — which
made it the one part of the region with nothing worth streaming.

An arrival who is online now gets the full roster treatment: the presence dot,
the playing/waiting tag, and a challenge sword when they are free. A new player
who is here and available is the best challenge target the page has.

An arrival who is **offline gets no dot at all**, rather than a muted one. Most
arrivals are people who registered and left, so a dot on every chip would be a
marker that usually says nothing — it is a distinction, on the same reasoning
the state tag already used.

This collapsed `rosterChip` and `arrivalChip` into a single `playerChip`
component (and a single JS builder), because with presence on both they are the
same object: a person and what you can do with them. The Arrivals chip was
previously the one chip outside `.roster-item`, which the CSS commented on; it
is inside it now, and `.roster-item:has(.roster-challenge)` means a chip without
a sword is still the plain full pill.

Two things worth knowing:

- **The list is 30s stale; the dots are live.** `db.NewestMembers` is a TTL
  cache of *registration facts*, which change on the order of hours. Presence
  changes every second, so `arrivalsWithPresence` stamps it onto a **copy** per
  read. Writing into the cached slice would pin one moment's flags to every
  later read — a green dot and a sword on somebody who left minutes ago — and
  would be invisible in any single render. There is a test for exactly that.
- **The intersection is on the account id**, which meant adding `u.id` to
  `ListNewestUsers` and `ID` to `message.NewMember`. The site folds presence on
  the id deliberately; matching by name here would reintroduce the case-folding
  question that fold exists to avoid. The id stops on the server, like
  `OnlineMember.ID`.

The viewer's own chip is *not* removed from Arrivals, unlike the roster. The
roster answers "who can I play", where your own row is the one with nothing to
do; Arrivals is a chronological list of who signed up, and a new player missing
themselves from it would read as a bug.

### The header's following badge became a pushed number

Reported after the streaming work landed: the green dot on the header's
following control did not move as followed players came and went. It updated
only when the popover was opened.

That was **pre-existing and documented**, not a regression. Both
`view.Viewer.FollowingOnline` and `followingButton` carried the same note — the
badge is true at page paint and refreshed when the panel opens, because *"keeping
it live would need presence to emit connect/disconnect events, which it does not
and which was deliberately not built."*

That machinery is what this document built. The coalesced tick wakes on exactly
the transitions the badge cares about, and the hub already resolves each
socket's follows in process. So the badge is now pushed, and both notes are
rewritten.

**It goes to every socket on the site, not just the home page's.** The header is
on every page, so the count rides the room socket, `/socket/me` and the home
channel alike — the same reasoning that puts notifications on every socket. This
is why it is its own message (`FollowOnlineTag`) rather than a field on
`HomePayload`: a reader sitting at a board never receives a home digest.

Consequences worth knowing:

- **Every socket now resolves its follow set at connect**, not just home ones —
  one indexed read per connection, paid once for a socket that lives as long as
  the page.
- **`Follows` carries two closures**, `Chips` and `Count`. `Count` is not
  `len(Chips(…))`: the badge is asked of every socket every tick, and most of
  those will never render a chip, so making each of them sort and allocate a
  slice to learn a number would be the expensive half of a cheap question.
- **`channel.EachSocket`** is the new site-wide per-connection walk. It passes
  the channel name from the directory key, which is how the chips stay
  home-only while the count goes everywhere.
- The count is diffed **per socket**, so a viewer whose answer did not change is
  sent nothing. A zero is still sent when it is a change — that is the frame
  that clears the dot after the last followed player leaves.
- Client-side the painter is exposed as `window.lioFollowBadge`, and each of the
  three socket owners (`lio.js`, `lio-tv.js`, `lio-notify.js`) dispatches the
  frame to it. A count that arrives before `lio-follow.js` parses is stashed on
  `window.__lioFollowOnline` and picked up when it does.

### The templ components carry hooks, and every section shell always renders

Rather than have the client rebuild whole cards, `view.HomeActivity` gives every
patchable node a stable id (`home-stat-playing`, `home-challenges-list`,
`home-online-list`, …) and renders each section's shell whether or not it has
content, hidden when empty. The client patches rows into a structure that is
already there.

This cuts the duplication the design worried about by a lot: the JS builds rows
(`challengeRow`, `rosterChip`, `arrivalChip`) and never card chrome, headings or
layout. It is still duplication — see *What we give up* — but it is bounded to
three small builders that mirror three templ components one-for-one.

## Verification

Driven headlessly against a real browser (Brave + CDP, two isolated browser
contexts for two identities), 2026-07-31:

- The region renders with **no `hx-get` / `hx-trigger`**, and **no request to
  `/home/activity`** is made at any point in the session.
- A seek created by a second visitor appears in the first viewer's challenge
  list within the tick, with `performance.getEntriesByType('navigation')` still
  at 1 — streamed, not reloaded. The empty-state note hides and the list shows.
- The stat tiles track the change (`Online` 1 → 2 as the second socket opens).
- **Following**: with A following B and both online, A's `#home-following` lists
  B and A's `#home-online` does *not* — the roster split holds, and A's own chip
  is absent from their own roster. B, receiving the same broadcast, sees A in
  the general roster and an empty Following section. When B closes their tab,
  A's Following section empties and hides and the headcount drops, still with no
  reload.
- No client-side exceptions on any surface.

**Arrivals presence** was verified the same way: a newly registered account
online and free showed a green dot and a sword; creating a room turned the chip
amber with a `waiting` tag and **removed** the sword; closing the tab removed
the dot entirely — all three transitions streamed, with `navigation` still at 1.
Offline arrivals carried no dot throughout.

**The following badge** was verified on `/about` — a page with no roster, whose
only socket is `/socket/me`, and the case the old code could never handle. With
A following B and the popover never opened: B signs on → the dot appears reading
"1 player you follow is online"; B signs off → it disappears. `navigation`
stayed at 1 throughout.

> The first run of that check reported no change and looked like a bug in the
> push. It was a bug in the check: "B signs back on" opened a *fresh browser
> context*, which is a fresh cookie jar, so the returning player was an
> anonymous stranger rather than B. Reopening inside B's own context showed the
> feature working. Worth recording — a CDP multi-identity test that closes and
> reopens a tab must reuse the `browserContextId` or it silently tests nothing.

Unit tests cover the digest's own logic (`home/digest_test.go`): section-level
diffing, that an identical derive produces no frame at all, that a section
*emptying* is distinguishable from unchanged, and each of the three re-derive
triggers (dirty flag, connection generation, backstop) plus the sourceless boot
state.

> One of those tests earned its keep immediately: `Generation()` was added and
> read but never incremented, so presence changes alone would never have woken
> the tick. The digest would have looked correct in every manual test — room
> events and the backstop still fired — and been up to ten seconds stale on
> exactly the thing it is most watched for.

## Deferred

**One renderer for both paints.** The region's markup lives in a templ component
and a JS builder (see *What we give up*). The fix is to have one source produce
both — either a client-side template the server also renders, or a server render
that the client can request per-socket without a round trip. Both are larger
than this feature and neither is blocked by anything decided here.

**Digest aggregation across instances.** The hub is the seam Layer 2 of
`arch/STATE_PERSISTENCE_SCALING.md` asks for, but it aggregates nothing yet: it
broadcasts its own instance's picture. Publishing per-instance digests to Redis
and merging peers' before broadcast is the Layer 2 work, not this one.

## The roster covers a window, not an instant (2026-07-31)

The roster listed exactly the sockets open at that moment, which answers "who is
connected" when the question a visitor is asking is "who is around". Those differ
most when it matters most: on a quiet evening the card emptied and hid itself, so
a site with a dozen players who had each looked in that hour read as dead.

It now lists everybody active inside `presence.ActiveWindow` (15 minutes), which
is the old forums' "users active in the past N minutes" and is there for the same
reason. One list, two kinds of row:

```
  ── Active ───────────────────────
  ● nova [⚔]   ● kestrel playing   jax now   pim 4m
  2 anonymous visitors · 12 more not shown · active in the last 15 minutes
```

- **holds a socket** — presence dot, sword if free. Unchanged.
- **left inside the window** — no dot, **no sword**, and a token saying how long
  ago. The same treatment an offline arrival always had, so one `playerChip`
  still draws every list; `proto.HomePlayer` gained `o`/`a`/`j` and is now
  field-identical to `proto.HomeArrival`.

**Where the memory comes from.** `SockMap.UnTrack` stamps `uid → {Account, time}`
into `channel.Departed`; `Track` clears it. This is a socket *close event*, not a
timestamp inferred from polling — the distinction the `presence` package doc
insists on, because that package exists to have deleted an HTTP-poll TTL map and
must not be read as having regained one. `Online` is still the exact
instantaneous truth underneath, and it is what every challenge is gated on.

**navGrace (20s).** Every page holds its own socket, so following a link is a
close then an open. Without a grace period a digest tick landing in that gap
strips somebody's dot and sword and re-sorts them to the bottom of the list, on
other people's screens, for the length of a page load. Departures younger than
this still read as fully online.

**Ordering** (`presence.SortRoster`, one comparator shared with the Following
section): free → waiting → playing → gone. Within the live tiers, most recently
played first (`db.LastPlayed`, TTL-cached); the departed tier by who left most
recently. This inverted the old "seated players first", which led the list with
precisely the rows a visitor can do nothing with.

**Two headcounts.** `Snapshot.Total` covers the window and feeds the home tile,
so the tile and the list beside it cannot disagree. `Snapshot.Live` is strict and
feeds `/system`, where an operator reading "Online" means open connections.

**Challenges are strictly Online, and now enforced.** `view.canChallenge` gained
the flag so every surface gets the rule rather than each caller remembering to
guard — the profile page never had one, and offered a sword against players gone
for weeks. `resolveInvite` (`handle_room.go`) rejects an offline target
server-side, which is the actual gate; the button is cosmetics.

The follow badge and the Arrivals dots stay strict on purpose. A badge is a call
to look and a dot on an arrival means "here now"; either lighting for somebody
who left ten minutes ago would be routinely wrong by the time it was read.

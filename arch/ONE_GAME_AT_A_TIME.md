# One Game at a Time — Architecture Design

Status: **complete** (2026-08-02) — Phases 1–4 built and verified the same day:
the seat registry, the four gates, the reconnect bar, and its live updates.
Phase 5 (cross-device seat adoption) is deliberately not built; it is separable
by design, and the bar says "playing on another device" until it exists.

The two questions this document opened were both answered on 2026-08-02, and
each answer is folded into the decision it settles — *A waiting room of your own
is superseded* and *RECONNECT is the whole escape hatch*. Both are marked
*(locked)*; see *Answered questions*.

Three things came out different from the design below, and each is recorded
where it belongs: the gate needed a **second form** that excludes the asking
room (see *Four choke points*), the interlude needed a **lock-free mirror** of
its deadline to keep the gate off `stateMu` (see *"One game" means a live match*),
and the own-page suppression had to be implemented **twice**, on the server and
in the client (see *The bar renders from the same lookup as `Seated`*). What was
built is recorded under *As built*.

The headline: the rule is enforced on the **session uid** and folded up to the
**account**, the blocking predicate is a *live match* rather than a *held seat*,
and the whole thing is one index — a generalization of `room/busy.go`, which
already does four fifths of the work for a neighbouring question.

## The shape of the problem

Nothing stops one player from sitting in several games at once. `newRoom`
(`www/handlers/handle_room.go`) checks maintenance mode, the invite target and
the rated/anonymous rules, and then creates a room. `Instance.Join`
(`room/room.go`) checks the drain flag, the join token, the invitation and the
rated gate, and then fills the seat. Neither asks whether this person is already
playing.

Two tabs is all it takes, and the failure is not symmetric. A player who splits
their attention across two blitz games loses at least one of them on time — but
so does their *opponent's* evening, because the opponent sits watching a clock
run down against somebody who is not there. In a rated room that lost game is a
rating change. The player who caused it took no risk they were aware of.

The second half of the problem is that the site cannot tell you where your game
is. Navigate away from a room — to the home page, to a profile, to `/learn` —
and the only route back is the browser's back button or a remembered URL. The
room is still live, your clock is still running, and every page you are looking
at is silent about it.

These are one feature. A rule that refuses a second game is hostile without an
affordance that shows you the first one; an affordance that shows you the first
one is most of what makes the rule fair.

### The question that sets the design

> Is this person committed to a game right now, and if so, which one?

It has to be answerable on **every page render** (the bar is site-wide chrome,
like the maintenance banner) and on **every room creation and join**. That rules
out walking the room registry, which is what `room.SeatedUsers` and
`room.ForfeitUser` do today — acceptable for a moderation action taken a few
times a day, not for a lookup on the render path of every page.

## What already exists to build on

More than expected. Most of this feature is a generalization rather than a new
mechanism.

- **`room/busy.go`** already maintains a constant-time, per-account index of who
  holds a seat, reconciled by each room against its own contribution
  (`setBusySeats` diffs against `r.busySeats`, `clearBusySeats` releases at
  teardown), covering all four write sites: creation, join, rehydration and
  teardown. Its own doc comment explains why a registry scan was rejected. The
  write discipline this feature needs is already written and already tested.
- **`view.Viewer.Seated`** already asks a version of the question on every
  render, through `room.AccountBusy`, and `canChallenge` already acts on it.
- **`header()`** (`view/components.templ`) already renders two pieces of
  site-state chrome above every page — `maintenanceNotice` and `siteNotice` —
  both reading their package directly rather than being threaded through each
  page's `Meta`, precisely so a new page cannot forget them.
- **`Meta.Notice`** plus the `?notice=` switch in `handle_index.go` is the
  established way to explain a refusal that redirected somebody home.
- **`channel.SendToAccount`** finds an account's sockets wherever they are, and
  every page holds exactly one socket (`/socket/me` when it holds no other), so
  there is already a delivery path to every tab a person has open.
- **The room routine** already reaches a known point at every state boundary
  (`markDirty(r)` in `Instance.routine`), which is exactly where a state-change
  publish belongs.

What does **not** exist: a uid-keyed lookup, a way to get from a person to their
room *id*, a socket send addressed to a session rather than an account, and any
notion of "live match" as distinct from "holds a seat".

## Decisions

### "One game" means a live match, not a held seat *(proposed)*

This is the crux, and getting it wrong makes the feature unusable.

`busyIndex` counts **seats**, deliberately including a challenge you created and
are still waiting in, and deliberately allowing a count above one. That is the
right predicate for *"can this person be challenged"* — its doc comment argues
the case — and the wrong one for *"may this person start a game"*, because a
seat outlives the match played in it:

| room state | seat held? | committed? | for how long |
|---|---|---|---|
| `waiting_for_players` | yes | **no** — a seek you can walk away from | until joined or cancelled |
| `game_ready` | yes | yes | |
| `deploy` | yes | yes | |
| `game_ongoing` | yes | yes | |
| `game_over`, race-to interlude pending | yes | **yes** — the next game auto-starts | `matchInterludeWindow` (5s) |
| `game_over`, human rematch window | yes | no — a rematch is an offer | `rematchWindow` (30s) |
| `game_over`, bot analysis | yes | no — the game is finished | `botAnalysisWindow` (2 min) |

That last row is why a naive seat rule fails: a finished bot game holds its room
open for two minutes so the player can review it, and a seat-based rule would
lock them out of starting another game for that whole time. The interlude row is
why the rule cannot be `State.Live()` alone: during a race-to match's interlude
the room sits in `game_over` and then **starts the next game by itself**, so a
player who slipped away and created a second game would be dropped into two live
boards with no action of their own.

So there are two predicates over one index, and they must not be conflated:

- **`Busy`** — holds any seat. Existing behaviour; keeps driving `canChallenge`
  and the roster chips.
- **`Engaged`** — holds a seat in a room whose match is still going:
  `State.Live()`, plus `game_over` while a race-to interlude is pending. This is
  the new one, and it drives both the refusal and the bar.

`AccountBusy` stays exactly as it reads today, derived from the same index.

### The index is keyed by uid and folded on the account *(proposed)*

`room/busy.go` becomes a seat registry: `uid → roomID`, plus
`accountID → []roomID`.

The **uid is primary**, not the account. Seats, sockets and turn checks are all
keyed by uid (`Player.ID`, `SockMap`, `isTurn`), and it is the only identity an
anonymous player has — an account-only index cannot enforce anything against the
majority of the site's traffic. The account is a **fold** over the uids, which
is how "bubble it up to the account" is implemented and how one person signed in
on a laptop and a phone reads as one player.

The slice is deliberate rather than a single id. Nothing in this design should
*rely* on a person holding at most one room — the whole point is that the
invariant is being introduced, and an index that cannot represent a violation
cannot be reconciled after a restart that restored one.

**Room state is resolved at read time**, not stored in the index. The accessor
looks the id up in `rooms` and reads the FSM, which keeps the four existing
write sites the only write sites. Storing the state would add a fifth — every
state transition — and give the index something new to drift on. The read stays
constant time: two map lookups and a mutex.

New accessor, shaped for both callers at once:

```go
// SeatRef is the room a session or account is committed to.
type SeatRef struct {
    RoomID     string
    Label      string // "½ + 1 blitz vs Queen" — for the bar
    OwnSession bool   // this uid holds the seat, not just this account
}

// EngagedSeat answers "is this person committed to a game right now, and
// which one". acctID may be 0 (an anonymous session).
func EngagedSeat(uid string, acctID int64) (SeatRef, bool)
```

`OwnSession` is what makes the cross-device case honest — see below.

### Four choke points *(proposed)*

Creation funnels through `newRoom`, reached from exactly three routes
(`/new/game`, `/new/human/quick`, `/new/computer` in `www/www.go`), so that is
one gate covering the create modal, both quick-game buttons, the bot rematch
fallback, and the `/learn` graduation game's form.

1. **`newRoom`** — refuse when engaged, redirecting to `/?notice=already-playing`
   through the existing one-shot notice. The bar is on that page, so the
   explanation and the way back arrive together.
2. **`Instance.Join`** — the authoritative gate, with a friendlier pre-check in
   `RoomJoinHandler` alongside the rated and invited pre-checks that are already
   there for the same reason.
3. **`RequestRematch` / `RequestNextGame`** — re-checked, because `game_over`
   released the player and they may have gone elsewhere in the 30 seconds since.
4. **The home page's affordances** — Quick Game and Custom game fade and disable
   in place while engaged, never `display: none`, per the site's standing
   no-layout-shift rule. The bar directly above them says why.

Only 2 and 3 are load-bearing; 1 is a better error, and 4 is manners. None of
them are a security boundary on their own.

### A waiting room of your own is superseded, not a blocker *(locked 2026-08-02)*

Creating a game while sitting on your own unaccepted challenge cancels that
challenge and lets the new one through. Refusing instead would be a trap: the
room is invisible from wherever you are standing, you have already forgotten it,
and the refusal names a thing you cannot see. A seek is a reservation, not a
commitment, and this is the difference the `Engaged` predicate already draws.

Three things this settles about the implementation:

**Cancel first, then create.** `newRoom` supersedes before it builds anything.
Creating first and cancelling after means a failed cancel leaves the player in
two rooms — the exact invariant being introduced. Cancelling first means a failed
*creation* leaves them with neither, which is a clean state they can retry from,
with the home page's notice to explain it.

**The teardown is asynchronous, and does not need to be waited on.**
`Instance.Cancel` sends a control message; the room routine picks it up, and
`clearBusySeats` releases the index entry when it exits. So the old room can
still be in the index when the new one is created. That is harmless here
precisely because of the predicate: a `waiting_for_players` room is `Busy` but
never `Engaged`, so it was never what the creation gate was reading. Nothing has
to block on the cancel landing.

**Supersede everything superseding can reach.** The gate cancels every waiting
room the uid holds, not the first one found. The invariant is being introduced,
not assumed — a restart that rehydrated an odd state, or a bug, must be
reconcilable rather than half-cleared.

One behaviour is inherited rather than designed: superseding a **direct
challenge** leaves the invited account's notification pointing at a room that no
longer exists, and they get the generic room-gone notice when they follow it.
That is exactly what already happens when a challenger cancels by hand —
`RoomCancelHandler` calls `Cancel` and nothing retires the row (only the *accept*
path does, via `retireChallengeNotification`). Worth fixing, but it is a
pre-existing gap in `arch/NOTIFICATIONS.md` Phase 2, not a new one this feature
opens, and it should be fixed in one place for both callers.

### The bar renders from the same lookup as `Seated` *(proposed)*

`viewerFrom` gains one more constant-time call beside `room.AccountBusy`, and
`Viewer` gains `LiveGame *room.SeatRef`. A new `liveGameBar` component sits in
`header()` beside `maintenanceNotice` and `siteNotice`, for the reason those two
are there: a bar that has to be remembered on each new page is a bar that will
be missing from one.

It is suppressed on the room's own page by comparing `c.Path()` in `viewerFrom`
— a comparison, so nothing backed by fasthttp's pooled buffers is retained into
the render (the hazard `www/ws/ws.go` documents at length).

Styling is an `app.css` `@layer components` widget beside `.maintenance-notice`,
with the reconnect control as `btn btn-primary`. It is the loudest thing on the
page by design.

### The bar goes live over the socket the page already holds *(proposed)*

A bar that only updates on reload is wrong in both directions: it lingers after
your game ends, and it is absent on the tab you were reading when the game
started. Both are one frame.

- A new `proto.LiveGameTag = "lg"` payload carrying the room id and label; an
  empty id clears the bar. (`lg` is free — see `www/ws/proto/proto.go`.)
- A new `channel.SendToUID`, which does not exist yet but is roughly ten lines
  beside `SendToAccount` given `EachSocket` and `SockMap.SocketsFor`. Needed
  because an anonymous player has no account to address.
- The room routine publishes at its state boundaries, where `markDirty(r)`
  already runs.
- `lio-nav.js` owns the client side. It satisfies both invariants documented at
  the top of that file: the bar is server-rendered, so nothing is mutated at
  init, and it exposes no global another script needs while it evaluates.

A bar that appears mid-session necessarily shifts the page down. It should slide
in rather than snap, so it reads as an event rather than a reflow; reserving
permanent space for a bar that is absent almost always would be worse.

### RECONNECT is the whole escape hatch *(locked 2026-08-02)*

The bar carries one control, and it goes back to the room. It does not offer to
resign or abandon the game from wherever the player is standing.

The rule has a cost: close a tab mid-game and you cannot start another until the
old game flags, is abandoned, or you go back and resign it. A *Resign and leave*
button on the bar would be fewer taps out of that state. It is refused anyway,
for two reasons. Resigning is a real, irreversible act against a real opponent —
in a rated room it is a rating change — and the site should not put it on
site-wide chrome that renders on the home page, a profile and `/learn` alike,
one mis-tap from a game somebody is winning. And the destination already has the
control: the room's own Resign sits beside the board, with the position in front
of the player, which is where a forfeit should be decided.

So the bar's job is to make the game *findable*, and the game's own page keeps
sole authority over ending it. Revisit if it turns up in feedback.

### Account-level reconnect is a lie unless the seat can move *(proposed)*

**This is the sharp edge of the whole design.**

Seats are keyed by uid. If your laptop holds the seat and you open the room on
your phone — same account, different session — `CanJoin` returns
`(false, true)`: you are a **spectator of your own game**, the socket layer tags
the connection accordingly, and `isTurn` rejects your moves. A RECONNECT button
built naively at the account level therefore sends you somewhere you can watch
yourself lose on time.

Three ways out:

- **(a) Say it plainly.** On another device the bar reads *"You're playing on
  another device"* with no button. Cheap, truthful, and not much use.
- **(b) Seat adoption.** When a signed-in visitor whose account owns the seat
  opens the room from a different session, rebind it: `Player.ID`,
  `game.White`/`Black`, `params.GameConfig.*`, then `setBusySeats`, `markDirty`
  and a crowd rebroadcast, all under `stateMu`. The game genuinely follows you
  between devices. Everything account-scoped — ratings, the archive's stats,
  head-to-head — keys on `UserID` rather than uid, so the archive is unaffected;
  what changes is which session may move the pieces.
- **(c) (a) now, (b) later.** The bar says "playing on another device" and
  carries a **Resume here** button that performs the adoption.

Recommended: **(c)**. Adoption is worth having on its own merits and should not
gate the rule, and `SeatRef.OwnSession` is what lets the bar render the right one
of the two without a second lookup.

### The index stays in process, like everything else *(proposed)*

Delivery is in-process and so is the index, which is correct for a deployment of
one host and is the same position `notify` and `presence` already take (see
`arch/STATE_PERSISTENCE_SCALING.md`). A second instance would need this index
promoted alongside those two, not before them. The restart path is already
solved: `Rehydrate` re-registers a restored room's seats today, and this index
inherits that.

It is a second copy of a truth the rooms already hold, and can drift — the
caveat `room/busy.go` opens with. The two things that keep it honest are
unchanged: each room reconciles only its own contribution, and the set of places
a room's seats change is small and fully covered.

## The interface

**The bar.** One line naming the game and a large reconnect control:

```
┌────────────────────────────────────────────────────────────┐
│  ● Game in progress — ½ + 1 blitz vs Queen    [ RECONNECT ]│
└────────────────────────────────────────────────────────────┘
```

On another device the same bar reads *Playing on another device* and offers
*Resume here* (Phase 5) or nothing (before it).

**The refusals.** All three land on the home page with the bar visible:

- creating while engaged — *"You're already in a game. Finish it, or go back to
  it below."*
- joining while engaged — the same, since the outcome is the same.
- a superseded seek needs no message at all: the thing the player asked for
  happened.

## Phases

1. **The registry.** `room/busy.go` becomes the uid/account seat registry;
   `EngagedSeat` and the `Engaged` predicate; `AccountBusy` derived. Tests in the
   shape `busy_test.go` already establishes, plus one for the interlude case and
   one for a rehydrated room.
2. **Enforcement.** `newRoom`, `Instance.Join`, the rematch and next-game paths,
   the waiting-room supersede, the home-page notices.
3. **The bar.** `Viewer.LiveGame`, the `liveGameBar` component, the `app.css`
   widget, own-page suppression.
4. **Live updates.** `channel.SendToUID`, the `lg` frame, the room-routine
   publish, `lio-nav.js`. Reset on `pageshow` when `event.persisted`, like the
   header's popovers.
5. **Cross-device seat adoption.** *Resume here.* Optional, and separable.

Phases 1–2 are the rule; 3–4 are what makes it fair; 5 is what makes the account
half of it fully true.

## What we give up

- **Two tabs, two games.** Deliberately. It is the whole point, and it is the
  only thing here anybody could miss.
- **A closed tab blocks you until the room resolves.** Walk away mid-game and
  you cannot start another until the old one flags, is abandoned, or you go back
  and resign. This is arguably correct — the opponent is still sitting there —
  and the bar is what makes it recoverable rather than mysterious. The bar
  deliberately does not shorten the path by offering to resign in place: see
  *RECONNECT is the whole escape hatch*.
- **One more lookup per render.** Two map lookups beside the four the render
  already does for a signed-in viewer.

## Answered questions

Both questions this document opened were answered on 2026-08-02, and both took
the recommended answer. Each is folded into the decision it settles; they are
recorded here only so the reasoning is not lost behind a settled heading.

1. **Does an unaccepted challenge of your own block a new game, or get
   superseded?** → **Superseded.** Refusing would name a room the player cannot
   see from where they are standing. Folded into *A waiting room of your own is
   superseded, not a blocker*, which now also settles the cancel ordering, why
   the asynchronous teardown needs no wait, and what happens to a superseded
   direct challenge's notification.
2. **Does a stuck player need an escape hatch beyond RECONNECT?** → **RECONNECT
   only.** The bar makes the game findable; the room keeps sole authority over
   ending it. Folded into *RECONNECT is the whole escape hatch*.

Nothing is open. The remaining *(proposed)* markers are ordinary design
recommendations awaiting the scoping pass, not unanswered questions.

## As built (2026-08-02)

### The gate has two forms, because a room may have to exclude itself

`Engaged(uid, acctID)` is the plain gate. `EngagedElsewhere(uid, acctID,
exceptRoomID)` is the same question asked from inside a room, and the rematch
and next-game paths need it for opposite reasons: a finished game is not
Engaged, so a plain check is right for a rematch — but a race-to interlude *is*
Engaged, by way of the very room asking, so a plain check there would refuse
every player their own next game. The design assumed one predicate.

### The interlude flag is mirrored, so the gate never takes `stateMu`

`Instance.Engaged` reads the state machine and one `atomic.Bool`, and
deliberately takes no `stateMu`. It has to: `Instance.Join` calls the gate, and
if the gate took another room's `stateMu` then two people each seated in the
other's room, joining simultaneously, would deadlock on a lock order that
otherwise does not exist.

The race-to interlude is the one part of the predicate that lives in guarded
state (`nextGameDeadline`), so `Instance.inInterlude` mirrors it. Every write of
the deadline — `tryGameOver`, `resetForNextGameLocked`, and both of
`Rehydrate`'s — goes through `setNextGameDeadlineLocked`, which is what keeps
the two from disagreeing. A stale flag would either hold a player out of a new
game after their match ended, or release them into a second one mid-interlude.

The same reasoning shapes the index reads: `heldRooms` copies the room ids out
and releases `seatIndex.mu` before any room is resolved, so the index lock is
never held while a room lock is taken.

### The bar suppresses itself twice, and the second time is not redundant

`viewerFrom` omits the bar when rendering the page of the game it would point at.
That is correct and insufficient: the room page then opens a socket, the connect
frame describes that same game, and the client applied it — putting a
"Reconnect" bar directly above the board it pointed at. It read exactly like the
server-side check had failed.

`lio-nav.js` therefore repeats the test against `location.pathname`'s first
segment. Both halves are needed: the server's stops the bar existing in the HTML,
the client's stops it being re-created by a frame.

### A bot seat has no session id, which the label read as an empty seat

`seatLabel` skipped any seat with an empty `Player.ID`, which is how a seat
nobody has taken is spelled. The engine's seat is a copy of `player.ToJoin` with
`IsBot` set, so its id is empty too — and every bot game's bar read "½ + 1 blitz"
with no opponent. The bot test now comes first, before anything keyed on the
session.

### What is on the wire

`proto.LiveGameTag = "lg"`, addressed to a session via the new
`channel.SendToUID` (the uid twin of `SendToAccount`, needed because the rule is
enforced on the session and most of the site's traffic holds no account).
`room.PushLiveGame` recomputes from the index rather than being told what to say
— a room that just ended is not the authority on what a player's bar shows, since
they may hold a seat elsewhere — and fans out to the account's other sessions.

It is published from the room routine's state boundaries (beside `markDirty`),
from `cleanup` *after* the seats are released, and on socket connect. All three
run in a goroutine: the fan-out walks the socket directory and resolves labels
under other rooms' locks, and neither the room's own progress nor a socket
handshake may wait on that.

`lio-nav.js` owns the bar rather than `lio-notify.js`, which has the same
"rides every socket" shape but only loads for a signed-in viewer. An anonymous
player is held to one game too.

## Verification

Unit coverage is in `room/busy_test.go`: the index reconciliation (including one
account holding both seats of an unrated room), anonymous seats registering as
sessions but not as accounts, `Engaged` against every room state, the race-to
interlude, the account fold across two sessions, own-session preference in
`EngagedSeat`, and `Seeks`. `go test ./... -count=1` is green, and `room`,
`channel` and `presence` are green under `-race`.

Driven at the real surface (`.claude/skills/verify`, headless Brave over CDP):

- **the refusal** — a second creation redirects to `/?notice=already-playing`
  and the home page explains it.
- **the bar, pushed** — a home page nobody reloaded gained the bar
  (`½ + 1 blitz vs Pawn`, linking the room) within seconds of the game starting,
  and its three create controls disabled with it.
- **the clear, pushed** — when the room idle-abandoned, that same page dropped
  the bar and re-enabled the controls, again with no reload.
- **own-page suppression** — the bar is absent on the room it points at, both in
  the served HTML and after the socket's connect frame.

Two things were left to the unit tests rather than driven live: the cross-device
fold needs two signed-in sessions, and accounts are disabled in a PG-less local
run; and a race-to interlude is a few seconds inside a full match.

A trap worth recording for the next person driving this over CDP: reusing the
default browser context across runs keeps the cookie jar, so a session carries
its earlier rooms forward and the bar legitimately points at a stale one. It
looks exactly like a labelling bug. Create a fresh `Target.createBrowserContext`
per run (compare `cdp-multi-identity-testing`, which is the same trap seen from
the other side).

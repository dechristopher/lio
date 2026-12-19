# Deploy-Mode Rematch — Race Conditions & Fixes

Investigation into "rematching in deploy mode feels like it gets stuck sometimes,"
scoped to **human-vs-human** rooms. Three distinct timing hazards were found in
the game-end → rematch → deploy → next-game handoff. All three are fixed; this
doc is the authoritative record of what they were, why they bite, and how each
fix works. Cross-referenced from inline comments (search `DEPLOY_REMATCH_RACES`).

## How a deploy-mode rematch flows

The room is an FSM driven by a single owning `routine()` goroutine
(`room/room.go`); external callers (WS read loops, HTTP handlers) only push
messages onto its channels. A human-vs-human rematch of a deploy variant walks:

```
StateGameOngoing
  │  game ends (move/flag/resign); tryGameOver() broadcasts the game-over
  │  message, then the routine fires the win/draw event
  ▼
StateGameOver ── handleGameOver() reads controlChannel for rematch clicks
  │  both players click → rematch.Agreed() → EventRematchAgreed
  │  (1s pause, flipColor, fresh game, rematch reset)
  ▼
StateGameReady ── handleGameReady() sees params.Deploy → EventStartDeploy
  ▼
StateDeploy ── handleDeploy() broadcasts ONE deploy-start message,
  │            then reads deployChannel for both arrangements
  │  both submit (or 30s deploy timer) → deployAndStart()
  ▼
StateGameOngoing (reveal: gs=true board broadcast)
```

Two things make deploy different from a classic rematch, and both feed the races:

1. **A second barrier.** A classic rematch just resets the board and waits for
   White's move; play can begin the instant either player acts. Deploy inserts an
   extra synchronization point where *both* clients must submit an arrangement
   before the game starts.
2. **A single-broadcast trigger.** The only server→client signal that opens the
   deploy barrier is one `channel.Broadcast` in `handleDeploy`. There is no
   periodic re-announce; a client that misses it has no push-based way back in.

The server-side rematch *agreement* itself is otherwise robust: the room stays in
`StateGameOver` until *both* clicks arrive, so neither is normally lost.

## Race #1 — a missed deploy-start broadcast strands the client (primary symptom)

**What.** `handleDeploy` announces the deploy phase with exactly one broadcast
(`room/handle_02b_deploy.go`). The client enters deploy mode only on receiving
that one `'d'` message (`enterDeployMode` in `cmd/lio/static/lio-game.js`). If the
client misses it — a momentary socket hiccup, a full per-socket send buffer, a
throttled background tab at exactly the wrong instant — nothing else pulls it into
the new game. It keeps showing the post-click "Waiting…" result overlay, its
rematch-window countdown runs down to "Closing…", and it only recovers when the
30s server-side deploy timer auto-fills and broadcasts the reveal. Meanwhile the
opponent, who *did* deploy, waits out that same 30s. That is precisely the
reported "clicked rematch and it got stuck" experience.

Before the fix the only recovery paths were a full socket reconnect (which sends
`a:0` and is answered with `DeployStateMessage`, see `www/ws/handlers/handle_move.go`)
or the eventual reveal — neither of which the happy path exercises.

**Fix (client).** A post-rematch resync poll in `lio-game.js`. While the client is
waiting for a rematch it clicked to start, it polls `a:0` (board-state request)
every 2s. The server already answers `a:0` with the deploy-start message during
`StateDeploy` and with the current game state otherwise, so either response
resyncs the client (a `'d'` response drives `enterDeployMode`; a game-start
response drives the gs=true path). The poll:

- starts in the rematch-button click handler (`startRematchResync`),
- stops the moment the next game actually begins — both `enterDeployMode` and the
  `gs=true` branch of `handleMove` run `hideResult`, which now calls
  `stopRematchResync` — and on a room-over notice.

`handleMove` also gained a guard: while `rematchRequested` is set and a board
state is *not* a game start (`!gs`), the message is ignored. Without it the poll's
own `a:0` responses would re-render the finished position — which, for a game that
ended by resignation or timeout, still carries legal moves — and re-enable
dragging behind the result overlay; a stray move then sent during `StateGameOver`
would hit the still-open `moveChannel` wedge (`MATCH_ROOM_ARCH_REVIEW.md` #3). Only
the next game's reveal (`gs`) or a `'d'` deploy message (routed elsewhere) pulls
the client forward.

Because the deploy message normally arrives within ~1s (the server's 1s
inter-game pause plus processing) and the poll's first tick is at 2s, the happy
path sends **zero** extra traffic; the poll only ever fires when something went
wrong. It also transparently covers the classic (non-deploy) rematch's own
single gs=true broadcast.

This is a client-only change and needs no CSS/templ rebuild (`lio-game.js` is
served straight from `cmd/lio/static`).

## Race #2 — `SubmitDeploy` could wedge the WS read loop at the phase boundary

**What.** `SubmitDeploy` (`room/room.go`) is invoked from a client's WS read loop,
which processes that client's messages serially — so it must never block. It
guards on `State()==StateDeploy`, but that guard is necessary-not-sufficient:
`handleDeploy` stops reading `deployChannel` the instant it has both arrangements
and enters `deployAndStart`, yet the room stays in `StateDeploy` until
`deployAndStart` fires `EventDeployComplete` near its end. A submission landing in
that window (a duplicate, a late auto-submit from a throttled tab, a malformed
retry) passes the guard and finds no reader.

With the old unbuffered channel and a plain blocking send, the read loop would
then park on `deployChannel <- deploy` until the room closed — freezing that
client's subsequent moves and pings and leaking the goroutine. This is the deploy
analogue of the `moveChannel` wedge documented in
`MATCH_ROOM_ARCH_REVIEW.md` finding #3.

**Fix (server).** Two defenses combine so a straggler is dropped cleanly:

- `deployChannel` is **buffered to `deployChannelBuffer` (2)**. Two human players
  each submit exactly one arrangement per phase (the client's `deployConfirmed`
  flag guards re-sends) and a bot never uses the channel, so two slots always hold
  the legitimate load — a real arrangement is never dropped by the buffer being
  full mid-collection.
- The send is **non-blocking** (`select { case send: case <-r.done: default: }`).
  During normal collection `handleDeploy` is parked on its select and the buffer
  has room, so sends succeed; only an out-of-window straggler hits the `default`
  and is dropped (the client resyncs via race #1's poll / the reveal).

This mirrors the existing `controlChannel` design (buffered + non-blocking send in
`RequestRematch`). The test helper `driveToDeploy` was updated to build the
buffered channel so it stays in lockstep with production.

## Race #3 — a rematch click can beat the FSM into `StateGameOver`

**What.** `tryGameOver` broadcasts the game-over message — which lights up the
client's rematch button — a beat *before* the routine fires the FSM transition
into `StateGameOver` (`tryGameOver` broadcasts, returns the event; the caller in
`handle_03_game_ongoing.go` fires it afterward). The old `RequestRematch` guard was
a bare `if r.State() != StateGameOver { return }`, so a click that landed in that
sliver — while `State()` still read `StateGameOngoing` — was silently dropped. The
player sees "Waiting…" forever and the room can hang out the entire rematch window
on an agreement it never recorded. This is the "game-end vs button-click timing"
hazard directly.

A secondary hazard: `controlChannel` is buffered at 2 and `RequestRematch` drops
on overflow. Two human players clicking once each fit exactly, but a control
message left buffered from a *finished* game-over (e.g. a duplicate click) could
be misread as agreement in the *next* game-over.

**Fix (server), two parts:**

- **Widen the accept window to the decided outcome.** `RequestRematch` now returns
  early only when `State() != StateGameOver` **and** `GameState() == NoOutcome`.
  The terminal outcome is already set by the time any client can see the game-over
  message, so a click in the pre-transition sliver is accepted and — because
  `controlChannel` is buffered — held until `handleGameOver` starts and consumes
  it. A fresh post-rematch game reports `NoOutcome`, so this never accepts a stray
  click outside a real game-over. (The abandon path decides the game then goes to
  `StateRoomOver`; an early click there is harmlessly left in the buffer, never
  read, and GC'd with the room.)
- **Drain stale controls at the game boundary.** After a successful rematch reset,
  `handleGameOver` calls `drainControlChannel()` — a non-blocking sweep that
  discards any control left over from the finished game so it can't be replayed as
  a phantom agreement in the next one. Only the room routine touches the channel
  between games, so the drain is race-free; `Cancel` controls are only produced in
  `StateWaitingForPlayers`, so nothing meaningful is ever discarded here.

## Files touched

- `cmd/lio/static/lio-game.js` — race #1 resync poll (`startRematchResync` /
  `stopRematchResync`, wired into the rematch click, `hideResult`, and the
  room-over branch of `handleGameOver`).
- `room/room.go` — race #2 (`deployChannelBuffer`, buffered `deployChannel`,
  non-blocking `SubmitDeploy`) and race #3 (widened `RequestRematch` guard,
  `drainControlChannel`).
- `room/handle_04_game_over.go` — race #3 drain on rematch reset.
- `room/room_deploy_test.go` — test helper channel now buffered to match prod.
- `room/room_deploy_rematch_test.go` — regression coverage (below).

## Testing

`go build ./...`, `go vet ./room/...`, and `go test ./room/ -race` all pass. New
regression tests in `room_deploy_rematch_test.go`:

- `TestRequestRematchDecidedOutcomeWindow` — a click is dropped while the game is
  undecided but accepted once the outcome is decided even with `State()` still
  `StateGameOngoing` (race #3 window).
- `TestRequestRematchRejectsNonPlayer` — the seated-player guard still holds under
  the widened window.
- `TestSubmitDeployNeverBlocks` — more submissions than the buffer holds, with no
  reader, all return promptly (race #2 non-wedge).
- `TestSubmitDeployDropsOutsidePhase` — a submission outside `StateDeploy` is
  dropped, not enqueued.
- `TestDrainControlChannel` — buffered controls are swept; draining an empty
  channel is a no-op.

## Known limitations / not addressed

- **Bot deploy games.** The scope here is human-vs-human. The bot path adds an
  auto-rematch goroutine (`handle_04_game_over.go`) that also feeds
  `controlChannel`; `drainControlChannel` is safe there (it runs just before the
  goroutine is released via `gameOverDone`) but the bot-specific stale-control and
  double-send interactions were not exhaustively re-audited.
- **Deploy submission under sustained tab throttling.** If a backgrounded tab's
  countdown is throttled so far that its auto-submit misses the server's 30s
  deploy timer, the arrangement is still lost to the standard-ordering auto-fill.
  The resync poll (race #1) recovers the *view* promptly on refocus, but a
  genuinely late arrangement is by design superseded by the auto-fill.

---

# Follow-up findings — game identity & residual wedges

A second audit (prompted by continued "stuck after both clicked rematch" and
"stuck after confirming deployment" reports) found that the race #1 resync poll
could not actually recover several of the cases it was built for, plus four
adjacent hazards. Root cause common to the big ones: **the client's staleness
guards dropped the very messages the poll retrieved.** Board snapshots carried
no game identity, `a:0` responses never set `gs`, and the client's heuristics
(`gs` flag + ply monotonicity) all break across a game boundary — so a client
that missed the single game-start broadcast could never be pulled forward by
any later snapshot. All fixed; summary below.

## F1 — the resync poll couldn't recover a missed classic-rematch start

`HandleMove`'s `a:0` branch returns `CurrentGameStateMessage(true, false)` —
`gs` is always **false** on a poll/reconnect response (race #1's claim that "a
game-start response drives the gs=true path" was wrong). A client that missed
the classic rematch's one `gs=true` broadcast dropped every poll response via
the `rematchRequested && !gs` guard, and would have dropped them anyway via the
ply-regression guard (a fresh game's ply is lower than the finished game's).
Refresh-only wedge. Deploy variants were saved only because `a:0` during
`StateDeploy` returns a `'d'` message.

**Fix:** game identity on the wire. `MovePayload` gained `GameID` (`d.i`,
always set from `r.game.ID` in `currentGameStateMessageLocked`). The client
tracks `currentGameID`; any board state whose id differs from the tracked one
is handled as a game start (`newGame` in `handleMove`) — reset ply tracking,
`hideResult`, `exitDeployMode` — regardless of `gs`. Every snapshot (poll
response, reconnect, ordinary move broadcast) is now a valid recovery vector
for a missed start. The first id after a page load is adopted silently.

## F2 — a missed deploy reveal permanently wedged the client

After `confirmDeploy` the only exit from deploy mode was the one `gs=true`
reveal broadcast (`deployAndStart`). Miss it and: no poll was running (the
rematch poll stops when `enterDeployMode` runs `hideResult`), every later move
broadcast was `gs=false` → dropped by the `deployMode` guard, and a reconnect's
`a:0` during `StateGameOngoing` was also `gs=false` → dropped. Notably
`Socket.Enqueue` drops the whole connection on a full send buffer, so "missed
the reveal" is a designed-in occurrence — and the forced reconnect *still*
couldn't recover. This was the reported "confirm deployment freezes" symptom.

**Fix:** covered by F1's game-id mechanism — the reveal and every subsequent
snapshot carry the new game's id, so the first one to arrive exits deploy mode.

> **Correction (2026-07):** this claim had a gap — the id comparison required a
> *non-null prior* id, which a bot room's first deploy never has, so the F2
> wedge survived for exactly that case (and the first dropped snapshot then
> poisoned the tracker, making it permanent). See the third audit below (G1).

## F3 — the poll and the game-over reconnect branch fought each other

While A waited for B's rematch click, each 2s poll tick hit `handle_move.go`'s
`StateGameOver` branch and got the full game-over payload again →
`handleGameOver` → `showResult` re-ran: notification sound replayed every 2s,
and `showResult` reset `rematchRequested = false` + buttons to default —
silently un-clicking A's sent request and disarming the stale-board guard. A
regression from composing two individually-correct fixes.

**Fix (client):** `handleGameOver` now treats a game-over for the game already
showing (`gameOver && result-show`, and not a room-over notice) as a repeat:
retime the countdown to the server's authoritative remaining window, update the
score, and return — no sound, no UI reset.

## F4 — a lost deploy submission was never retried

`confirmDeploy` latched `deployConfirmed = true` regardless of whether the send
succeeded. A submission lost on a half-open socket left the server waiting out
the full 30s autofill; on reconnect the server's `DeployStateMessage` truthfully
reported `Confirmed:false`, but `enterDeployMode`'s re-entry branch ignored it.

**Fix (client):** the re-entry branch reconciles: `deployConfirmed && !d.cf` →
clear the latch and resend the current arrangement. Re-entry is only driven by
`DeployStateMessage` responses (which carry truthful `cf`), so this cannot
misfire on the phase-start broadcast.

## F5 — deploy stragglers leaked across phases

`deployChannel` (buffered 2) was never drained between phases. A straggler that
landed after `handleDeploy` stopped reading (the race #2 window) was consumed as
a legitimate submission in the *next* deploy phase — attributed to the sender's
post-flip color, pre-filling the phase with last game's arrangement (two
stragglers could complete the phase before either player deployed).

**Fix (server):** `drainDeployChannel` (mirror of `drainControlChannel`), run in
`handleGameReady` **before** `EventStartDeploy` fires. Placement matters: at
that point `SubmitDeploy`'s state guard rejects all new sends, so the buffer can
only hold stragglers. Draining inside `handleDeploy` instead was tried and
reverted — it raced (and discarded) real submissions that legitimately buffer
between the FSM transition and the handler starting.

## F6 — a stale DeployStateMessage could re-enter deploy mode mid-game

`HandleMove`'s `State()==StateDeploy` check races `deployAndStart` (the room
stays in `StateDeploy` until `EventDeployComplete` fires near its end): a
deploy-state message built from the already-cleared fields (zero seconds, no
locks) delivered after the reveal pushed a client back into deploy mode over a
live game — an F2-style wedge.

**Fix (server):** `DeployStateMessage` returns nil once `deployDeadline` is
zero (cleared under `stateMu` by `deployAndStart` before the reveal), and
`HandleMove` falls through to the live board state.

> **Correction (2026-07):** this fix originally claimed the residual sliver
> (message built mid-phase, delivered after the reveal) "self-heals via F1".
> It does not: once the client has processed the reveal, re-entering deploy
> mode leaves it covering the very game every subsequent snapshot describes,
> so no id can ever read as new — a *permanent* wedge. See G3 below.

## F7 — opponent-return silently un-clicked a sent rematch request

`handleRematchUpdate`'s `ol:false` branch reset `rematchRequested = false`
while the server still held the recorded agreement — UI desync plus a disarmed
stale-board guard.

**Fix (client):** on opponent return, restore `setRematchButtonsPending()` when
`rematchRequested` is set; only offer the rematch afresh when it isn't.

## Hardening — SendMove could park a WS read loop

`SendMove`'s only guard was `!= StateWaitingForPlayers`, but `moveChannel` is
unbuffered and only read in `StateGameReady`/`StateGameOngoing`. A move landing
in any other state (deploy, game-over window) — e.g. one in flight as the game
ended — parked the client's WS read loop on the send until the room closed,
freezing that client's *subsequent* messages: the rematch click, deploy
submission, and pings (recovery only via the stale-socket ping timeout). Worse,
a send parked across a rematch boundary would be received by the next game's
reader and — since client moves carried no `GameID` — applied to the new game
if coincidentally legal.

**Fix (server):** `SendMove` allowlists `StateGameReady`/`StateGameOngoing`,
drops moves for an already-decided game (the race #3 sliver), and stamps client
moves with the current game id so a send that still parks across a boundary is
rejected by `makeMove`'s existing staleness guard.

## Files touched (follow-up)

- `www/ws/proto/proto.go` — `MovePayload.GameID` (`d.i`), version bump.
- `room/room.go` — game id in `currentGameStateMessageLocked`; hardened
  `SendMove`; `drainDeployChannel`.
- `room/handle_02_game_ready.go` — deploy-channel drain before
  `EventStartDeploy`.
- `room/handle_02b_deploy.go` — `DeployStateMessage` nil once the phase ends.
- `www/ws/handlers/handle_move.go` — nil fallthrough to board state.
- `cmd/lio/static/lio-game.js` — `currentGameID`/`newGame` in `handleMove`
  (F1/F2), repeat-tolerant `handleGameOver` (F3), deploy-confirm reconcile
  (F4), opponent-return pending restore (F7).
- `room/room_resync_test.go` — regression coverage: game id present and
  changing across a game swap; `SendMove` non-blocking in deploy/game-over and
  in the decided-but-not-transitioned sliver; game-id stamping;
  `DeployStateMessage` nil after the phase; `drainDeployChannel`.

`go build ./...`, `go vet ./room/... ./www/...`, and `go test ./room/ -race`
all pass.

---

# Third audit — game identity gaps, deploy re-announce, rematch reconcile

A third adversarial pass (prompted by "bot deploy games hang after both sides
confirm" and then "human-vs-human deploy/rematch still hangs") found that the
follow-up's game-identity mechanism (F1/F2) had blind spots that reproduced
exactly the wedges it was built to fix, that the deploy phase-start remained
effectively single-shot for anyone without a poll running, and that the
rematch click was the last critical action in the protocol with no
reconciliation. All fixed; summary below.

## G1 — F2's recovery required a prior game id, and dropping poisoned it (the bot wedge)

`handleMove`'s new-game test was `gs || (gid && currentGameID && gid !==
currentGameID)` — it can never fire while `currentGameID` is null. A client
whose only pre-deploy server message was a deploy-state message has exactly
that: in a **bot room** the human's own socket connect is what triggers
waiting → ready → deploy, so the connect-time `a:0` is answered with
`DeployStateMessage` (which carried no id) and game 1's deploy always began
with `currentGameID === null`. If the single `gs=true` reveal was then lost
(mobile backgrounding half-opens the socket; a stalled write or full send
buffer drops the connection server-side with the reveal still queued), the
reconnect's board-state response could never read as new — and worse,
`handleMove` adopted `currentGameID = gid` *before* the deploy-mode guard
dropped the message, so every later snapshot matched the tracked id forever. A
permanent "waiting" overlay with both lock indicators shown: the reported bot
symptom. Bots also close the recovery window humans leave open — the bot
confirms instantly, so the phase ends the moment the human confirms and a
reconnect always lands *after* it (`DeployStateMessage` can no longer help).

**Fix (client):** deploy-phase reveal recognition now uses a baseline captured
at phase entry — `deployPriorGameIDs`, the set of every id known to predate
the phase — instead of requiring a non-null `currentGameID`; while in deploy
mode, any board state whose id is outside the set is handled as the reveal
(an empty set matches any id, which is correct: the only game state that can
follow a deploy phase is the deployed game). The id is no longer adopted when
the deploy guard drops a message. A deploy resync poll (`startDeployResync`,
the rematch poll's analogue) runs from confirm until `exitDeployMode`, so the
recovery response actually arrives without waiting for a reconnect.

## G2 — the empty-baseline rule could false-exit the phase

With an empty baseline, *any* id reads as the reveal — including a stale
pre-deploy snapshot (the placeholder game) delivered just after the `'d'`
message. The player would silently lose their arrange window and eat the 30s
autofill. And during a **rematch** deploy there are *two* stale ids in play:
the finished game the client tracked and the fresh placeholder the room
swapped in at agreement (an id the client may never have seen a snapshot of),
so no single-id baseline can cover both.

**Fix (server + client):** every outbound deploy message (`deployMessage`,
`lockMessage`, `DeployStateMessage`, `deployAnnounceMessage`) now names the
pre-deploy game it supersedes (`DeployPayload.GameID`, `d.i`;
`DeployPayloadVersion` 2). The client's baseline is
`[d.i, currentGameID].filter(Boolean)` — server-authoritative even when the
client never saw a board state, and covering both rematch-era stale ids.

## G3 — a stale deploy-state after the reveal was a *permanent* wedge

F6's residual sliver — a `DeployStateMessage` built mid-phase but delivered
after the client processed the reveal — re-enters deploy mode over the live
game. Contrary to F6's claim it does **not** self-heal: every subsequent
snapshot carries the id of the very game the client is now blind-covering, so
nothing can ever read as new. The in-phase resync poll (G1) raises `a:0`
traffic during the phase, so this window deserved closing rather than odds.

**Fix (client):** stale-phase rejection keyed on the new `d.i`: a deploy
message arriving while not in the phase, with no game-over showing, whose id
differs from `currentGameID` describes a phase this client has already moved
past and is dropped. Legitimate entries still pass — a rematch phase follows a
processed game-over (`gameOver` true), and a page reload into a live phase
arrives with `currentGameID` unset. (Trade-off: a spectator that missed the
game-over sees the blind phase late — at the reveal — rather than risking the
wedge.) Lock updates (`lk`) outside the phase are likewise dropped instead of
un-hiding the indicator over a live board.

## G4 — the phase-start was single-shot for anyone without a poll

Only rematch-clickers (and, after G1, post-confirm players) run a resync poll.
A player who missed game 1's `'d'` — e.g. an H2H joiner, whose connect is what
triggers the phase — sat on the placeholder board **with legal moves
rendered**, recovering only by accidentally interacting (the move-ack
reconcile's `a:0`) or by socket-watchdog reconnect, else eating the 30s
autofill with their arrangement lost. The same unprotected state reappears if
a rematch-poll tick lands in the 1s agreement pause (the fresh placeholder
reads as a new game: the poll stops and the placeholder renders live).

**Fix (server + client):** `handleDeploy` re-broadcasts the phase every
`deployAnnounceInterval` (2s): remaining seconds, player ids, both sides'
locked flags, and the pre-deploy game id (`deployAnnounceMessage`). Clients
not in the phase are pulled in within one interval; clients in it treat the
announce as an idempotent refresh. The announce carries no per-recipient
`cf`/`o` (those stay unicast in `DeployStateMessage`), so the client's
lost-confirm reconcile (F4) now keys on "no `cf` **and** own color not locked"
(`lw`/`lb` are truthful on every announce) — which also means a lost confirm
is now detected and resent within ~2s without any client poll.

## G5 — the rematch click was the last unreconciled critical action

Moves have the pending/ack reconcile; deploy confirms have `cf` (F4); a
rematch click had nothing: `requestRematch` sends one frame (ignoring
`send()`'s result), latches `rematchRequested`, and the resync poll it starts
only re-fetches state — state that carried **no agreement info**
(`GameOverPayload` had no per-seat fields, and `GameOverStateMessage` builds
the same payload). A click lost on a half-open socket meant: requester shows
"Waiting for opponent" forever, the server never recorded it, the opponent
never saw the `'ru'` request signal (itself single-shot), and the 30s window
lapsed. The reported H2H rematch hang.

**Fix (server + client):** `GameOverPayload` gains per-seat recorded
agreement (`RematchWhite`/`RematchBlack`, `rqw`/`rqb`, from
`player.Agreement.AgreedBy`), so every game-over payload — including the
repeats the poll receives and the reconnect state — carries live truth. The
client's `reconcileRematchAgreement` (run from `handleGameOver`'s repeat
branch and after a fresh non-room-over result) resends the click while the
server shows our seat un-agreed, restores the pending UI + poll when the
server holds an agreement this client forgot (page reload), and surfaces the
opponent-wants indicator when their seat is agreed — recovering a missed
`'ru'` too.

## Files touched (third audit)

- `www/ws/proto/proto.go` — `DeployPayload.GameID` (`d.i`),
  `DeployPayloadVersion` 2; `GameOverPayload.RematchWhite/RematchBlack`
  (`rqw`/`rqb`).
- `player/agreement.go` — exported `Agreement.AgreedBy`.
- `room/handle_02b_deploy.go` — game id stamped on all deploy messages;
  `deployAnnounceMessage` + announce ticker in `handleDeploy`.
- `room/deploy.go` — `deployAnnounceInterval`.
- `room/room.go` — agreement fields in `buildGameOverMessageLocked`.
- `cmd/lio/static/lio-game.js` — `deployPriorGameIDs` baseline + no
  id-adoption on deploy-guard drops (G1/G2), deploy resync poll (G1),
  stale-`'d'` + out-of-phase `lk` rejection (G3), announce-aware confirm
  reconcile (G4), `reconcileRematchAgreement` (G5).
- `room/room_resync_test.go` — regression coverage: pre-deploy id on every
  deploy message and a fresh id on the deployed game; announce content (locks,
  remaining seconds, no per-recipient fields); the phase completing with the
  announce ticker running; per-seat agreement in the game-over payload.

`go build ./...`, `go vet ./room/... ./www/... ./player/...`, and
`go test ./room/ ./player/ ./channel/... -race` all pass.

---

# Fourth audit — game identity on the game-over payload

The last message in the game-boundary protocol still carrying no game identity
was the game-over itself. `MovePayload` (F1) and `DeployPayload` (G2) both name
the game they describe; `GameOverPayload` did not, so a result could only be
keyed by the client's cache.

## H1 — a stale game-over could land on the next game

`GameOverStateMessage` returning nil once the game is reset closes most of the
window, but not all of it: a payload **built** just before the reset and
**written** after the new game's broadcast still describes the finished game.
The client had no way to tell — so it would re-raise the old result card over a
live board, and apply the finished game's `sc`/`h` under the *new* seat colors
(the seats flip at the boundary; see the seat-color cache invariant), inverting
the score chips and the match timeline.

It is narrow — sub-millisecond, and a 2s resync-poll tick has to land inside it
— but it is exactly the hazard F1/G2 were built for, and both fixes were the
same shape.

**Fix (server + client).** `GameOverPayload.GameID` (`gi`), set from `r.game.ID`
in `buildGameOverMessageLocked`, so every live finish, resync repeat, and
reconnect state names its game; `GameOverPayloadVersion` 2 rides the message.
`handleGameOver` drops any payload whose id is not the game the client is
tracking. Two deliberate exemptions: a payload with **no** id is a bare
room-closing notice (`handleRoomOver`, the mid-match forfeit) that describes no
game and is always honored, and an **unset** tracker adopts the id rather than
dropping (nothing to compare against yet).

## H2 — the id alone cannot catch a stale result during a deploy phase

The client's tracked id only advances at the deploy **reveal**, so throughout a
blind arrange phase it still holds the *previous* game's id — and a stale
game-over for that game passes the H1 test unchanged. Worse, `enterDeployMode`
runs `hideResult`, so the payload misses the repeat branch and takes the full
path: the finished game's card is raised over the arrange board.

**Fix (client).** `handleGameOver` drops any non-room-over result while
`deployMode`/`deploySpectating` is set. A deploy phase means the next game is
already being arranged, so a result for the game before it is stale by
construction. Room-closing notices still pass — a player can leave mid-phase.

## The interlude handshake (feature, same protocol shape)

An undecided race-to match pauses (`matchInterludeWindow`, 5s) and then starts
the next game. Either player may now skip the rest of that pause; the next game
starts early only once **both** have. The wiring reuses every convention above:

- `message.NextGame` control + `Instance.RequestNextGame`, whose accept window
  mirrors `RequestRematch`'s decided-outcome guard (the game-over broadcast that
  shows the button precedes the FSM transition), narrowed to an undecided match.
- `handleMatchInterlude` records the seat in `r.nextGame` (a `player.Agreement`,
  reset with the game in `resetForNextGameLocked`), broadcasts the pair via
  `proto.NextGamePayload` (`ng` tag, stamped with the finished game's id so a
  frame arriving after the colors flip is dropped), and after
  `nextGameReadyBeat` calls the same `advance()` the deadline uses.
- Reconciliation, as for every other critical action: `GameOverPayload`'s
  `NextWhite`/`NextBlack` (`ngw`/`ngb`) ride every mid-match payload, so the
  interlude's resync poll resends a click the server never got and a reload
  restores a ready state this client forgot. Readiness is in the room snapshot
  (`NextGameWhite`/`NextGameBlack`) like the rematch agreement.

## Files touched (fourth audit)

- `www/ws/proto/proto.go` — `GameOverPayload.GameID` (`gi`),
  `NextWhite`/`NextBlack` (`ngw`/`ngb`), `GameOverPayloadVersion` 2;
  `NextGamePayload` + `NextGameTag`.
- `www/ws/proto/proto_next_game.go` — marshal/broadcast helper.
- `www/ws/proto/proto_game_over.go` — stamp the proto version.
- `message/room_messages.go` — `NextGame` control type.
- `room/room.go` — `nextGame` agreement, `RequestNextGame`, game id +
  readiness in `buildGameOverMessageLocked`.
- `room/handle_04_game_over.go` — `nextGameReadyBeat`, readiness handling and
  the early advance in `handleMatchInterlude`, reset in
  `resetForNextGameLocked`.
- `room/persist.go` — readiness in the snapshot.
- `www/ws/handlers/handle_room.go` — the `ng` control frame.
- `cmd/lio/static/lio-game.js` — game-id + deploy-phase guards in
  `handleGameOver` (H1/H2); the interlude block (`renderMatchContext`,
  `renderNextGameReady`, `requestNextGame`, `reconcileNextGameReady`,
  `handleNextGame`, `startNextGameTransition`); `setRailNextGameMode`, which
  lends the rail's Rematch button to the interlude (a rematch means nothing
  between games, and the rail is the only way to ready up once the result card
  has been dismissed for board review). While lent, the button is excluded from
  every shared rematch state helper via `rematchControls()` — otherwise
  `setRematchButtonsDefault` would relabel it straight back — and the one click
  listener routes on `dataset.mode` instead of a second handler.
- `view/components.templ`, `view/app.css` — the match block (leading the score,
  above its rule), ready chips, the full-width "Next game" action, and the
  `.result-starting` handoff fade. The mid-match card offers *only* the next
  game: Home and "Analyze board" are hidden until the match is decided (or the
  room closes), so a race is never abandoned by a stray tap on a card that
  reappears every few games.
- `view/app.css`, `cmd/lio/static/lio-game.js` — the mobile stack reorder split
  off `.analyzing` (which now only means "the game is over") onto `.reviewing`,
  entered via `enterReviewLayout` when the player actually starts reviewing.
  Between games the result card covers the board for the whole interlude, so
  reordering underneath it only made the timeline — which had just gained the
  finished game — drop below the move list and come back seconds later.
- `room/room_next_game_test.go` — regression coverage: the game id on live and
  resync payloads and its change across a boundary; recorded readiness on the
  payload; `RequestNextGame`'s guards including the decided-outcome sliver;
  both-ready advancing early; one-ready not advancing; a stray rematch control
  ignored mid-match.

`go build ./...`, `go vet ./room/... ./www/... ./message/...`, and
`go test ./room/ ./player/ ./www/... -race` all pass. Verified end to end in a
headless browser: two seats through a race-to-3 deploy match — the interlude
card's race context and match-point note, one seat's check crossing to the
other, both checks handing off through the fade into the next deploy phase, a
mid-interlude reload restoring the ready state, and an injected stale
game-over dropped instead of re-raising the card.

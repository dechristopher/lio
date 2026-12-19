I've now traced the full room lifecycle — the owning routine() goroutine, the external caller paths (WS read loops, Fiber HTTP handlers, the engine dispatcher), and the clock/channel internals. Here's the comprehensive audit.

The core architectural problem

The whole design rests on an unstated invariant: "the room routine goroutine exclusively owns r.game, r.players, r.params, and the clock." That invariant is violated everywhere. Instance has no mutex, yet its mutable state is read and written from many goroutines concurrently:

- The routine (one goroutine) mutates r.game via makeMove, swaps r.game on rematch, mutates r.players/r.params via flipBoard.
- WS read loops (one goroutine per connection — both players plus any spectators) call CurrentGameStateMessage, Game(), GameState(), GenTemplatePayload — all reading r.game/r.players/the clock directly and synchronously.
- HTTP handlers (Fiber's pool) call Join (which writes r.players and r.game.White/Black), Cancel, HandlePreGame, IsReady.

So every move (routine calls r.game.Move() at room.go:512) races against any client doing a board-state request (HandleMove a==0 → CurrentGameStateMessage → r.game.OFEN()/Position()/LegalMoves() at room.go:433-458). The octad library caches validMoves and isn't concurrency-safe, so this is a genuine read/write data race on every game under spectator/reconnect load. go test -race or production load will surface it. This is the most likely cause of "matches suddenly fail."

Everything below is a specific instance or an independent bug. I've ordered by severity.

---
Critical (can hang or crash)

1. [DONE] rooms global map is unsynchronized — can crash the entire server

room.go:46 — rooms is a plain map. Written in Create (rooms[r.ID] = r, room.go:173, plus the for rooms[roomId] != nil probe at 123) from HTTP goroutines, deleted in cleanup (room.go:241) from the routine goroutine, read by Get/Count from everywhere. Concurrent map read+write is a hard Go runtime panic (fatal error: concurrent map read and map write) — and a fatal error, unlike a panic, is not recoverable by the recover() in the routine or WS handler. One unlucky interleaving takes down the whole process and every active match with it. The // TODO sync.Map at room.go:172 is the fix; do it.

2. [DONE] Clock flag-on-own-move → permanent deadlock of the room routine

clock/handler.go:36-39: in the Flip path, if the player flags on the very move they just made, handleCommand calls c.Stop(true, false) and return true — without ever sending the flip ack (c.ackChannels[c.turn] <- true at line 54 is skipped). Meanwhile:
- The room routine is blocked in flipClock (room.go:585-591) on <-ackChannel, which will never be written.
- The clock goroutine is blocked in Stop on c.StateChannel <- c.State(false) (clock.go:230), which the routine would normally drain in handleGameOngoing's select — but it can't, because it's stuck in flipClock.

Classic two-goroutine deadlock. The game freezes permanently; both players sit forever. It's timing-dependent (usually the flagTimer fires first and handles flagging through the clean StateChannel path while the routine is in its select), but a move landing right at the flag boundary hits it. Fix: the flagged branch must still release the ack (or flipClock must select on ack and a closed/timeout signal).

3. [DONE] SendMove blocks forever on the unbuffered channel outside the two consuming states

room.go:425-430 only guards r.State() != StateWaitingForPlayers. But moveChannel is unbuffered and only read in handleGameReady/handleGameOngoing. A move that arrives during StateGameOver (up to the 30s rematch window), during StateRoomOver/cleanup, or in the gap while tryGameOver runs blocks the sender forever. Because WS handlers run synchronously in the connection's read loop (ws.go:142), that blocked goroutine freezes the entire socket — no more pings/pongs/moves from that client — and leaks. Worse, on auto-rematch the stale move can then be delivered as the first move of the new game (it survives in the blocked send, GameID is empty so the makeMove guard at room.go:505 doesn't catch it). Fix: non-blocking send (select { case r.moveChannel <- move: default: }) or select against a room-lifetime context.Done().

4. [DONE] Cancel() TOCTOU → blocked HTTP goroutine + a started game silently killed

room.go:302-321: checks State() == StateWaitingForPlayers, then sets r.cancelled = true, then sends on controlChannel. Between the check and the send, the routine can transition to StateGameReady (second player connected). handleGameReady never reads controlChannel, so r.controlChannel <- ... (line 312) blocks the Fiber handler goroutine forever. And r.cancelled is now true, so the routine's bottom-of-loop check (room.go:224) tears the room down at the next state boundary — killing a game that just started. Fix: drive cancellation through the channel only (let the routine set the flag), and make the send non-blocking/selectable.

---
High (game-breaking logic bugs)

5. [DONE] Engine moves can be applied to the wrong game → bot games stall

requestEngineMove (room.go:559-569) builds the EngineRequest without setting GameID, so the dispatcher returns a RoomMove with GameID == "" (engine_dispatcher.go:63-71), and the staleness guard if move.GameID != "" && move.GameID != r.game.ID (room.go:505) is permanently bypassed for engine moves. A slow deep search whose result lands after a rematch/reset gets applied to the new game. Since the board flipped and the position changed, legalMove returns nil → "engine provided bad move" is logged (room.go:544) and nothing re-requests a move → the bot game stalls forever. Fix: set GameID: r.game.ID in requestEngineMove (the guard was clearly designed for exactly this).

6. [DONE] Invalid first move restarts the clock unsafely → leaked/duplicate clock goroutines

handle_02_game_ready.go:47-62: on an invalid first move it calls r.game.Clock.Reset(). Reset (clock.go:202-211) calls Stop (which closes ControlChannel/StateChannel/ackChannels) and then reallocates them — but the Start goroutine launched at line 49 is never told to exit and keeps referencing the clock. On the next move attempt Start() is called again (clock is paused) → a second clock goroutine. They now race on the same ControlChannel/ack handshake, and there's a window where the old goroutine selects on a closed channel and sends on a closed ack channel (panic: send on closed channel). Also Reset doesn't restore firstMove = true. The clock needs a real lifecycle (a done/context to stop the goroutine, or recreate the whole Clock) rather than channel-swap-under-a-live-goroutine.

7. [DONE] Unguarded *event deref on the clock-flag path

handle_03_game_ongoing.go:71-74: _, event := r.tryGameOver(...) then r.event(*event) — ignoring isOver. If tryGameOver returns (false, nil) (outcome somehow NoOutcome after the resign), this nil-derefs and panics the routine. The move path right above it (lines 43-49) correctly guards on isOver; this one doesn't. Cheap to fix, removes a crash class.

---
Medium

8. [DONE] Concurrent Join writes can corrupt the players map / double-join

Join (room.go:339-368) writes r.players[missing] and r.game.White/Black from the HTTP goroutine with no lock. Two people opening the same join link submit concurrently: both pass the joinToken check (token only rotates on the GET of the join page, NewJoinToken at 392), both pass HasTwoPlayers()==false, both write the map → fatal error: concurrent map writes, or one silently overwrites the other. Needs the room lock + a re-check under lock.

One latent, pre-existing data race remains: GetAck() reads c.turn without the mutex while          
handleCommand writes it under lock. It's benign in production because the single room routine        
serializes flips (never concurrent), and the new tests serialize via State(true). A concurrent       
room-level -race test would flag it — worth closing when the room itself gets a synchronization pass
(the broader Medium items #8/#9).

9. [DONE] r.game pointer swap on rematch races all readers

handle_04_game_over.go:80 reassigns r.game (and flipBoard mutates r.players/r.params at room.go:254-263) while WS/HTTP goroutines read r.game/r.players. Unsynchronized pointer/map mutation against concurrent reads — same root cause as the intro, but worth calling out because the swap is a particularly clean torn-read window.

10. [DONE] Bot-connectivity special-case is dead code (immediately overwritten)

handle_03_game_ongoing.go:117-124:
if r.players[color].IsBot {
connected[color] = true
}
connected[color] = channel.Map.GetSockMap(r.ID).Get(r.players[color].ID) != nil
The next line overwrites the bot assignment unconditionally. Since bots have ID == "" (player.go:15), Get("") is nil → a bot is treated as disconnected. The earlier playersConnected check (lines 86-93) uses a proper early return true, so the abandon timer won't fire during a healthy bot game — but if it does fire (human dropped), this block can resign the bot incorrectly. Should be an else.

11. [DONE] Auto-rematch goroutine can leak on the control channel

handle_04_game_over.go:19-36: the 2s goroutine sends on controlChannel. If a real rematch control already triggered EventRematchAgreed and the handler returned (now in handleGameReady, which doesn't read controlChannel), that send blocks forever and leaks. Also note the 2s auto-agree makes the 30s EventNoRematch path effectively dead — fine if intentional for test-match mode, but the leak isn't.

12. [DONE] Timer footguns in the waiting/abandon handlers

- handle_01_waiting_for_players.go: cleanupTimer is reassigned via time.NewTimer(...) in several branches (lines 44, 51) while only the final value is defer-stopped; the initial timer is 15m but resets use roomExpiryTime (5m) — inconsistent, and reassignment-without-stop leaks timer goroutines until they fire.
- handle_03_game_ongoing.go:98-111: abandonTimer is initialized non-nil (time.Hour), so the == nil branch is dead, and Stop()/Reset() without draining C is the classic time.Timer reset hazard that can produce a spurious immediate abandon. Prefer fresh timers or the drain-before-reset idiom.

13. [DONE] recordGame shallow-copies the game

room.go:677 gameCopy := *r.game shares the embedded octad.Game's slice backing arrays and the Clock pointer. storeGame then mutates the copy (AddTagPair) in a goroutine while the original may still be read by handlers during the game-over broadcast. The WaitGroup only guards the struct copy, not deep isolation.

---
Architectural recommendations

1. Give Instance a sync.RWMutex and make all state access go through it — or, more in keeping with the actor model you've already half-built, funnel every mutation and every read-for-broadcast through the routine via channels, and have handlers request snapshots rather than touching r.game directly. Right now it's neither: a single-owner actor with public methods that reach around the actor. Pick one. The cleanest minimal step: a RWMutex guarding game, players, params, cancelled, abandoned.
2. Replace the global map + manual cleanup with sync.Map (your existing TODO) — this is a server-wide crash risk, not a per-room one.
3. Make all sends into the room non-blocking and lifecycle-aware. Add a ctx context.Context / done chan struct{} to the room, and have SendMove/Cancel/the auto-rematch goroutine/the dispatcher response all select on it. No unbuffered send into the routine should ever be able to block past the room's life. This single change neutralizes findings #3, #4, #11, and the engine-response leak.
4. Give the Clock a real shutdown. A done chan struct{} closed by Stop, selected in the Start loop, so Reset/restart can't leave orphaned goroutines or send on closed channels. Fix the missing ack on the flagged branch (#2) while you're in there.
5. Tag every async result with the game/generation it belongs to. You already have the GameID mechanism — so populate it (#5). Consider a monotonically increasing generation counter on the room so any stale move/engine response from a prior game is dropped centrally rather than relying on legalMove failing.
6. Add a "-race" integration test that simulates the hot paths: two WS clients + one spectator hammering board-state requests while moves are applied, plus a rematch cycle. Almost every issue above (1, 3, 8, 9, 13, and the intro race) will trip it immediately, and it'll keep them fixed.

Want me to implement any of these? I'd suggest starting with the bundle that stops hangs/crashes: the sync.Map swap (#1), the non-blocking/context send refactor (#3/#4), the GameID fix (#5), and the clock ack fix (#2) — they're the ones that cause matches to die outright.
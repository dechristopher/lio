State Persistence & Multi-Instance Scaling — Architecture Design

How it works today

All room and game state is process-local. Rooms live in a `sync.Map` (room/room.go); each room is an actor goroutine (the `handle_0N_*` FSM states) whose mutable state is guarded by `stateMu`. The clock is a live goroutine doing wall-clock deadline math (`clock/`), WebSocket tracking (`channel.Map`) and the event bus (`asaskevich/EventBus`) are in-process, and the only durable artifact is the finished-game PGN archived to MinIO (`store/`). A restart — every deploy — kills every live game, every open challenge, and every race-to match, and clients reconnect into a 404'd room.

Deployment is docker-compose on a single host behind a Cloudflare tunnel (deploy/docker-compose.yaml; Fly is retired). The compose file already carries a commented-out `redis:7-alpine` service with AOF enabled — the carveout this design fills in. `stop_signal: SIGINT`, `stop_grace_period: 5s` today.

The prerequisites this design leans on all exist already: rooms have a `done` lifecycle channel and small-critical-section `stateMu` discipline, async results carry GameID staleness guards, `snapshot.go` established the capture-under-lock pattern, and the engine is stateless per call (`Search` takes a bare OFEN + history), so a rehydrated bot room needs zero engine state.

---
The central decision: source of truth

The room actor, on exactly one instance, is authoritative. Redis is a durability and handoff layer — never the authority.

The rejected alternative — Redis-authoritative state with stateless app instances doing read-modify-write per move — pays a network round trip + CAS contention on every move, leaves the clock's flag timer with no home, and discards the entire actor model. Every design below preserves the invariant: the hot path (parse → validate → clock flip → broadcast) touches no network beyond the WS frames themselves.

This document is structured as two layers. Layer 1 (restart persistence) is valuable alone — zero-downtime-for-games deploys on the current single instance — and builds exactly the snapshot/restore machinery Layer 2 (multi-instance) needs for failover.

---
Layer 1 — restart persistence

Decisions (locked in)

1. Restore matrix: rooms with both seats committed are restored; open challenges are not.
   - `game_ongoing` → restored mid-game (clock handling below).
   - `game_over` → restored into the game-over window (rematch window / bot analysis grace / race-to interlude), scores and match history intact.
   - `game_ready` and `deploy` → restored to the top of `game_ready` (the deploy phase re-runs from scratch; no mid-deploy partial arrangements are persisted). This matters for race-to matches: a drain landing in the between-games interlude/deploy must not void a half-played race.
   - `waiting_for_players` → dropped. A client reconnecting to a dropped room is redirected to the home page with a notice explaining the server restarted and the challenge should be recreated (uses the existing RedirectTag message the client already handles).
2. Players are never charged for the deploy. Clocks are restored to their remaining time as-of-last-flip and start paused; play resumes under a reconnect grace window (details below).
3. Storage is Redis (the compose carveout), configured like the object store: secret/env `lio_redis_addr` via `config.ReadSecretFallback`; unset in local dev ⇒ persistence disabled with a warning, exactly the `store.Up` degradation pattern. Redis runs with `appendonly yes` (AOF everysec) — sufficient durability for ephemeral live-game state. Finished games keep their existing durable home (PGN → MinIO); no second database is introduced for this feature.

Snapshot schema

One JSON document per room, written by the owning room's routine, `lio:room:{id}`:

- envelope: `v` (schema version), `savedAt`
- room: id, creator, FSM state, `public`, join/cancel tokens (not restored for waiting rooms — kept for completeness), params (`RaceTo`, `Deploy`, `Casual`, `BotTimeReserve`, `BotRandomDeploy`, embedded variant definition, custom start OFEN)
- players (per color): id, isBot, scorePoints, scoreHalf, results `[{points, color, reason}]`
- game: gameID, start time, starting OFEN (`Positions()[0]` — deploy-mode games start from an assembled position), move list (UOI strings), outcome + method (declared results — resignations, agreed draws — don't re-arise from replay and are re-applied on restore; board-derived ones do), white/black uids
- clock: per-color elapsed (ms), turn, firstMove, victor (so a flag win still reads "time" after restore)
- flags/deadlines: humanMoved, drawOffer + draw agreement, rematch agreement, rematchDeadline, nextGameDeadline (absolute times; consumed relative on restore)

The game rebuilds by replaying the move list from the starting OFEN through the octad library — small (≤ a few KB). Note the parallel-search corollary in CLAUDE.md: a replayed game carries spare slice capacity and must never be handed to the parallel engine root directly — which it never is, because `engine.Search` takes bare OFEN + history strings and rebuilds internally; the room's replayed game is only ever mutated by its own routine. The full `variant.Variant` definition is embedded in the snapshot (its `clock.CTime` fields round-trip via a Marshal/UnmarshalJSON pair) so a snapshot never dangles on a renamed variant.

Write triggers and the persister

The room routine marks itself dirty after every applied move, every FSM transition, and every score/agreement change. An async persister goroutine coalesces: marshal under `stateMu` (cheap — the capture, not the Redis write), enqueue, write behind. The move path never awaits Redis. Coalescing window ~250ms: worst-case loss on a hard crash (not a drain) is the last move or two — acceptable for a free realtime game server, and a drain flushes synchronously anyway.

Deletion: `cleanup()` (the single room-teardown path) DELs the key, so finished/cancelled/abandoned rooms never linger. TTL of 12h on every write as a belt-and-suspenders bound, with a periodic re-EXPIRE sweep for long-lived idle casual rooms.

Clock restore semantics

`clock.Clock` state is per-player elapsed time + turn + firstMove + a wall-clock `timestamp` of the last flip. Restoring needs two pieces the clock doesn't have today:

1. A restore constructor: build a paused clock with persisted elapsed/turn/firstMove (today `NewClock` always starts fresh at White/firstMove).
2. A resume path that re-bases `timestamp` to now before unpausing. This is load-bearing: `EstimateRemaining` subtracts `time.Since(timestamp)` for the side to move, so resuming with the persisted (pre-restart) timestamp would instantly charge the whole downtime to the mover — likely flagging them. Resume = `timestamp = now; Start()`. Delay-based controls restart their delay window on resume (a small free bonus to the mover; correct in spirit with "never charge for the deploy").

Resume gate: a restored `game_ongoing` room enters `handleGameOngoing` with the clock paused and the standard abandon timer armed (nobody is connected yet at boot). The clock resumes the moment both seats are connected (bots count as always-connected, so bot games resume when the human returns). Until then the mover thinks for free — bounded by the abandon timer: if a seat never returns, the existing disconnect-abandon path resigns/draws exactly as it does for a mid-game disconnect today. No new timeout machinery; the resume gate is a small addition to the existing connection-listener arm/disarm logic.

Restored `game_over` rooms re-enter `handleGameOver` with the persisted deadline: remaining rematch window if still in the future, else one `rematchDisconnectGrace` so a returning pair isn't slammed shut. The race-to interlude needs nothing: `handleMatchInterlude` already treats a lapsed `nextGameDeadline` as "check presence now, hold one grace for missing players" — restart-tolerant by construction.

Boot rehydration

Rehydration runs synchronously before the HTTP listener accepts connections (today `systems.Run()` is fired async from main — the rehydration step must complete before `www.Serve` listens, or early reconnects race the restore and get bounced to home as "room gone"). It SCANs `lio:room:*`, drops waiting-state and stale (`savedAt` > 24h) snapshots (DELing them), and reconstructs each survivor: rebuild game, restore clock paused, seat players with scores, construct the FSM in the persisted state, start the routine. Cost is milliseconds for realistic room counts.

---
The drain protocol (interstitial states during deploy)

A compose redeploy is: SIGINT to the old container → grace period → kill → start new container. Three interstitial windows exist, each with a distinct mitigation:

1. Pre-stop, write-behind lag: moves applied in memory but their coalesced snapshot not yet written. Mitigation: the drain's final synchronous flush.
2. The gap between old-container stop and new-container listening (seconds). Mitigation: nothing server-side to do — clients already reconnect with jittered capped backoff (lio.js); the drain notice below makes it visually coherent ("updating" instead of "connection lost").
3. New container up but not yet rehydrated. Mitigation: rehydrate before listening (above), plus client-side tolerance (treat the first few reconnect failures as the deploy gap, not a dead room).

"Locking" rooms — yes, but it falls out of existing structure rather than needing per-room lock machinery. Drain sequence on SIGINT:

1. Set a global draining gate. `SendMove` / `SubmitDeploy` / control senders check it and drop inbound mutations immediately (same non-blocking drop pattern they already use for wrong-state sends). From this instant no game state can change.
2. Quiesce each room (`rooms.Range`): under `stateMu`, stop the clock without publishing a flag state (`Stop(false, …)` is already idempotent and goroutine-terminating), then capture the final snapshot. The paused clock is precisely what the restore path expects — remaining time as-of-last-flip.
3. Flush all snapshots synchronously via a single pipelined Redis write, bounded by a deadline (~2s).
4. Broadcast a restart notice to every connected socket (a small new proto message): the client shows "Server updating — reconnecting…" and re-enters its reconnect loop with a short initial delay, rather than interpreting the drop as a network failure.
5. Close all sockets (1012 Service Restart), then fiber `Shutdown()`, then exit. (Fiber's Shutdown doesn't touch hijacked WS connections — the sockmap sweep in step 5 is what actually releases them.)

Target wall time well under 2s; raise `stop_grace_period` to 30s for headroom. Note the ordering: the gate (1) must precede capture (2) — after a room's snapshot is taken, nothing may mutate it, and the gate guarantees that globally without touching per-room code paths.

Because both players' clocks are frozen at step 2 and restored on the other side, and the game-over/interlude deadlines are persisted as absolutes with lapse-tolerant handlers, the deploy is invisible to game outcomes: nobody flags, nobody's rematch window silently expires, a race-to match resumes at the same score.

---
Client UX

- Restart notice (drain step 4): toast + connection indicator state; suppresses the "reconnecting" alarm styling for the expected-deploy case.
- Room gone after restore (waiting rooms, or anything dropped): the WS connect/board-state request for a nonexistent room answers with the existing RedirectTag message pointing at `/?notice=restart`; the home page renders a one-time notice ("The server was updated while your challenge was waiting — it wasn't started yet, so please create a new one."). Today a socket to a nonexistent room channel is silently accepted into an auto-created SockMap and idles forever — the redirect closes that hole too.
- Update prompt: the server knows its build identity (`config.Version` + GIT_REV revision); the page embeds the version it was rendered by. On (re)connect the server sends its version in a small hello/info message; a mismatch after a deploy shows a passive "Lioctad has been updated — refresh for the latest version" prompt. Passive because a mid-game refresh is already safe (full state resync on connect), but forcing one is hostile mid-think.

---
Layer 2 — multi-instance (design sketch; not scheduled)

With Layer 1's snapshot/restore in place, scaling out is a routing problem, not a state problem:

- Ownership leases: `lio:room:{id}:owner` = instance id, TTL-heartbeat. Every room has exactly one owner; its actor is authoritative; snapshots (Layer 1, unchanged) become the failover handoff.
- Request steering: a non-owner receiving a room request/WS upgrade must get it to the owner. On the compose deployment the cheapest primitive is an internal reverse-proxy hop (any instance proxies the upgraded socket to the owner over the compose network — the lila-ws shape, minus the protocol rewrite); with an ingress that supports it, consistent-hash routing on the room id at the edge removes even that hop. (On Fly this was `fly-replay`; the design is deliberately primitive-agnostic.)
- Failover: owner dies → lease expires → next request finds no owner → receiving instance claims (`SET NX`), rehydrates from the last snapshot, play resumes. Staleness bounded by the coalescing window.
- Cross-instance surfaces (all off the hot path): home/TV digests published to Redis per instance and aggregated by whoever renders; matchmaking/quickpair moved to Redis or routed to a designated instance; site-wide presence aggregated from per-instance digests.
- The in-process bus/channel layers stay per-instance (they only ever fan out to sockets the owner holds). A Redis pub/sub tier only becomes necessary if spectator fan-out outgrows one owner — at which point a read-only spectator relay is the incremental step, not a full edge/core split.

---
Layer 3 — accounts & durable relational game archive (roadmap; schema lands with the account system)

The long-term core: an account system and relational storage of finished games for analytics and history. This layer is deliberately *not* built yet — the schema should be shaped by the account model — but Layers 1–2 are designed so it bolts on without rework:

- Postgres is the target (the compose carveout already exists, commented out beside redis). Redis remains live-state only and is never a system of record for finished games.
- The write seam is `storeGame` (room/room.go): the single chokepoint every finished game already flows through (PGN → MinIO). The Postgres INSERT attaches there — games table roughly (game_id uuid PK, room_id, white_uid, black_uid, variant, outcome, method/reason, race-to context + per-game points, start/end timestamps, starting OFEN, move list, PGN object key). Written off the hot path exactly like the PGN put.
- Everything needed for joins already exists and is preserved by the snapshot schema: room IDs, game UUIDs, player UIDs (today's cookie identity becomes a FK to users when accounts land), per-game results with method codes (`player.GameResult`).
- Backfill: the MinIO PGN archive is fully replayable into the table later — `buildArchivePGN` embeds White/Black uids, timestamps, Result/Reason, and SetUp/FEN for non-standard starts, so history predating the table isn't lost.
- Accounts themselves (users table, auth, ratings) are a separate design; when they land, the room's player UIDs and the games table pick up FKs and the analytical surface (per-player history, openings, ratings over time) becomes straight SQL.

Implementation status (2026-07-13): the durable **games archive + move/position analytics** is BUILT (accounts still deferred). The `db` package brings up a `pgxpool` and applies embedded **goose** migrations in-process at boot (`db.Up`, a `systems.Initializers` entry beside `store.Up`; `lio_pg_dsn` secret, prod-fatal / local-degrade like store/cache). Queries are **sqlc**-generated pgx/v5 (`db/gen`, committed). `db.ArchiveGame` writes the game row + per-ply rows in one transaction at the `storeGame` seam (`room/room.go` now dual-writes PGN→MinIO + row→Postgres, off the hot path). Schema (`db/migrations/00001_init.sql`): `games` (one row/game, INT surrogate PK + UUID natural key, packed move blob, `pgn_object_key`), `positions` (deduped by octad's clock-independent `Position.Hash()`, nullable eval cache), `moves` (one row/ply — packed `SMALLINT` move via `game.PackMove`, INT surrogate FKs, position-after FK; BRIN on append-only columns, `fillfactor` tuned). The `moves`/`positions` tables are a derived, rebuildable index. An opt-in background evaluator (`lio_pg_evaluator=1`, `db/evaluator.go`) lazily fills the positions eval cache off the game path. Compose: postgres enabled in `deploy/docker-compose.yaml` (`lio_pg_dsn` secret + persistent `postgres-data` volume); local dev via `dev/dev.sh` + committed GoLand `.run/` configs. Accounts/users remain deferred — `white_uid`/`black_uid` are plain TEXT awaiting FKs. Tests: `game` packer round-trip, `db` skip-gated integration (`DEV_LIO_PG_DSN`).

Archive backfill (2026-07-14): the `backfill` package (`lio --backfill`, run-and-exit like `--health`; meant as a throwaway `docker compose run --rm lioctad --backfill`) replays the MinIO PGN archive into games/moves/positions for history predating the table. It reuses the live octad replay + `db.BuildPlies` encoding so replayed positions hash identically to live ones, and dedups/resumes on a new **UNIQUE `pgn_object_key`** (migration `00002`) via `db.ArchiveGameIfNew` (INSERT … ON CONFLICT DO NOTHING) — which both skips games already recorded live and makes a partial run re-runnable. Method is recovered from replay for board outcomes (checkmate/stalemate) and from the PGN `Reason` tag for the rest (octad's PGN decoder disables automatic-draw detection, so threefold/insufficient/25-move don't re-arise on replay); the short reason code is mapped from the `Reason` tag to match live rows. Lossy-by-nature columns default honestly: `end_ts`=`start_ts` for old PGNs (and a new **EndDate/EndTime** tag pair was added to `buildArchivePGN` so future backfills get an accurate end), room/creator/race/scores empty/zero. Tests: `backfill` classify matrix + PGN round-trip (asserts byte-identical encoding), `db` ArchiveGameIfNew idempotency.

---
Performance invariants

1. A move touches no network besides its own WS frames. Persistence is capture-under-lock (µs) + async write; Redis on the loopback/compose network is sub-ms but is never awaited on the move path.
2. Rehydration and drain are O(rooms), bounded, and happen only at process edges.
3. Snapshot size stays O(game length) — a few KB; no position-history duplication (OFENs re-derive from replay).

---
Implementation bundles

- Bundle 1 — snapshot/restore core (no Redis dependency): clock restore-constructor + resume re-basing, game rebuild-by-replay, player score serialization, room capture/rehydrate incl. the resume gate and restored game-over windows, round-trip + resume unit tests. Storage behind an interface so the core is testable in-memory. — DONE (see status below)
- Bundle 2 — Redis store + persister: vendored go-redis, `lio_redis_addr` config + local-dev degradation, coalescing write-behind persister wired to the room routine's dirty points, key TTLs + cleanup DEL, boot rehydration ordered before the listener, compose redis service + grace-period bump. — DONE (see status below)
- Bundle 3 — drain: global gate, quiesce+flush coordinator on SIGINT ahead of fiber Shutdown (calls the existing `room.FlushSnapshots`), 1012 socket sweep. — DONE (see status below)
- Bundle 4 — client UX: restart notice handling, room-gone redirect + home notice, version hello + update prompt. — DONE (see status below)

Implementation status

- Bundle 1: DONE (builds, vets, and passes clock+room suites under -race). `clock.Snapshot`/`clock.Restore`/`Clock.Resume` (clock/clock.go) restore a paused clock and re-base the flip timestamp on resume (Resume also re-arms the flag timer for the side to move — Start's primer only checks once); `EstimateRemaining` now reports exact remaining while the clock is paused (also fixes the pre-existing cosmetic post-Stop drain in game-over payloads). `game.RestoreOctadGame` (game/game.go) rebuilds by replay from the starting OFEN; `reapplyOutcome` (room/persist.go) re-declares resignations/agreed draws that replay can't reproduce. `player.Player.Snapshot`/`RestorePlayer` round-trip scores + match history. `room/persist.go` holds the versioned `PersistedRoom` schema, `Instance.Persist()` (capture under stateMu; deploy/ready normalize to game_ready, decided games to game_over), `Rehydrate()` (rebuilds the Instance, primes the FSM via `newStateMachineAt`), and `StartRehydrated()` (registers + starts the routine; kept separate so boot rebuilds every room before any runs). The resume gate lives in handle_03_game_ongoing.go (`maybeResume`): a rehydrated ongoing room enters with the clock paused, resumes on the connection-listener path once both seats are present or immediately on a move, and re-requests the engine move if the bot is to move; restored game-over rooms re-enter their window with the persisted deadline via `restoredWindow` (floored at rematchDisconnectGrace, capped at the full window), and a lapsed race interlude deadline refreshes to a full interlude. Covered by room/persist_test.go (round-trip fidelity incl. scores/agreements/draw offers, replay + declared-outcome equality, waiting-room drop, deploy normalization, lapsed-window floor, live resume-on-reconnect with downtime-not-charged assertion) and clock/clock_restore_test.go (restore math, no drain while paused, flag-after-resume, downtime not charged, CTime JSON round trip).
- Two pre-existing latent bugs surfaced by the new tests, both fixed: (1) the room test binary deadlocked on the first real clock flip because `bus.Up()` was never called — clock.handleCommand publishes bus state while holding the clock mutex and `bus.Publish` spin-waits for bus readiness; room/main_test.go now brings the bus up (production always did, via systems.Run ordering). (2) A data race between `Clock.Start`'s goroutine initializing `delayTimer` unlocked and `Stop` reading it under the mutex; the delay-timer setup moved into Start's locked section.
- Bundle 2: DONE (builds, vets, room suite green under -race with the new persister tests). Pieces: **`cache` package** (cache/cache.go) — go-redis v9 (vendored) client lifecycle; `lio_redis_addr` via `config.ReadSecretFallback` (optional `lio_redis_password`); unset/unreachable in local dev warns and disables persistence, in prod refuses to boot (store.Up's exact pattern — silently serving without snapshots would make deploys look safe while they aren't). Runtime outages after a healthy boot do *not* kill anything: failed writes are re-marked and retried on later ticks. **`cache.RoomSnapshots`** (cache/rooms.go) — the Redis store: pipelined batch SET with TTL under `lio:room:{id}`, DEL, SCAN+GET load; satisfies room's `snapshotStore` interface structurally, so the room package stays storage-agnostic and tests use an in-memory fake. **Persister** (room/persister.go) — single goroutine, 250ms coalescing tick, 15-min sweep re-marking all live rooms (TTL freshness for idle casual rooms + self-healing), 24h TTL and matching rehydration staleness cutoff; deletions ride the same loop so a teardown DELETE can never be overtaken by an in-flight write of the same room; `FlushSnapshots()` is the synchronous drain hook Bundle 3 will call. Dirty marks: top of the routine loop (every state transition), every applied move (makeMove), non-terminal in-game controls (draw offers), one-sided rematch agreements. **Boot** (cmd/lio/main.go) — `systems.Run()` is now synchronous (its smoke publish moved off-thread in systems.Up), then `cache.Up()` → `room.RehydrateAll()` → `room.UpPersister()` → `www.Serve`; rehydration strictly precedes the listener. **Deploy** (deploy/docker-compose.yaml) — redis:7-alpine enabled (AOF, healthcheck, volume), app `depends_on` redis healthy, `stop_grace_period` 5s→30s, new `lio_redis_addr` secret (file content: `redis:6379`). Tests: room/persister_test.go (trigger-path write via a real move, outage retry, forget-beats-mark ordering, RehydrateAll restoring valid + pruning stale/corrupt snapshots).
- Bundle 3: DONE. **Gate** (room/drain.go) — `draining` atomic checked at every mutation entry point: SendMove, SubmitDeploy, sendControl (resign/draw), RequestRematch, Join, Cancel, and Create (returns the new `ErrDraining`). **Drain()** — gate → freeze every room's clock (`quiesceClock`; Stop without a flag publish, idempotent) → `FlushSnapshots()`. A move that raced past the gate can no longer wedge the routine: `flipClock` now skips a *paused* clock as well as a flagged one (paused means no goroutine is consuming ControlChannel — the send would have blocked forever while holding stateMu). **Socket sweep** — `channel.CloseAll(code, reason)` WriteControls a close frame (1012 Service Restart) to every tracked connection (nil-conn safe; WriteControl is concurrency-safe with the writer goroutine) then shuts each writer down — fiber's Shutdown doesn't touch hijacked WS conns, so this is what actually releases them. **Wiring** — the www.go SIGINT handler runs `room.Drain()` → `channel.CloseAll(1012, …)` → `Shutdown()`. Tests: room/drain_test.go (gate drops every mutation type; Drain freezes + flushes; the frozen-clock makeMove wedge regression), channel/closeall_test.go. E2E-verified with the real binary: seed → boot ("restored 1 room(s)") → SIGINT ("drained 1 room(s): mutations gated, clocks frozen, snapshots flushed") → snapshot survives with fresh TTL → reboot → restored again → room page 200. A live game survives two consecutive restarts.
- Bundle 4: DONE. **Restart notice** — the drain's 1012 close code is the signal (no new proto message needed: browsers surface the code in onclose). lio.js special-cases it: connection indicator shows "updating…" (a new `lioConn` state reusing the reconnecting style), backoff resets so the reconnect is prompt. **Room gone** — a WS connect for a nonexistent room (www/ws/ws.go) now completes the handshake, sends the existing RedirectTag frame pointing at `/?notice=room-gone`, and closes — instead of the old silent close that left clients reconnect-looping forever. lio.js gained a default redirect handler (the waiting page's own handler, which also plays the ready sound, still overrides it); IndexHandler maps the query param to `Meta.Notice` and index.templ renders the one-shot explanation banner. **Update prompt** — every socket connect gets a `ServerInfoMessage` (tag `si`, `config.VersionString()`); the page carries the version it was rendered by in a `lio-version` meta tag (layout.templ); on mismatch lio.js shows a passive, dismissible "Lioctad has been updated — Refresh" toast (created client-side; Tailwind scans lio.js so its classes are in the build). Passive by design: a mid-game refresh is safe (full resync on connect) but forcing one mid-think would be hostile.

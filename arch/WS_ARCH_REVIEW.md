WebSocket Reliability & Tracking — Architecture Review

How it works today

Connection lifecycle (www/ws/ws.go): Fiber upgrades /socket/:chan or /socket/:type/:chan → connHandler resolves uid + builds a channel string (type/roomId or roomId) → registers the socket in channel.Map → runs a single read loop per connection that handles {"pi":1} pings inline and routes everything else through routes.Map[tag] by message tag.

Tracking (channel/): channel.Map is a sync.Map[channelString] -> *SockMap. Each SockMap is a map[uid] -> *Socket, where Socket = {Connection, Mutex, Type}. Writes go through Unicast/Broadcast/BroadcastEx, each grabbing the per-socket Mutex to serialize writes. A broadcastToListeners goroutine fans connection-count changes out to listeners (crowd count, room abandon-detection).

Client (lio.js + lio-game.js): one WebSocket, app-level JSON ping every 5s for latency, a separate 5s null keepalive, exponential backoff reconnect (caps at 8s), and a {a:0} board-state request on (re)connect.

The design is reasonable for "one human, one game, one tab." It has concrete bugs under reconnect/spectator load, and its core data model can't represent what multimodal needs. Below, ordered by severity.

Implementation status

- Bundle A (reliability hardening — #3, #4, #6): DONE. See the "Fixed (bundle A)" notes inline below. Builds clean, vet clean, and passes under -race; a new channel/sockmap_test.go race test now covers the tracking/listener plumbing (the channel package previously had no tests).
- Bundle B (connID-keyed multi-socket + writer goroutine + server pings — #1, #2, #5): DONE. See the "Fixed (bundle B)" notes inline. Builds/vets clean and passes under -race; channel/sockmap_test.go now exercises the multi-socket model, including a deterministic ghost-disconnect guard.
- Bundle C (client liveness + jittered backoff — #9, #10, #11): DONE. See the "Fixed (bundle C)" notes inline. Client-only (lio.js), node --check clean.
- Bundle D (envelope multiplexing + sequence numbers — #4 stream field, #12): not started. The direct multimodal enabler.

Note: the "How it works today" snapshot and the per-item problem descriptions below are the original pre-fix analysis; bundles A–C have changed several specifics (the uid-keyed map, the per-socket Mutex, the null keepalive, the 8s backoff cap are all gone). The authoritative current state is this status list plus each item's inline "Fixed" note.

---
[DONE] The core limitation: tracking is keyed by uid, one socket per user per channel

SockMap.sockets is map[string]*Socket keyed by uid (channel/types.go:13). This is the central thing to change, for two reasons:

1. [DONE] It's a correctness bug on reconnect (ghost-disconnect). Open a second tab, or reconnect before the old TCP connection is reaped:
- Track(uid, newSock) overwrites the old entry (types.go:52) — the old connection's read loop is still alive but now untracked.
- When either connection's read loop ends, its defer killSocket calls UnTrack(uid) (ws.go:101,172) which deletes whatever socket currently holds that uid — i.e. the old conn's teardown deletes the new socket.
- Net effect: a user who reconnects/refreshes can end up tracked as disconnected while holding a live socket. This directly corrupts the player-connected check (handle_03_game_ongoing.go:127,156 do GetSockMap(r.ID).Get(id) != nil), which can fire the abandon timer on a present player, and inflates/deflates crowd counts.

2. [DONE] It structurally blocks multimodal. "User X has a game stream + an audio stream + is also spectating board Y" cannot be expressed in map[uid]Socket. Today the only multiplexing is separate WebSocket connections to separate channel strings (room vs wait/ — room.go:36-43), which is coarse: separate sockets, separate SockMaps, separate read loops, no shared session.

Fix direction: key sockets by a connection identity (uid + a per-connection nonce), and store a set of sockets per uid (map[uid] -> map[connID]*Socket). Track/UnTrack operate on connID so a stale teardown can never evict a live socket. Player-presence then becomes "does uid have ≥1 live socket." This single change fixes the reconnect bug and is the foundation for multimodal.

Fixed (bundle B). SockMap.sockets is now map[uid] -> map[connID] -> *Socket (channel/types.go). Each connection gets a unique connID (config.GenerateCode(16)); Track takes a *Socket carrying its own UID/ID, and UnTrack(uid, connID) removes a single connection, dropping the uid only once its last connection goes — so a stale teardown can only ever evict itself, killing the ghost-disconnect bug. Player-presence is the new Connected(uid) helper (≥1 live connection), which replaced the GetSockMap(r.ID).Get(id) != nil checks in handle_03_game_ongoing.go. Length() now counts distinct uids (two tabs of one player no longer read as two), keeping the crowd count and the room's numPlayers==2 transition correct. Deterministic guard: TestSockMapMultiSocketPerUID asserts that dropping one of a uid's two connections keeps it present. Behavior note: a unicast to a uid now reaches all of that user's connections (every open tab) — a deliberate, desirable consequence of the model.

---
[DONE] Reliability bugs (concrete)

3. [DONE] BroadcastEx iterates the socket map with no lock (channel/common.go:51-60). Broadcast correctly holds sockMap.mut (common.go:40), but BroadcastEx ranges GetSockMap(...).sockets unlocked — and it's called on every move (room.go:724). Concurrent Track/UnTrack during a broadcast → fatal error: concurrent map iteration and map write, which is not recoverable by the recover() in the routine. Same unlocked-read flaw in SockMap.Get (types.go:73-78), called from the abandon checks.

Fixed (bundle A). SockMap.Get now reads under mut. Added SockMap.UIDs(), a mutex-locked snapshot of the tracked uids; Broadcast and BroadcastEx now range that snapshot instead of the live map (channel/common.go), so neither iterates the map concurrently with Track/UnTrack — the fatal "concurrent map iteration and map write" path is gone. Snapshotting also closed a latent self-deadlock that the original code had: the old Broadcast held sockMap.mut across the whole fan-out while Unicast's vestigial-socket cleanup re-acquired the same mutex via UnTrack. Covered by the new channel/sockmap_test.go race test (concurrent Track/UnTrack/Get/Length/UIDs).

4. [DONE] No write deadlines + broadcast holds the map lock = one dead client stalls a room. c.WriteMessage (ws.go:159, common.go:24) has no SetWriteDeadline. Broadcast holds sockMap.mut across the entire fan-out (common.go:40-46). A single half-open TCP socket (mobile drop, laptop sleep) blocks its write indefinitely → holds the room's sockMap lock → blocks Track/UnTrack/Length → new connections and disconnect handling for that whole room freeze. Head-of-line blocking on the slowest client.

Fixed (bundle A), with one bounded residual. Added channel.WriteWait (10s) and a SetWriteDeadline before every WriteMessage — in Unicast (covers all broadcasts) and the two direct writes in the ws read loop (pong + routed response, www/ws/ws.go). And per #3, broadcasts no longer hold sockMap.mut during writes (they range the UIDs snapshot), so a slow client can no longer freeze tracking/disconnect handling for the whole room. Residual: within a single broadcast the writes are still serial, so one stalled client delays the rest of that fan-out — but now bounded by WriteWait (≤10s) rather than unbounded. The per-connection writer goroutine (bundle B / target arch #1) removes even that bounded serialization by making the enqueue non-blocking and dropping slow consumers.

5. [DONE] No server-side liveness → ghost connections leak forever. The server never sets a read deadline and never sends WebSocket-level pings; it relies entirely on the client sending {"pi":1}. A client that vanishes without a TCP FIN leaves ReadMessage() (ws.go:105) blocked permanently → the socket is never untracked → it counts as a connected player/spectator indefinitely, defeating abandon detection. Standard fix: SetReadDeadline + a PongHandler that extends it, plus a server ping ticker.

Fixed (bundle B). Each connection now has a per-connection writer goroutine (Socket.WritePump, channel/types.go) that owns all writes, applies a SetWriteDeadline per write, and sends a protocol-level ping frame every PingPeriod (54s). The read loop sets a PongWait (60s) read deadline and a pong handler that refreshes it; any inbound message also refreshes it (www/ws/ws.go). A vanished client stops answering and is reaped within one interval. Because browsers auto-respond to ping frames, this needed zero client changes. The writer goroutine also deletes the per-socket Mutex and makes the outbound path non-blocking — Enqueue drops a connection whose SendBuffer (64) backs up rather than stalling a broadcast, which also removes the bounded serial-write residual noted under #4.

6. [DONE] The crowd/listener plumbing can panic on cleanup and races on the listener slice (channel/types.go):
- Track/UnTrack spawn go func(){ s.updateChannel <- s.Length() }() (types.go:53,67). Cleanup() does close(s.updateChannel) (types.go:89) — any in-flight goroutine then does send on closed channel → panic. Same for the listener channels closed in Cleanup/UnListen.
- broadcastToListeners reads s.listenChannels unlocked (types.go:146) while Listen/UnListen mutate it under mut (types.go:130,118) → data race.
- Listener sends are blocking and unbuffered (types.go:148); a slow listener backs up the whole update pipeline.

Fixed (bundle A). The plumbing was reworked in channel/types.go:
- updateChannel is now a buffered (cap-1) coalescing signal that is never closed, and Track/UnTrack post to it via a non-blocking notify() instead of spawning a goroutine per call. This removes both the send-on-closed-channel panic (nothing closes updateChannel anymore) and the unbounded per-Track goroutine spawn under connection churn.
- listenChannels is accessed only under mut, and listener channels are closed only under mut (in UnListen and Cleanup), so the broadcaster can never send on a closed channel. The broadcaster recomputes the live count under mut and does non-blocking sends.
- Listener channels are cap-1 buffered. Both consumers (handle_01_waiting_for_players.go, handle_03_game_ongoing.go) treat a receive as a wakeup and re-derive truth from the live SockMap, so coalescing/dropping an intermediate update is safe as long as one wakeup follows the last change — which the buffer guarantees.
- Cleanup is idempotent (a closed guard) and Listen after cleanup returns an already-closed channel, so ranging consumers (HandleCrowd) exit cleanly instead of blocking forever.
Covered by channel/sockmap_test.go, which tears the map down while late Track/UnTrack/notify calls race in and asserts no panic, idempotent Cleanup, and that a long-lived ranging listener exits on Cleanup.

7. Spectator count counts sockets, not spectators. CrowdPayload.Spec = SockMap.Length() (channel/handlers/crowd.go:19-23) includes both players and any duplicate tabs. The Black/White presence bools in CrowdPayload (proto.go:106-110) are never populated by HandleCrowd. Combined with bug #1, the displayed number is unreliable.

8. okOrigin substring match (ws.go:189): strings.Contains(config.CorsOrigins(), origin) accepts any origin that's a substring of the allowlist string. Use exact-match against a parsed list.

---
Client-side gaps

9. [DONE] No stale-connection detection. The client tracks latency from pongs (lio.js:170-182) but never acts on missing pongs. On a half-open socket it keeps send()-ing into the void with no onclose ever firing. It should force-close + reconnect after N unanswered pings.

10. [DONE] Backoff caps at 8s with no jitter (lio.js:113-120) → thundering herd: on a server restart every client reconnects in lockstep. Add jitter and a higher cap.

11. [DONE] Redundant keepalive. sendKeepAlive() sends null every 5s (lio.js:86-88,135-137); the server parses it, finds no tag, and drops it (ws.go:137). Dead weight on top of the real ping.

12. No resume cursor. Reconnect re-requests full board state ({a:0}, lio.js:142-144) — fine for a single board, but there's no per-channel sequence number, so anything stream-like (chat, reactions, presence events) that arrives during a disconnect is lost. Multimodal will need monotonic sequence numbers + replay-since-cursor.

---
Recommended target architecture

The throughline: decouple "who is in a channel" from "the socket I write to," and give every socket an owning writer goroutine.

1. Per-connection writer goroutine + buffered send channel. Each connection owns its socket; readers/broadcasters enqueue to a buffered channel; the writer applies SetWriteDeadline and, on a full buffer or deadline, drops the connection instead of stalling the room. This deletes the per-socket Mutex, fixes #4 and #6, and is the natural substrate for multiplexed multimodal streams. (This is the gorilla/websocket hub/client pattern.)
2. Identity-keyed tracking: map[uid] -> map[connID]*conn. Fixes #1 and #3; presence = "uid has ≥1 conn." Untrack by connID.
3. Server-driven liveness: read deadline + pong handler + ping ticker (#5). Untrack ghosts within one interval.
4. Sub-stream multiplexing within a connection. Add a stream/channel field to the envelope (proto.Message already has t/v/pv) so one socket carries game + chat + presence + future audio-signaling, routed server-side per stream. Avoids N sockets per user for N modalities.
5. Sequence numbers per channel + replay for reliable resume (#12).
6. A -race integration test that hammers connect/disconnect/reconnect + spectators while a game runs a rematch cycle. Bugs #1, #3, #6 trip it immediately. This mirrors what the room review (MATCH_ROOM_ARCH_REVIEW.md item 6) already recommends.

A pragmatic sequencing: (A) [DONE] stop the crashes/hangs — lock BroadcastEx/Get, add write deadlines, make Track/UnTrack/Cleanup panic-safe (#3,#4,#6); (B) the tracking-model rewrite to connID-keyed multi-socket + writer goroutine + server pings (#1,#2,#5) — this is the real foundation; (C) client liveness + jittered backoff (#9,#10); (D) envelope multiplexing + sequence numbers when you start the first second modality (#4 stream field, #12).

---
Bundle (A) is small, self-contained, and pure reliability — DONE (see the inline "Fixed (bundle A)" notes for #3, #4, #6). Bundle (B) is the architectural piece that actually unblocks multimodal and should be designed deliberately; it touches channel/, www/ws/, and every room/ broadcast call site, so it warrants a dedicated design pass before code.

Next steps, in order:
1. Bundle (B) design doc: connID-keyed tracking (map[uid] -> map[connID]*conn), a per-connection writer goroutine with a buffered send channel + write deadlines, and server-driven liveness (read deadline + pong handler + ping ticker). Resolves #1, #2, #5 and removes the bounded serial-write residual noted under #4.
2. Bundle (C): client-side stale-connection detection (force-close + reconnect after N unanswered pings) and jittered/raised reconnect backoff (#9, #10). Independent of (B); can land anytime.
3. Bundle (D): envelope sub-stream field + per-channel sequence numbers with replay-since-cursor, done when the first second modality lands (#4 stream field, #12).
# Octad Game Architecture Study

In game design, "microchess" variants almost always suffer from an extreme first-mover advantage. Because the board is
only 16 squares, the "opening phase" of the game is effectively nonexistent; pieces are in immediate contact, meaning
White gets to dictate the first tactical strike.

If our goal is to massively expand the move tree (branching factor), we have to balance the first-mover advantage and
increase the game's depth without abandoning the core 4x4 grid. Here we explore several candidate mechanics to solve
this problem:

1. Address White's Advantage: The Pie Rule

In combinatorial abstract strategy games where the first player has a proven massive advantage (like Hex), designers
often use the Pie Rule (also known as "I cut, you choose").

    How it works: White makes the very first move of the game. After seeing this move, Black has the option to either
    play a normal response as Black, or swap sides, taking over the White pieces and forcing the first player to play as
    Black.

    Why it helps: This forces the White player to deliberately choose a sub-optimal or neutral opening move. If they
    play their most devastating opening trap, Black will simply steal White's position. It perfectly balances
    asymmetrical openings.

2. Expand the Move Tree: Drop Mechanics (Shogi-style)

The fastest way to explode the mathematical state space of a chess variant is to introduce piece recycling.

    How it works: When you capture an enemy piece, it goes into your "hand." On any future turn, instead of moving a
    piece on the board, you can "drop" a piece from your hand onto any empty square as your own.

    Why it helps: In standard chess, the board simplifies as pieces are traded, leading directly to endgames. Drops keep
    the piece density high and the tactical complexity incredibly sharp. It turns a finite countdown into a dynamic, 
    shifting puzzle where threats can appear out of nowhere.

3. Increase Branching Factor: Action Points (Arimaa-style)

Arimaa was a game specifically designed to be extremely challenging for computers to solve by multiplying the branching
factor per turn.

    How it works: Instead of moving one piece per turn, players have 2 "Action Points" per turn. Moving a piece one
    square costs 1 AP. You could move one piece two squares, or move two different pieces one square each.

    Why it helps: In a 4x4 game, this dramatically increases the number of legal moves per turn. It also allows for
    sophisticated combinations (like moving a pawn to open a line, then striking with a bishop on the exact same turn).

4. Break Symmetries: Asymmetric Setups or Terrain

If both players start with identical pieces facing each other on a tiny board, clashes are perfectly mirrored and easy
to calculate.

    How it works: Give White and Black slightly different starting armies, or introduce one or two "blocked" squares
    (terrain) in the center of the board that pieces must path around.

    Why it helps: Terrain limits the immediate, linear strikes of sliding pieces (like Rooks and Bishops) on move 1,
    giving Black a vital tempo to coordinate a defense.

5. Delayed Engagement: The "Deploy" Phase

Nice.

    How it works: Players start with an empty board. For the first X turns, players take turns "deploying" their pieces
    onto their respective back two ranks. Once all pieces are placed, normal movement and capturing begin.

    Why it helps: This adds a massive layer of strategic depth (similar to Stratego). Because White doesn't know exactly
    where Black will place their key defenders, White cannot memorize a single, forced-win opening sequence.

# Analysis 

By blending even just one or two of these concepts with our unique castling rules, Octad may shift from a calculable
puzzle to a highly dynamic, replayable strategy game.

It is my assumption that this game architecture will lead to a more engaging and challenging game experience for both
players and increase the replayability of the game.

Option 5, the "Deploy" phase, may be the most promising of these options. It dovetails nicely with the game's castling
mechanics and cycle time. It could evolve into a longer, more complex best-of X match-style game where players are given
a limited amount of time to deploy their pieces between games.

# Proposal

We are adopting a **blind, home-rank Deploy Phase** (Option 5). The full implementation plan lives in
`~/.claude/plans/polished-knitting-lerdorf.md`; this section tracks the agreed design and live progress.

## Locked design decisions

1. **Placement = home-rank ordering only.** Each side privately arranges its 4 pieces (K, N, P, P) in any order across
   its own home rank (White rank 1 `a1–d1`, Black rank 4 `a4–d4`). Pieces never leave the home rank; the two sides
   place on different ranks so they can never collide. "Blind" = hidden until both players commit, then simultaneous reveal.
2. **Castling = position-relative.** Generalize octad castling (currently hard-coded to king on `b1`/`c4`) so the king
   can castle from whatever home-rank square it deployed to. Upstream change to the `octad` library, then re-vendor.
3. **Scope = full feature:** human-vs-human deploy → play, engine-chosen bot deployment, and a best-of-X match wrapper.
4. **Castle-type naming = Near / Center / Far.** The castling types are named for their *squares relative to the
   king*, not a fixed piece: rank the other three home-rank squares by file distance (tie toward the king's nearest
   edge) — `Near` (closest, always an adjacent swap), `Center` (second), `Far` (farthest); distant slots castle by
   crossing. This replaces the old `Knight` / `Close Pawn` / `Far Pawn` names library-wide and in lio, and — because
   the names map to the same `N` / `C` / `F` letters — **leaves the OFEN spec unchanged**.
5. **Client deploy UX (Phase 3, production templ + lio-game.js + octadground).**
   - **Placement:** the 4 pieces start pre-placed on your home rank in standard order; rearrange by **drag-onto-piece to
     swap** *or* **tap-two-squares to swap** (no off-board pocket). Order is read in the player's own display
     left-to-right (handles black's flipped orientation); the server mirrors per Phase 2.
   - **Blind view:** the opponent's home rank renders as **darkened squares with amber "?"** until reveal; **spectators
     are blind to both sides** until play begins.
   - **Confirm:** a Confirm button submits the order and **locks** the board; shows "waiting for opponent" + a countdown.
   - **Timeout:** the client runs the countdown and **auto-submits the player's current arrangement** just before the
     server deadline; the server's standard-default auto-fill only catches genuinely disconnected players.
   - **Reveal:** a brief (~0.5s) flip/fade turns the opponent's "?" into their pieces, then the clock starts.
   - **Enablement:** a new **`Deploy` variant group** (a `Deploy bool` on `variant.Variant` → `Params.Deploy` via
     `NewParams`), offered in the overhauled create-game modal. The modal was later redesigned into a horizontal
     two-panel layout with a **Human/Computer opponent selector** (bot games hide the Open Challenge toggle and post to
     the unified `POST /new/game`) and a **Classic/Deploy mode toggle** over three shared time controls — **Bullet ¼+0**,
     **Blitz ½+1**, **Rapid 1+2** — so every time control is playable in both forms (`pools.CreateControls`; the deploy
     twins are `QuarterZeroBulletDeploy` / `HalfOneBlitzDeploy` / `OneTwoRapidDeploy`).

> Resolved sub-decision (Phase 1, **superseded 2026-07-02 by universal castling**): the original Phase 1 preserved
> legacy per-piece semantics (near = knight swap, center/far = the two pawns by distance, far pawn-only, distance-3
> impossible). That was replaced with the **universal castling rules**: the king castles with *any* unmoved home-rank
> piece regardless of geometry. Mechanics by file distance — adjacent = swap; distant (2–3 files) = crossing (king
> lands one square short of the partner, partner lands just beyond the king; corner-to-corner `Ka1+d1` → `Kc1`,
> partner `b1`). All squares between must be empty and king-safe (no castling out of/through/into check). The
> near/center/far slots (and their `N`/`C`/`F` rights letters + `O`/`O-O`/`O-O-O` notation) are **squares relative to
> the king**, not piece identities: rank the other three home-rank squares by distance, tie toward the king's nearest
> edge. This fixed a real bug where after `1. c2` the far castle died with the wrong right (piece-identity reshuffle),
> and made the README line `1. c2 b3 2. O-O-O` legal again. The standard start still yields exactly `{b1a1, b1c1}` /
> `{c4b4, c4d4}` with unchanged `NCFncf`. Perft goldens re-raised; octadground `tryAutoCastle`/`validCastleFiles`
> updated to match and the static bundle re-synced.

## Phased rollout & status

| Phase | Work | Status |
| ----- | ---- | ------ |
| 0 | Spike: prove play from a deployed (permuted home-rank) OFEN through the stack | ✅ done — `game.TestPlayFromDeployedOFEN` passes (plays from `knpp/4/4/PNKP`, OFEN round-trips) |
| 1 | octad library: position-relative castling + tests, re-vendor | ✅ done — generalized castling across 5 sites (`castleMoves`, `moveCastledPieces`, `calcConvenienceBBs`, `updateCastleRights`, `Decode`); new `castle_test.go` green incl. `-race`; fixed a latent phantom-castle bug (perft golden values corrected); re-vendored via local `replace`. lio builds + tests pass. |
| 2 | Server: `StateDeploy` FSM + `handle_02b_deploy.go`, blind dual-submit, validation, OFEN assembly, `RoomDeploy` msg | ✅ done — `StateDeploy` + `EventStartDeploy`/`EventDeployComplete`; `deploy.go` (Deployment validation, mirrored OFEN assembly, random/standard) + `handle_02b_deploy.go` (blind dual-submit, bot auto-deploy, 30s timeout auto-fill, game swap, clock start, reveal); `DeployTag`/`DeployPayload`/`HandleDeploy` wire path + `SubmitDeploy`; opt-in `Params.Deploy`. Unit + integration tests green incl. `-race`. **Not yet wired**: nothing sets `Params.Deploy=true` in prod (awaits Phase 3 client / a variant toggle). |
| 3 | Client: deploy UI (drag/tap-swap), deploy mode in `lio-game.js`, reveal | 🔄 in test — `Deploy` variant group (½+1, ¼+0) → `Params.Deploy`; on-board overlay + opaque "?" cells; `lio-game.js` deploy mode (drag/tap swap via self-tracked `deployArrangement`, Confirm→lock+countdown, auto-submit before deadline, fade reveal on `gs`). **State sync:** `Instance.deployDeadline` + `DeployStateMessage` so `HandleMove`'s connect path returns deploy state (with remaining secs) during `StateDeploy` → refresh/reconnect re-enters deploy; `enterDeployMode` calls `hideResult()` so rematch-deploy clears the result overlay. **Polish pass (done):** fixed piece-cloning on a two-square king drag (`autoCastle:false` in deploy mode); animated (sliding) swaps + move sound; spectator blind view (both home ranks "?", passive card, no controls); arrangement persistence across refresh (server `Instance.deployed` replays a confirmed order + both sides' locked flags via `DeployStateMessage(uid)`; client mirrors an unconfirmed draft to `sessionStorage`); opponent "locked in" indicator (per-submit `lk` lock broadcast → `DeployPayload.Locked`); opponent "wants a rematch" indicator in any mode (`RematchUpdatePayload.Requested` broadcast on single-side agreement). Remaining gaps: deploy-vs-bot engine path (Phase 4). |
| 4 | Bot deployment via `engine` + `dispatch` | ✅ done — `engine.SelectDeployment(color)` (`engine/deploy.go`) enumerates the 12 legal home-rank arrangements and, because the deploy is blind/simultaneous, scores each by its **expected white-positive value averaged over all 12 possible opponent arrangements** (144 shallow alpha-beta searches at `DeploySearchDepth`), then randomly picks among those within `DeployVarietyMargin` of the best (the deploy analogue of `pickOpeningMove`, so the bot doesn't deploy identically every game). Wired through the dispatcher: `dispatch.DeployRequest`/`SubmitDeploy`/`deployWorker` (parallel to the move path) returns a board-order `message.RoomBotDeploy`. `handleDeploy` now requests it via `requestEngineDeploy` **off the handler goroutine** (buffered per-call channel, one `select` case) so the deploy timer/cancel stay responsive, and `deploymentFromPlacement` maps the engine's board-order result to the bot's player-perspective `Deployment` (identity for white, reversed for black — the exact inverse of `assembleDeployedOFEN`'s mirroring, guarded by `TestDeploymentFromPlacementRoundTrip`). Engine + room tests green incl. `-race`. |
| 5 | Best-of-X match wrapper (score/state, color alternation, match end, chrome) | ⬜ not started |

## Readiness notes (per layer)

- **octad Go library** — OFEN already represents any placement, so playing from a deployed position needs no library
  change; the one real blocker was castling, hard-coded to home squares. ✅ Now generalized (Phase 1) and **published as
  `github.com/dechristopher/octad/v2 v2.0.0`** (the castle-type rename is a breaking API change, hence the major bump).
  lio now requires `octad/v2 v2.0.0` with the local `replace` dropped — a real, vendored dependency. Note: `v2.0.0` is
  not yet in the public module proxy / checksum DB, so a fresh `go mod tidy` needs `GOPRIVATE=github.com/dechristopher/octad`
  to fetch directly from GitHub; once in `go.sum` (committed) and vendored, normal builds need nothing special.
- **octad library hardening (incidental)** — test coverage raised **73.4% → 95.4%** (new `notation`, `pgn`,
  `primitives`, and board/position/game API tests; all green incl. `-race`). Two latent bugs found & fixed along the
  way: `Method.String()` returned wrong names (misaligned table) and `charFromPieceType`'s lint-added `default: panic`
  crashed SAN encoding of every pawn / non-promotion move. The `image` sub-package (svgo-dependent) is now its **own go
  module** (`octad/image`, own `go.mod`/`go.sum` + local `replace ../`), so the root module's dependency graph is empty
  and consumers no longer inherit svgo.
- **lio server** — start-from-OFEN is wired end to end (`game.NewOctadGame` ← `config.OFEN`); the FSM (`room/state.go`)
  is the insertion point. New work is the blind *simultaneous* submission pattern (today everything is turn-based via
  `isTurn`) and a best-of-X score layer (the room is "a match" in name but only does single-game + rematch today).
- **octadground / client** — board drop primitives already exist (`dropNewPiece`, `movable.free`, `setPieces`); no
  off-board pocket component yet, and `lio-game.js` is move-centric (tag `m`, optimistic, ply-reconciled) so deploy
  needs a parallel client mode.

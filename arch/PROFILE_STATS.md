# Player Profile Statistics — Architecture Design

Status: **complete** — all five phases built (2026-07-26): substrate, the rating
curve, core record analytics, formation intelligence, and activity & social.
Accuracy/centipawn-loss remains deliberately deferred (see *Deferred*). Phase 3 also fixed a pre-existing
archive-read bug that had been miscounting every profile tally on the site (see
*The score columns are not per-game results*).
Scope agreed 2026-07-26 (rating history, formation intelligence, core record
analytics, activity & social; accuracy deferred). Decisions marked *(locked)*
were chosen in that scoping pass.

**Redesigned 2026-12-18.** The page that the five phases built was correct but
overloaded. Read *The 2026-12 redesign* first. It supersedes the one-column
decision and removes three of the sections that the phases below describe.

## The 2026-12 redesign

### Problem

The five phases each added a card. The result was eleven cards in one column,
about 3,500px tall on a desktop and 5,000px on a phone. The recent games, which
are the reason most visitors open a profile, were at the bottom. The page also
reported one quantity in three forms: a scoring rate ("0.55"), a percentage
("55%"), and a match score ("2½–½").

### Layout

The page now uses the home page's layout: an identity card at full width, then
a main column (7 of 12) beside a side column (5 of 12), and the activity year at
full width at the bottom. On a phone, both columns use `display: contents`, so
each card is one item in a single column. Source order is the phone order.

```
hero (identity, presence, follow counts, actions, games/played, H2H, report)
main:  Ratings (tiles = curve selector) → Recent matches
side:  Record → Setups → Versus the computer → Top opponents
full:  Activity → [mod bar]
```

This supersedes *The page stays one column*. That decision was correct for a
page whose problem was that it looked empty. The problem is now the opposite.

The phone column uses `grid-cols-[minmax(0,1fr)]`, not the default `1fr`. A
`1fr` track grows to the minimum width of its widest item. The heatmap is 53
columns at a fixed minimum width, so it pushed the full page sideways.

### Merged

- **Rating tiles and the chart are one card.** The tiles are the only curve
  selector. The duplicate tab row is removed. The current rating is shown only
  on the tile, not again above the chart.
- **Recent form and Recent games are one list: Recent matches.** One row is one
  match (consecutive games in one room). The pips of a match are its games, and
  each pip links to its game. The row is a stretched link to game 1. A single
  game is a row without pips. `view.NewRecentMatches` replaces
  `NewFormGroups`. It keeps the partial-match rule (the one extra game that the
  handler reads beyond the window).
- **The seat split and streaks are in the Record card.**

### Removed

| Removed | Reason |
|---|---|
| Game length histogram | Interesting once, never actionable. |
| How games end | Most rows were rare reasons. The result on each match row gives the same fact in context. |
| Record per time control (9 rows) | The rating tiles already give each time control. The rows mixed rated and unrated games, so their counts did not agree with the tiles. |
| Formations faced | The deploy is blind. A player cannot act on what opponents set up. |
| Heatmap win-rate mode | The least actionable figure on the page, behind a toggle. |
| Best/worst matchups 2 and 3 | One best and one worst is a highlight. Three of each is a table. |

The queries behind the first three (`ProfileEndings`, `ProfileLengths`,
`ProfileByVariant`) are deleted, so a profile render makes three fewer reads.

### One row shape, one figure

Every card in the side column renders through `railRow` (`view.RailRow`): the
name over its game count, a thin W/D/L bar, and one figure. The figure is
always the **score**: wins plus half of draws, as a percentage
(`RecordView.ScorePct`). The Record card shows it beside the W/D/L counts, and
each figure has a tooltip that explains it. `ScoreRate` ("0.55") and
`RateClass` are deleted. Figures are text color. Only the bars and the result
words use the win/draw/loss colors.

### Small rules

- The chart opens on the player's main time control: the plottable category
  with the most games, with settled ratings before provisional ones
  (`leadChart`). This is the same rule as `HeadlineRating`. The old rule opened
  on the first plottable category in time-control order, which was usually a
  few provisional bullet games.
- The chart viewBox is 540 units wide, near the main column's real width, so
  10-unit labels show at about 10px. Below 40rem the labels use 15 units.
- On the player's own page, the bot ladder ends in one action: play the weakest
  persona not yet beaten (`NextRung`). It posts `/new/computer?bot=<key>` and
  carries `data-new-game`, so the one-game-at-a-time lock applies.
- An account that has not played any bot sees one sentence, not five faded
  rungs (`LadderPlayed`).
- "Online" shows beside the name when the account holds a socket. The Challenge
  button already disclosed this.
- The page's age ("Updated 3m ago") and refresh control moved from the hero to
  the Recent matches card, the list that goes stale first.

## The shape of the problem

`/@/<username>` shipped as the substrate for the moderation bar
(`arch/ADMIN_MODERATION.md`), and it shows exactly what that job needed: who
this is, what they're rated, what their record is, what they played recently.
Four cards, 44rem wide, and **every number on it is a count**. There is no time
dimension anywhere on the page — nothing says whether a player is improving,
what they're good at, or what they do.

That is a thin page for the one surface on the site that ties a name to a
history. It is also a waste of the archive underneath it: `games` has carried
per-ply timing, per-game rating snapshots, starting positions and packed move
blobs for several releases, and the profile reads none of it.

The gap is not "add charts." It is that the page answers *what happened* and
never *how it is going* or *what kind of player this is*. Those are three
different questions and they want three different kinds of display: counts,
trends, and distributions.

## What the archive already knows

Everything below is already stored. No new write path is needed for any of it
except one column (see *Schema*).

| Source | Yields |
|---|---|
| `games.start_ts` / `end_ts` | activity over time, time played, game duration |
| `games.white_rating` / `black_rating` + `*_rating_delta` (00009) | **full rating history** — each rated game snapshots the seat's rating going in and the signed change it caused |
| `games.reason` | how games end: checkmate / time / resignation / stalemate / repetition / moverule / agreement / insufficient |
| `games.starting_ofen` | **the deployed formation**, via `opening.Names` — 12 named formations per side, 144 named matchups |
| `games.moves` (BYTEA) | game length: `db.BuildPlies` packs 2 bytes per ply, so `octet_length(moves)/2` is the ply count **with no join to `moves`** |
| `games.white_user_id` / `black_user_id` (00006) | color split, opponent frequency — both carry partial indexes |
| `games.bot_persona` (00011) | already surfaced, but as a flat list rather than a ladder |
| `moves.move_ms` / `clock_ms` (00004) | think-time profile, time-pressure behavior |
| `positions.eval_cp` | accuracy / centipawn loss — **deferred**, see below |
| `ratings` | current rating, RD, volatility, games per category |

The read path is already indexed for this: `games_white_user_id_idx` and
`games_black_user_id_idx` are partial (logged-in seats only), and
`games_start_ts_brin` covers the time-window scans. Every query below is one of
those two shapes.

## Decisions

### The page stays one column *(locked)*

No tabs, no dashboard grid. The profile grows to ~60rem and gains section cards
below the existing ones, in this order:

```
identity  →  ratings  →  rating curve  →  record  →  how games end
          →  formations  →  activity  →  recent games  →  [mod bar]
```

Tabs were rejected because they hide the new content behind a click on the page
whose whole problem is that it looks empty, and because every section here is
independently useful at a glance — this is a page to scroll, not an app to
navigate. A two-column grid was rejected as layout work that buys density on
desktop and reverts to this exact order on mobile anyway.

### Charts are server-rendered inline SVG and CSS *(locked)*

No charting library. The rating curve is a `<polyline>`, the activity heatmap is
a grid of `<rect>`, the endings breakdown and length histogram are proportional
divs. All of it renders from the templ component with the data already resolved
by the handler, exactly as `ArchiveModel` feeds the archive page.

This is not asceticism, it is the asset pipeline. Every embedded frontend asset
is fetched from a pinned source and built in-image (`src/Dockerfile`); adding a
chart library means a fourth pinned `ARG`, a bundling step that esbuild
currently does not do (it runs **without** `--bundle` precisely so the
`window.*` interface between the classic scripts survives), and a Renovate
entry — all to draw eight shapes. The eval bar is the precedent: a pure CSS bar,
no library, and it reads perfectly.

Interaction that needs JS goes in a new `lio-profile.js`. **It must be added to
the `for f in …` list at `src/Dockerfile:65`** or it ships unminified-and-absent
in the image — the standing trap recorded in `CLAUDE.md`.

### Chart color cannot use `--accent` for a data series *(locked)*

Two constraints collide here and both are easy to miss:

1. `--accent` **is retinted by the board theme**. A player on the pink board has
   a pink accent. A data series colored `--accent` changes hue based on an
   unrelated preference, and any two-series chart loses its distinction the
   moment someone picks a board.
2. `--win` and `--accent` are *the same green* in both light (`#036b4e`) and
   dark (`#34d399`). A rating line drawn in accent, sitting above a W/D/L bar
   drawn in `--win`, reads as one series in two places.

So: **semantic marks** (results, W/D/L, win-rate tints) use `--win` / `--loss` /
`--draw`, which are deliberately *not* retinted by board choice. **Non-semantic
series** (the rating line, activity density, length distribution) use a small
neutral ramp derived from `--text` and `--border-strong`, plus `--warn` where
one value must stand out. Load the `dataviz` skill before writing the first
chart, and validate the ramp in both themes.

And the standing CSS trap: `var(--line)` and `var(--panel)` **do not exist** —
they are Tailwind alias names. The raw tokens are `--border`, `--border-strong`,
`--surface-2`. A miss computes to `0px` borders silently, with no build error
(`arch/ADMIN_MODERATION.md`).

### A section short of data shows a placeholder, not a hole *(locked)*

A new account must not render eight empty charts — but it must not render eight
*absences* either. A section that silently disappears teaches a new player that
the page is broken or that the feature does not exist; a section that says what
it will become teaches them what the site rewards and gives them a reason to
play another game.

So each statistics section always renders its heading and frame, and swaps its
body for a **placeholder that names what will appear and what it takes to get
there** — "Play 5 rated games to start your rating curve", "Formation stats
unlock after 5 deploy games". Thresholds are the trigger, not a visibility gate:

| Section | Full render at | Placeholder says |
|---|---|---|
| Rating curve | ≥ 2 rated games in a category | how many rated games remain |
| Color split | ≥ 1 game | what white-vs-black will compare |
| How games end | ≥ 5 games | that checkmate/time/resignation splits are coming |
| Formations | ≥ 5 deploy games | that the 12 formations get named + scored |
| Activity | ≥ 1 game | that a year of play will fill in |
| Opponents | ≥ 1 repeat opponent | that rivalries surface once someone recurs |

`statPlaceholder` is one shared templ component (frame + icon + copy + optional
"N more games" progress), built in **Phase 1** so every later phase gets its
empty state for free and the copy voice cannot drift between six hand-written
messages. It reuses the muted/subtle text tokens rather than inventing a
disabled state, and it must never collapse the section's height on load — the
no-layout-shift rule the site already follows.

This replaces the page's current instinct, stated in `profile.templ`, that "a
rating that has never been earned is not worth a placeholder." That was right
for a bare rating tile in a four-card page; it is wrong for a page whose main
content is now statistics.

A closed (banned) account renders none of it — placeholders included, since a
placeholder is still a claim about an account. The `m.Closed` branch in
`profile.templ` already gates the whole statistics block, and everything here
lands inside that branch.

### Activity buckets in UTC, day-grained, with no hour-of-day breakdown *(locked)*

A public heatmap of when someone plays is a public record of when they are
awake. The page already refuses to publish an exact signup timestamp
(`JoinedMonth` → "March 2026") and rounds game times to the day (`relativeDay`),
"coarse on purpose … publishes more than a public page should." A time-of-day
histogram would be the single most privacy-revealing element on the site, so it
is out of scope — not deferred, rejected.

Day buckets are computed in **UTC**, not the viewer's timezone. The tradeoff is
real (a late-night player sees some sessions land on the next day), but a
public page whose content shifts per viewer is one that cannot be cached and
cannot be reasoned about, and the alternative — passing a client offset — makes
the cache key viewer-dependent for a cosmetic gain at day granularity.

## Schema: one column

**`00018_game_rating_category.sql`** adds `games.rating_category TEXT`.

The rating curve has to be per time control, because that is what a rating *is*
since 00013 — keyed on the variant `HTMLName` (`one-two-rapid-deploy`), not the
coarse group. But `games` stores only `variant_name` ("1 + 2") and
`variant_group` ("deploy"), and that pair is **not unique**:
`unlimited-casual` and `unlimited-casual-deploy` share `Name: "∞"` and
`Group: UnlimitedGroup`. Reverse-mapping in Go would work today only because
those two are casual and therefore never rated — a correctness argument that
rests on a coincidence in a different package.

The value is already computed at archive time and thrown away:
`room/room.go:1870` sets `rec.RatingCategory = g.Variant.HTMLName`, and
`InsertGame` simply does not have a column for it. Adding one persists what the
write path already knows.

```sql
ALTER TABLE games ADD COLUMN rating_category TEXT;

-- backfill the rated rows, which are the only ones a rating curve reads.
-- (variant_name, variant_group) is unique across every *rateable* variant —
-- the collision above is confined to the two unrated ∞ casual ones — so this
-- mapping is exact for the rows it touches.
UPDATE games SET rating_category = CASE variant_group || ' ' || variant_name
    WHEN 'deploy ¼ + 0' THEN 'quarter-zero-bullet-deploy'
    WHEN 'deploy ½ + 1' THEN 'half-one-blitz-deploy'
    WHEN 'deploy 1 + 2' THEN 'one-two-rapid-deploy'
    WHEN 'deploy 3 + 5' THEN 'three-five-rapid-deploy'
    WHEN 'bullet ¼ + 0' THEN 'quarter-zero-blitz'
    WHEN 'blitz ½ + 1'  THEN 'half-one-blitz'
    WHEN 'rapid 1 + 2'  THEN 'one-two-rapid'
    WHEN 'rapid 3 + 5'  THEN 'three-five-rapid'
    END
WHERE rated;
```

Both the Deploy and Classic forms of the four curated time controls are
registered as rating categories in `pools.ratingCategories`, so the Classic arms
are not hypothetical even though the create modal currently offers only Deploy.
A rated row that maps to neither stays NULL and is simply absent from the curve.

Nullable, with no default: NULL means unrated or pre-migration, and the curve
reads only non-NULL rated rows. `InsertGame` / `InsertGameIfNew` gain the column
(both keep identical column lists so their generated param structs stay
convertible — the property the backfill path depends on).

Labeling the curve is already solved: `pools.LookupRatingCategory(htmlName)`
resolves a category to its time-control label, speed group and mode, plus an
`Order` for canonical sorting (bullet < blitz < 1+2 < 3+5). The rating tiles
should adopt it too — they currently render the raw `HTMLName`.

## The reads

New file `db/query/profile_stats.sql`, accessors in `db/profile_stats.go`
alongside the existing `db/profile.go`. Every one is the established
`WHERE white_user_id = $1 OR black_user_id = $1` shape with the seat-perspective
`CASE` the existing profile queries already document.

**`ProfileRatingHistory`** — one point per category per day, newest-wins:

```sql
SELECT DISTINCT ON (rating_category, day)
       rating_category,
       date_trunc('day', start_ts)::date AS day,
       CASE WHEN white_user_id = $1 THEN white_rating ELSE black_rating END AS rating
FROM games
WHERE (white_user_id = $1 OR black_user_id = $1)
  AND rated AND rating_category IS NOT NULL
ORDER BY rating_category, day, start_ts DESC;
```

**The curve is built from recorded ratings, never from summed deltas**
*(locked)*. `Delta` is `round(newR - oldR)` — the rounded *true* change, not the
difference of two rounded values — so accumulating deltas drifts against the
stored rating by a point or two over a long history. Each plotted point is a
`white_rating`/`black_rating` value as recorded, which is the rating *going into*
that game; the series is then closed with the account's **current** rating from
the `ratings` table. Every point is a directly-stored value, the endpoint is
exact, and the delta stays what it is good for: per-game annotation.

Free detail: the stored value carries its provisional marker (`"1500?"`), so the
curve can render the provisional prefix faded and let it resolve as the `?`
drops off — a visual for "this rating has settled" that costs nothing.

**`ProfileColorSplit`** — `GROUP BY (white_user_id = $1)`, W/D/L per seat. Two
rows. In blind-deploy octad this is a genuine strategic asymmetry, not the chess
platitude it would be elsewhere.

**`ProfileEndings`** — `GROUP BY reason` with the same win/draw/loss
`count(*) FILTER` trio the existing `ProfileTotals` uses. Answers "you win by
checkmate and lose on time," which is the most directly actionable line the page
could carry.

**`ProfileLengths`** — `GROUP BY octet_length(moves)/2`, W/D/L per length.
Octad games are short, so exact ply counts group to a few dozen rows and the
view buckets them however it likes rather than the SQL fixing a bucket width.

**`ProfileActivity`** — `GROUP BY date_trunc('day', start_ts)` over
`start_ts >= now() - interval '1 year'`, riding the BRIN index.

**`ProfileFormations`** — `GROUP BY starting_ofen, (white_user_id = $1)`. At most
288 rows (144 matchups × 2 seats) regardless of how many games the account has
played, because the deploy space is finite. Go folds each row through
`opening.Names(startingOFEN)` — which returns `(white, black, matchup, ok)` and
reports `ok=false` for a non-deploy start — into three views: **what you
deploy**, **what you face**, and **which matchups you win**.

This is the section no chess site can show, and the one that feeds back into
play: a player who learns The Redoubt scores 38% for them will stop deploying
it.

**`ProfileOpponents`** — the opponent's id via `CASE`, `GROUP BY` it, W/D/L,
joined to `users` for username and title code, `LIMIT 8`, NULL excluded (anon
and bot seats have no account to link to).

**`ProfileStreaks`** — current and best-ever result streak. Gaps-and-islands over
the ordered score sequence; if it measures badly it becomes a single ordered
`SELECT` of scores folded in Go, at the cost of an unbounded row count.

**`ProfileTotals` gains three columns** rather than a new query, since it already
scans exactly the right rows: `min(start_ts)` (first game),
`sum(extract(epoch from end_ts - start_ts))` (time played), and the existing
tallies. These feed the identity card, which currently says only "Member
since" — "Member since March 2026 · 1,204 games · 31 hours played" is a better
header for free.

## Load strategy

That is ~9 new reads on top of the 5 the page already does. They are mutually
independent and all hit the same indexed row set.

**Fire them concurrently with `errgroup`, and do not cache yet** *(locked)*.
`golang.org/x/sync` is already vendored (indirect; `go mod tidy && go mod
vendor` promotes it). Each read keeps the existing degrade-quietly contract —
"a profile missing its bot record is worth more to a visitor than a 500" — which
concurrency does not change, since a failed leg yields its zero value and the
group never returns an error.

Caching is deliberately deferred. The `cache` package is right there and a
`profile:<id>` key with a short TTL is ten lines, but it buys latency the site
does not currently need and costs an invalidation surface that is wrong in
exactly the way that is hardest to notice: a stale profile after a game is a bug
nobody reports. The seam is `fillProfileStats` — one function, one user id, one
assembled model. When it is slow, cache there, keyed on user id, dropped from
the archive path which already knows both players' ids.

## Deferred: accuracy and time usage

Centipawn loss, blunder counts and an accuracy percentage are the natural next
tier, and the data is half-present: `positions.eval_cp` is filled lazily by the
opt-in background evaluator (`lio_pg_evaluator=1`), and `moves.move_ms` has
per-ply think time for every game since 00004.

Deferred because coverage is partial by construction. An accuracy number
computed over whichever positions the evaluator happened to reach is not a
number a player can compare between two of their own games, and a profile that
shows one is worse than a profile that shows none. It also wants a different
shape than everything above: a `moves`→`positions` join across an account's
entire history is the only genuinely expensive query in the set, which means it
belongs in a per-game column stamped at archive time, not in a page read.

When it lands: stamp per-game accuracy on the `games` row during archival, have
the profile average a column, and accept that it only covers games played after
that ships. Recorded here so the next pass starts from the conclusion rather
than rediscovering it.

Think-time stats (average move time, time-pressure profile) have no coverage
problem and could ride along earlier — they were simply not in the agreed scope.

## Phases

**Phase 1 — substrate.** Migration 00018 + the `InsertGame` / `InsertGameIfNew`
columns; the `ProfileTotals` extension (first game, time played) into the
identity card; the concurrent load in `fillProfileStats`; `statPlaceholder` and
its CSS; widen the page to 60rem; adopt `pools.LookupRatingCategory` for the
rating tiles, which today render the raw `HTMLName`.

The remaining stat queries land **with the phase that renders them**, not here.
Shipping nine accessors with no consumer would mean nine query shapes validated
against nothing, and the first renderer to touch each would reshape it anyway.
The migration is the only piece later phases genuinely block on, which is why it
is the one thing pulled forward.

### Phase 1 as built (2026-07-26)

`00018_game_rating_category.sql`, the `InsertGame`/`InsertGameIfNew` column, the
`ProfileTotals` extension, `db.Lifetime`, `view.NewRatingView`/`SortRatings`/
`NewLifetimeView`/`StatPlaceholder`, the concurrent `fillProfileStats`, and the
`.stat-empty` CSS. Verified against the local dev database: migration 18 applied,
all five rated rows backfilled their category, every unrated row left NULL.

**60rem needed a second change to not look worse.** Widening the column made the
list rows strand their labels a full screen from their numbers —
`.game-opponent` is `flex: 1 1 8rem` and absorbed every new pixel, and
`.record-label` does the same. Lists do not benefit from a wide measure; only
charts do. So `.record-row` and `.game-row` cap at `max-width: 46rem` (roughly
their pre-widening width) and sit left-aligned inside the wider card, with the
remaining width reserved for the charts Phases 2–5 add. Worth knowing before
adding any further list-shaped section here.

**templ trims text nodes, so a markup separator renders one-sided.** The
identity card's fact line was first built as a `<span>·</span>` between templ
text nodes and rendered "31 games· first game July 2026" — a space on the left
(inherited from the preceding node) and none on the right. Padding on the span
is not a fix; it makes the asymmetry subtler. The line is now joined in Go
(`ProfileModel.IdentityFacts`), where a string expression is emitted verbatim.
The same trap will bite any later section that separates inline values.

**The unlimited-variant collision is confirmed harmless in practice.** The dev
database's `∞ unlimited` rows are all unrated, exactly as the migration's
reasoning assumed — but the reasoning still rests on that coincidence, which is
why the column exists rather than a reverse-mapping.

**Phase 2 — rating history.** The curve, per-category, with peak / current /
overall change. Rating tiles become the category selector. The headline feature
and the reason the migration exists.

### Phase 2 as built (2026-07-26)

`db/query/profile_stats.sql` (`ProfileRatingHistory`), `db/profile_stats.go`,
`view/rating_chart.go` + its tests, the `profileRatingHistory` /
`ratingChartPanel` components, `lio-profile.js` (added to the `src/Dockerfile`
minify list), and the `.chart-*` CSS.

**Points are per-day, index-spaced, closed with the live rating.** `DISTINCT ON
(category, day)` with `ORDER BY … start_ts` keeps each day's *first* rated game,
so the point is the rating carried into that day and every game's effect lands
in the following point; the account's current rating from `ratings` closes the
series, since a stored point can never include the newest result. x is
**index-based, not date-based** — a rating curve is read as a sequence of
results, and date spacing would squeeze an active month into a sliver beside a
long idle gap. The tooltip carries the real date, so nothing is lost.

**The 30-day change became an overall change.** A fixed 30-day window is
meaningless on a curve sampled per active day: an account that played twice in
June and once today has no "30 days ago" point, and interpolating one invents
data. The figure is now first-point-to-current over whatever history exists,
which is always true of the curve actually drawn.

**Two strokes, overlapping by one point.** The provisional prefix is its own
`<polyline>` so it can render dashed; it repeats the first settled point, or the
two strokes meet with a visible gap. `TestRatingChartProvisionalSplit` locks the
overlap — it is the kind of off-by-one that looks like a rendering glitch and
gets "fixed" by removing the split.

**The mark specs came from the shared dataviz rules** and are worth not
re-litigating: 2px round-capped line, ~10% area wash, ≥8px markers ringed 2px in
the surface colour, **solid** hairline gridlines (dashing them competes with the
data), ticks rounded to multiples of 25, no legend for a single series, and
direct labels only on the endpoint and the peak — the peak label is suppressed
when it *is* the endpoint, which would otherwise print one number twice.
Verified in the browser: the line computes to `--text-muted` in both themes
(`#5b544e` / `#a8a29e`) and never to the board-retinted `--accent`.

**The hover layer is an enhancement, never the only route to a value.** Each
panel ships a `sr-only` table of every point, plus axis ticks and the two direct
labels; the crosshair/tooltip in `lio-profile.js` is convenience on top. The
server also marks one panel active, so the section is complete with JavaScript
off — the script only changes *which* panel that is.

**A category can have a rating but no curve** (its games predate the rating
snapshot columns, or it has one rated day). Those panels render the placeholder
with a "1 of 2 rated days" meter rather than vanishing, and
`NewRatingCharts` deliberately opens on the first *plottable* category so the
section never leads with a placeholder when a real curve exists.

**Phase 3 — core record analytics.** Color split, how games end, the last-20 form
strip (free from the existing recent-games query), streaks, length distribution.

### Phase 3 as built (2026-07-26)

`ProfileColorSplit` / `ProfileEndings` / `ProfileLengths` / `ProfileStreaks`,
`view/record_stats.go` + tests, the `profileForm` / `profileEndings` /
`profileLengths` components and the colour split inside the record card, and the
`.wdl-*` / `.ending-*` / `.length-*` / `.form-*` CSS.

**The score columns are not per-game results — and every tally on the site was
reading them as if they were.** `games.white_score` / `black_score` hold the
**cumulative match score** at the moment the game finished: `room.go` archives
`player.Score()`, which accumulates across a room's games. They coincide with
the game's own 1 / 0.5 / 0 result only for game 1 of a match.

The failure was quiet and asymmetric. `count(*) FILTER (WHERE score = 1)`
miscounts every later game of a match, and a 3-game match that reaches 1.5
matches *none* of the `= 1` / `= 0.5` / `= 0` filters — so those games
disappeared from the W/D/L breakdown while still being counted in the total. On
the dev database the lifetime record read **23/5/31 against a stated 61 games**;
nothing about that line says it is wrong, and the two missing games are
invisible unless you add the three numbers up.

Fixed everywhere by deriving the result from `outcome` plus which seat the
account held — unambiguous, already what `HeadToHead` did, and needing no
migration. Each query now computes it **once in a CTE** rather than repeating
the expression in three FILTER clauses, which is what let the original mistake
be made three identical times. `db.seatScore` is the Go twin for the
recent-games list, with `TestSeatScore` / `TestSeatScoreIsZeroSum` locking it.
Post-fix the same account reads 24/5/32 = 61, reconciled against the database.

**Resolved by renaming the columns** (`00019`, chosen 2026-07-26). Once the
reads were fixed, tracing the consumers showed the column had exactly one left —
the archive page's match scoreboard — and that one *wants* the cumulative value.
Everything needing a per-game result derives it from `outcome`. So making the
column genuinely per-game would have produced a correctly-named column with no
reader, and dropping it would be an irreversible change to the durable archive
for normalization nothing currently needs (the match total is already on
`rooms`).

`games.white_score` / `black_score` are therefore now
`white_match_score` / `black_match_score`: same data, same single consumer, but
the name can no longer be misread as this game's result. `rooms.white_score` is
deliberately untouched — a room *is* a match, so "score" at that grain is
unambiguous. `db.GameRecord`'s fields follow the same rename through the write
path, so `room.go` reads `WhiteMatchScore: r.players[...].Score()` and the
mismatch that started all this is visible at the assignment.

**One helper, three call sites.** `pointsFromOutcome` (archive) and the profile's
`seatScore` computed the same thing independently, alongside the SQL CASE. They
are now one exported `db.SeatScore(outcome, asWhite)`, so the profile and the
archive cannot reach different conclusions about who won a game.

**`NULL = 1` is NULL, not false.** A bot or anonymous White seat stores NULL in
`white_user_id`, so `GROUP BY (white_user_id = $1)` produced *three* groups —
true, false, and NULL — and the NULL then failed to scan into a `bool`, which
made the whole colour-split section degrade to nothing. The seat test is
`IS NOT DISTINCT FROM` throughout now. The pre-existing score `CASE` was
accidentally safe: its `ELSE` arm already caught both NULL and a different user
id, and in either case the account sat as Black.

**These marks are semantic, unlike the rating curve.** A win/draw/loss split
*is* the site's result vocabulary, so the bars wear `--win` / `--draw` /
`--loss` — the three tokens the board theme deliberately does not retint. The
segments are flex-grown from the raw counts rather than percentage widths:
percentage rounding leaves a sliver of track showing at the end of a bar, which
reads as a fourth result that does not exist. Touching segments are separated by
a 2px gap in the surface colour, never a stroke.

**The form strip is derived, not queried.** It reuses the recent-games list the
page already loaded, so it can never disagree with the rows rendered below it —
which also makes it ordering-dependent, hence built after the errgroup `Wait`
rather than in a leg of its own. It runs oldest-to-newest, the opposite of the
list, because a form strip is a timeline.

**A streak of one is not a streak.** Runs only render from two games up;
otherwise every player who just won a game is told they are on a run.

### Phase 3 revisions (2026-07-26)

**Section headings are real `<h2>`s at 1.125rem** (`.stat-title`), in the display
face. The old treatment — 0.75rem, uppercase, letter-spaced, muted — exists to
make *tiny* text legible and reads as shouting once the text is large enough not
to need it. It also fixes the page outline, which was an `<h1>` with no `<h2>`
under it.

**`sr-only` does not work on a `<table>`.** The accessible data table beside the
rating curve carried the class directly, and a table obeys neither the `width`,
the `height`, nor the `overflow` that `sr-only` relies on — table layout sizes to
content. That left a full 209x360 table in the page with `clip-path` as the only
thing hiding it, which Safari does not apply reliably to tables, so on iOS it
painted over the card. The class now sits on a wrapping `<div>` (measured 1x1,
`overflow: hidden`). **Never put `sr-only` on a table, and check any future use
of it against a real browser rather than the class list.** The visible figcaption
was also cut back to the provisional note alone, moved to `0.15rem` under the
plot, and rendered only when a provisional stretch exists.

**Touch readings are pinned, not hovered.** On a touch device `pointerleave`
fires the instant a tap ends, which made a tapped chart point flash and vanish;
a press-and-hold then hit iOS's selection callout and tore the reading away. Taps
(`pointerType` touch/pen) now pin the readout until the next tap elsewhere or a
scroll, mouse keeps hover-and-leave, and the plot carries
`touch-action: pan-y` (page still scrolls through the chart),
`-webkit-touch-callout: none`, `user-select: none`, and a `contextmenu`
preventer.

**Recent form groups by match.** Games are grouped into runs of consecutive
`room_id`, with the account's score centred under each group, and the newest game
marked with an `outline` (drawn outside the box, so highlighting it shifts
nothing). The *group* is the flex-wrap unit, so a narrow viewport reflows whole
matches and never splits one across a line break — verified at 390px (3 rows, no
horizontal overflow) and 1280px (one row).

**The player page never says "deploy".** Deploy is the default mode, so
labelling every row with it distinguishes nothing; the speed class
(bullet/blitz/rapid) is what a player actually reads. `variant.SpeedGroup`
already existed for exactly this — its doc comment names the "½ + 1 · Blitz"
shorthand — but the profile had never adopted it, and could not directly: an
archived row stores `(variant_name, variant_group)`, not the HTMLName, and for
unrated games there is no `rating_category` either. `pools.SpeedFor(name, group)`
closes that gap for the recent-games list, the per-time-control record rows and
the form readout. (The two unlimited casual variants share a name/group pair,
but they share a speed class too, so that collision cannot produce a wrong
answer here.)

**Clicking a match opens its first game.** The score is a real anchor, so the
match is keyboard-reachable and middle-clickable like any link, and
`lio-profile.js` forwards a click on the container's own padding to the same
place — the padding otherwise looked clickable and did nothing. The href is built
from the room id (`/<room>/1`), *not* taken from the oldest pip: on a match the
window cut into, the oldest shown game is not the match's first, and "go to the
first game" landing on game 3 would be a quiet lie.

**Only a real match carries a score, and matches are bracketed.** A lone game's
score restates what its pip colour already says, and a row of `1–0 0–1 1–0`
drowned out the multi-game matches that are the entire point of grouping. So a
match (2+ games, *or* a partial group — one end of a match the window cut into)
gets hairline rules on both sides plus its score; a lone game gets neither.
Consecutive lone games are separated by a faint middot instead: bracketing a
single pip would be louder than the pip, but with the scores gone the games still
need something saying they are separate contests rather than one run.

The dot is `.is-single + .is-single::before`, so it lands only *between* lone
games and never after a match, whose rule already separates. The column gap is a
custom property (`--form-gap`) because two other things are derived from it: the
dot is placed at exactly half of it, and it has to clear the newest game's ring,
which is drawn 4px outside its pip (2px `outline-offset` + 2px stroke). At the
original 0.7rem the half-gap was 5.6px and the ring ran into the dot; 1rem leaves
2.2px of clearance with the dot still centred to within subpixel rounding. Wrapping breaks
that rule — the first group on a new row still follows a lone game in source
order, so it would draw a dot at the row's left edge separating nothing. CSS
cannot express "first on its line", so `lio-profile.js` marks row starts
(`ResizeObserver`, re-run on reflow) and a five-class rule outranks the
four-class one to suppress them.

The strip deliberately shows only pips and a score. The result, opponent, time
control and date live in a **reserved readout line** beneath it, filled on hover
or on tapping a score, defaulting to the newest match.

**Readouts are per-element, not per-group.** Every pip carries its own line
("Won vs cdpplayer · ½ + 1 deploy · 2 days ago") and the group carries the
match's ("Won 2½–½ vs tester · …"), so pointing at one game inside a match
reports that game while the score and the bracket padding report the match. The
JS resolves it with a single `closest("[data-form-info]")`, which falls through
from pip to group without either needing to know about the other.

**Pointing at one game of a match keeps the match ringed too.** The game is
being read *as part of* that match, and dropping the match ring would make the
grouping flicker away exactly when someone is inspecting it. A lone game rings
only itself — its group's box *is* the pip's box, so a second ring would just
double it.

**The readout is split into a tinted result and an untinted detail.** The result
half carries the same `--win`/`--draw`/`--loss` token the pip wears, so one
outcome reads as one colour wherever it appears, and it names *how* the game
ended: "Won by checkmate", "Lost on time". `reasonPhrase` is the second
rendering of the vocabulary `endingLabel` names standalone — the endings card
wants a noun for a row label, a readout wants a phrase — and both mirror
`resultReasons` in `lio-game.js`, so a game is never described one way in the
result overlay and another on a profile. A *match* readout carries no reason:
its games ended several different ways, so the score is the only honest summary.

**A match is a filled panel; only a game takes a ring.** No rules, no outline —
the group sits on `--surface-2`, a step darker than the card in both themes, with
`--form-pad-y` of padding on every side. Every group carries that vertical
padding, matches and lone games alike, so the panel has room to breathe without
pushing a match's pips out of line with the bare pips beside it (the separator
dot's offset is derived from the same variable for the same reason).

Being a background rather than geometry is what makes it work: two nested
outlines cannot. A match's pips would sit flush against the group's box, so a
hovered pip's outline reaches 4px out — past the group's own outline at any
offset either could use, and nudging offsets merely merges the two into one 4px
band. A focused match instead lifts its own ground a step
(`color-mix(--text 10%, --surface-2)`); the accent stays reserved for the single
thing being pointed at, whose ring is then fully contained by the panel.

**The idle readout describes the newest game and says so.** `FormReadoutDefault`
returns the last pip rather than the last group, and the line is prefixed with a
`Latest:` label in `--text` — the exact colour of that game's ring, so the label
and the highlight it refers to are visibly the same thing. Returning the *match*
there would have labelled a highlight that is not the highlight: the white ring
marks one game. The label hides the moment a hover takes over, since the line
then describes something ringed in accent instead.

Whatever is being read takes an **accent ring** (`--accent`, 2px, offset 2px).
The accent is correct here where it would be wrong on a data series: this is an
interaction state — the job `--focus-ring` does elsewhere — so following the
player's board theme is the point rather than a hazard. Declared after
`.is-latest` so hovering the newest game recolours its ring instead of fighting
the white one. A floating tooltip was tried first and
covered the streak line above the strip; a reserved line cannot cover anything
and needs no clamping. The score is the tap target rather than a pip, because
pips are links to their game and a tap that both navigates and reveals does
neither well — with the consequence that a lone game, having no score, has no
touch target for its readout. Its pip's `title` still names it, and tapping it
opens the game itself, which is the better answer to "what was this".

**A match cut off by the 20-game window shows the score of the games in view**
*(chosen 2026-07-26, over the objection that this prints a number that is not the
match's real result)*. It is marked with a leading `‹` and the readout says
"partial match, earlier games not shown", so the qualification exists somewhere a
viewer can find it. Whether a group is truncated is *exact*, not guessed: the
handler fetches one game past the display limit and compares its room to the
oldest group's.

### Record and Recent games at full width (2026-07-26)

Both lists lost the 46rem cap Phase 1 gave them and now fill the card. That cap
existed because a flexible middle column stranded a label a screen from its
numbers — so filling required giving each row something worth putting in the
middle rather than just removing the limit.

**Every record row draws a bar and a scoring rate.** The bar is the elastic
column, so widening the card stretches *it* and the counts stay beside it. The
rate is the same decimal figure and the same tint the social sections use — one
page should not report the same quantity as "0.65" in one card and "65%" in
another. The seat split now renders through the same `recordRow` component
instead of its own markup, which is what makes its bars and numbers line up with
the rows above it.

**Recent games gained the metadata the row already had on hand**: how the game
ended (`ReasonPhrase`, the same vocabulary the form readout uses), the
opponent's rating going in, the game's length in plies, and the rating change —
all columns already on the `games` row, so the list costs no extra query. Rating
fields render only on a rated game, where they mean something.

**Fixed column widths are gated to ≥52rem.** They are what turns the metadata
into columns that line up down the list, but the same widths add up past a
phone's card and pushed the whole page sideways. Below that the cluster wraps
and the record row drops its "N games" total, which the W/D/L beside it already
sums to.

**Removing "deploy" had collapsed two variants into one label.** With the speed
class standing in for the group, `½ + 1 deploy` and `½ + 1 blitz` both rendered
as "½ + 1 blitz" — two distinct rows in the Record card reading identically.
`pools.SpeedFor` now appends the mode when it is not the default, so the classic
form reads "½ + 1 blitz Classic".

### Refresh, alignment and username links (2026-07-26)

**Record columns needed a width per number, not just tabular figures.**
"24 / 5 / 32" and "0 / 0 / 2" are different *lengths*, so the separators and the
whole cluster shifted row to row even in a monospace face. Each of win/draw/loss
now has a fixed width; measured after, every row's rate and W/D/L columns share
one x.

Pinning a width on the *cluster* as well was a mistake — it left the loss column
a fraction short and wrapped it onto its own line. The three sub-columns already
give the cluster a deterministic size, so it carries `white-space: nowrap` and no
width, and `.record-track` (the bar) is the elastic column that gives way as the
row narrows: swept from 1280px down to 520px, nothing wraps and the bar shrinks
491px → 86px.

**The page reports its own age and renews itself.** The server stamps
`RenderedAt`; `lio-profile.js` keeps a relative label current ("Refreshed just
now" → "2m ago") and reloads on a 10-minute timer. A full reload rather than a
partial swap: every section is server-rendered, so re-fetching one would mean
re-running every listener in that file against replaced nodes, and browsers
restore scroll position on reload — the only thing a swap would have saved. A
hidden tab is marked stale rather than reloaded, and renews when it is looked at
again, so a background tab costs no request or database read.

**A username is a way to reach that player's page.** `playerName` is the one
component that applies it, and the clock takes a profile href so an archived
seat links through. Deliberately *not* linked: "You", "Anonymous" and "BOT" are
labels, not accounts, and the caller passes an empty href for them — which is
why the archive builds the URL from the raw account username rather than from
the seat *label* it renders. The **live** room links too — `payload.WhiteName` / `BlackName` already carry
each seat's account username (empty for an anonymous human), which is exactly
the test for whether there is a page to reach. `seatColorProfile` is the URL
twin of `seatColorLabel`: same seat resolution, but yielding a link target
rather than a display label, so a seat labelled "You" or "Anonymous" is never
mistaken for one. The match timeline uses `timelineName` for the same reason it
is a component at all — it renders in both the live room and the archive, and
the two must not drift into linking on different rules.

### The hero card (2026-07-26)

The identity card became the page's high-level view: name and title, the two
figures that summarise a whole history (games, time at the board) as tiles
rather than prose, and every rating held — the standalone Ratings card folded
into it. Built as separate blocks on purpose: this is where trophies, awards and
customisation will hang off, and a row of prose has nowhere to put them. The
rating tiles keep their second job as the rating-curve selector, so a player's
categories and their charts stay one list.

"First game" was dropped — the join month already answers "how long have they
been here", and a second date beside it earned nothing. The Record card also
stopped duplicating the bot ladder Phase 5 gave its own section.

**Piece glyphs need an element to hang a rule on.** The chess-piece characters
that stand for a bot's difficulty (♟︎ ♞︎ ♝︎ ♜︎ ♛︎) come from a fallback font whose
baseline sits well below the surrounding text's, so they hung noticeably low
against a name. `.piece-glyph` fixes it — `display: inline-block` +
`line-height: 1` detaches the glyph from the line's leading, and a small
`vertical-align` lift centres it — but that needs markup, and the glyph was
being concatenated into a plain string (`"BOT ♛︎ Queen"`). It now rides beside
the name as its own field (`ProfileGameView.OppGlyph`) so the template can wrap
it. Measured after: the glyph's visual centre and its row's are the same to
within a tenth of a pixel.

Corollary: the glyph is deliberately *absent* from plain-text contexts — the
form readout, pip titles — where there is no element to correct it and it would
hang low again.

### Meta title and "time played" (2026-07-26)

**Account titles are bracketed in bare-text contexts only** — `[GM] drewtest`
in the browser tab, search result and share card; the plain badge stays on the
page. On the page the title is a tinted element visibly separate from the name;
as bare text "GM drewtest" reads as one two-word name, and the brackets restore
the separation the styling was carrying.

**The title quotes one rating: most games played, among settled ones**
(`HeadlineRating`). Both obvious alternatives are worse. An *average* across
categories is not a number — Glicko ratings come from separate pools with their
own populations and deviations, so the mean of a bullet and a rapid rating
describes nobody. The *highest* rewards the fluke: four provisional games at
1800 in a pool they never play would outrank four hundred settled games at
1500, and it is also the value most likely to move next week. Most-played has
the most evidence behind it (most games → lowest RD) and is the rating a player
would name if asked. Provisional ratings are skipped rather than quoted with
their "?" — a title is read without context, so an unsettled number asserted
there is a claim the account has not earned; an all-provisional account simply
gets no number. The **speed group** names it ("1712 rapid") rather than the
exact time control, which is on the page for anyone who wants it.

**"Time played" is wall-clock board time, and worth knowing what that includes.**
`SUM(end_ts - start_ts)` across the account's games. `start_ts` is stamped in
`game.NewOctadGame`, which for deploy variants runs *after* deploy resolves — so
the deploy phase is excluded but the 10s pre-start is not — and `end_ts` at the
moment the result is decided. It therefore counts **both players' thinking**
(two people in one 90-second game are each credited 90 seconds) and any idle
stretch in an untimed game. It is deliberately not derived from the clock:
`moves.move_ms` knows exactly what each side was charged, but it is NULL for
everything archived before 00004, so a clock-derived figure would read as
absurdly small for older accounts. Formatting is `2d 3h` past a day
(`playedLabel`) — collapsing to whole days discarded up to 23 hours, so a player
crossing 24h watched "23 hours" become "1 day" and could reasonably read that as
the number going down.

**Phase 4 — formation intelligence.** What you deploy, what you face, matchup
performance. The differentiator.

### Phase 4 as built (2026-07-26)

`ProfileFormations`, `db.FormationsForUser`, `view/formations.go` + tests, the
`profileFormations` / `formationColumn` / `matchupList` components and the
`.formation-*` / `.matchup-*` CSS.

**The fold from position to name happens in Go, not SQL.** The query groups by
the raw `starting_ofen` and the seat; `opening.Names` turns that into the White
formation, the Black formation and the matchup's proper name. Putting the naming
table in SQL would duplicate the one thing the `opening` package exists to own.
It also keeps the query flat: octad has 12 formations a side, so at most 144
distinct deploy starts × 2 seats — a player with ten thousand games returns the
same couple of hundred rows as one with fifty.

**The seat is what makes a row mean anything.** The same position is "The
Redoubt" to White and something else entirely to Black, so every fold picks the
account's own side first.

**A matchup name is a White-vs-Black clash, so it must be keyed by seat.** First
cut keyed matchups by name alone — and the same name covers two *opposite*
experiences, since the account's score playing one side is the complement of its
score playing the other. Folding them together averaged a strength against a
weakness and reported neither: a player who won every game of a clash as White
and lost every one as Black saw "50%". Matchups are now keyed on
`(name, asWhite)` and each row states its seat, so "Standing Wave · as White
65%" and "Standing Wave · as Black 40%" list separately.
`TestMatchupsSeparateSeats` locks it.

**The figure is a points share, not a win rate.** Wins plus half the draws over
games, so a formation that draws often is not ranked below one that loses often.
Formations under `minFormationGames` (3) still list — having tried something
twice is worth seeing — but show their game count instead of a percentage, since
a percentage off two games is noise dressed as a finding. Best and worst matchups
are drawn from disjoint ends of the same ranked pool, so one clash can never
appear in both lists.

**Phase 5 — activity & social.** The year heatmap, frequent opponents, the bot
ladder redrawn as a Pawn→Queen progression rather than a flat list.

### Phase 5 as built (2026-07-26)

`ProfileActivity` / `ProfileOpponents`, their accessors, `view/activity.go` +
tests, the `profileActivity` / `profileOpponents` / `profileBotLadder`
components, and the `.heatmap-*` / `.opponent-*` / `.rung-*` CSS.

**These three sections sit above the Record card.** They answer "what does this
person do" before the page moves on to "how well do they do it", and they are
what a visitor arriving from a game is most often looking for.

**Scoring figures here are decimal rates, not percentages.** "0.65", not "65%":
this is points per game — a win 1, a draw a half — which is the figure a
scoreboard reports, and a percent sign invites reading it as a win *rate*, which
silently counts draws as losses. `ScoreRate` / `RateClass` tint by which side of
even it falls, with exactly even staying neutral rather than rounded into one.

**The heatmap carries both ramps; the toggle swaps which one the stylesheet
reads.** Volume is sequential in the accent hue; win rate is diverging —
`--loss` through `--draw` to `--win` — with the neutral step at the midpoint,
never a hue there, since a hue at a diverging midpoint implies a third category.
Both classes ship on every cell, so switching a year of squares costs no round
trip and no re-render. The accent is used here despite the ban on it for data
series: that ban is about *identity*, and a single-series magnitude ramp has no
second colour to be confused with.

**Density is relative to the account's own busiest day.** An absolute scale
renders a casual player's whole year at the faintest step — a heatmap that says
nothing to exactly the players it should encourage.

**One rule makes it stretch on desktop and scroll on mobile.**
`grid-template-columns: repeat(53, minmax(var(--cell-min), 1fr))`: on a wide card
the columns grow past the minimum and fill the container exactly (measured gap
0); on a phone the minimum wins and the box overflows and scrolls. The *page*
never scrolls sideways either way, and `lio-profile.js` pins the box to the
recent end — left as it lands it opens on last summer, and someone checking
"have I played this week" would have to discover a horizontal scroll to find out.

**The tooltip lives outside the scrolling box.** `overflow-x: auto` makes
`overflow-y` compute to `auto` as well, so a tip anchored inside the scroller was
cropped the instant it reached above the first row. It anchors to a
non-scrolling `.heatmap-wrap` instead.

**Month labels need a minimum column gap.** Labelling every month change put
"Jul" and "Aug" one column apart, overlapping into "JulAug" — a three-letter
label is wider than one cell, and the year almost always opens mid-month.

**The form strip fills a wide card the same way the heatmap does, but only on
one.** Each group carries a `--pips` flex weight (server-side — CSS cannot count
children) so groups take width proportional to their length and every pip on the
row lands the same size; the pips are sized on the `<li>` wrappers, not the
anchors, since an `<ol>`'s flex items are its list items. The growth is gated to
`min-width: 52rem` deliberately: when the strip wraps, each row distributes its
own slack, so a sparse last row balloons its pips to twice the size of the row
above. Below that width fixed pips and wrapping is what reads consistently.

**Opponents are accounts only.** An anonymous seat is a browser session rather
than a person, so tallying "games against Anonymous" would merge strangers into
one fictitious rival; bots are excluded because they have their own ladder.

**Most played carries a game count between the name and the bar.** The bar shows
the *shape* of a record and the rate its quality; neither says how much evidence
is behind it, and "0.50 over 35 games" is a different claim from "0.50 over two".

**The bot ladder renders every rung, played or not.** It is a progression, so a
gap in it is information — "you have never faced the Rook" — and a list of only
what has been played cannot show what is left. Unplayed rungs dim in place.

Each phase is independently shippable and independently revertible; none blocks
the next except Phase 1, which every later phase reads through.

## Verification

The stats are all aggregates over archived games, so the local dev database
needs real history to render anything. `dev/dev.sh up` plus the permanent test
accounts (`drewtest`, `cdpplayer`) give a substrate; a seeding pass that
archives a spread of games across time controls, formations, results and dates
is worth writing once as a throwaway, since every phase after 1 is unverifiable
against an empty profile.

Visual checks go through the `verify` skill (headless screenshots at mobile
width) in **both themes and at least two board themes** — the accent-retint
interaction described above is invisible on the default green board, which is
exactly the board every screenshot is taken on by default.

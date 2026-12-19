# Following — Architecture Design

Status: **complete** (2026-07-31) — all five phases built: the `follows` table
and its accessors, the write endpoints, the profile's counts and Follow button,
the two list reads and their dialog, the new-follower notification, the home
card's "Following" section, and the header control. Scope agreed 2026-07-30;
decisions marked *(locked)* come from that pass.

A follow-up pass on 2026-07-31 made three changes to what is described below,
each recorded in place: the create-game dialog is mounted site-wide so a
challenge can be sent from any page (see *The create-game dialog is mounted
site-wide*), the header popover's rows carry a sword instead of a follow toggle,
and its "All" link opens the profile dialog directly via a URL fragment (both
under *The header gets a fourth icon*).

Six things came out different from the design below, and each is recorded where
it belongs — the cap lives in `db.Follow` rather than in the handler (see *The
follow cap*), it counts owned rows rather than visible ones (see
`CountFollowing`), one handler serves both write verbs and one serves both list
reads (see *The HTTP surface*), `presence.OnlineIDs` arrived in Phase 2 rather
than Phase 4 because the dialog's online marks are its first caller, the header
popover's endpoint is `/api/follow/mine` rather than `/online` because it lists
the offline follows too, and the presence fold needed a **two-pass** key
resolution rather than the single pass the design assumed (see *The graph
answers membership*).

The feature has three parts. A player can follow another player. A profile shows
how many accounts follow this player and how many this player follows, and each
count opens a list. A signed-in player can see, at a glance, which of the people
they follow are online and free to play.

## The shape of the problem

The site can already name every account that is here right now. The `presence`
package walks the socket directory and returns each connected member with the
two flags that say what they are doing (`message.OnlineMember`: `Playing`,
`Busy`). The home page renders that as the "Active" roster, and the sword
beside a name is offered only to a member who could accept a game.

What the site cannot do is tell one player which of those members they care
about. Every social surface is site-wide. The roster is capped at eight names
and sorted by "at a board first, then alphabetical", so a player who knows three
people can look at the home page and see none of them.

A follow is the missing filter. It is one bit of state — "I want to see this
person" — and every part of this design exists to store that bit once and read
it cheaply.

### The question that sets the design

> Which of the players I follow are online and free right now?

This question is asked often (each home-page poll, each page render for a
signed-in viewer) and must stay cheap as both the player base and one person's
follow list grow. The naive form is expensive:

```sql
-- do not do this
SELECT u.username, ...
FROM follows f JOIN users u ON u.id = f.followee_id
WHERE f.follower_id = $1;          -- read the whole follow list …
                                   -- … then ask the process who is connected
```

That reads every edge a person holds, on every poll, to find the two or three
that matter. It also needs the `users` and `titles` joins to name the results —
names the process is already holding in memory.

The design inverts it. See *The graph answers membership* below.

## Decisions

### A follow is one directed edge *(locked)*

`A follows B` is a single row. There is no request, no accept, no mutual state,
and no "friends" relation. B is told (see the notification below) but cannot
refuse. This matches how the rest of the site treats public information: a
profile already publishes ratings, a record, an activity heatmap and a game
history to anybody.

Rejected: a mutual friendship with an accept step. It doubles the state (a
pending edge is a third value beyond present/absent), it needs its own inbox and
its own expiry, and it answers a question — "may I see you" — that this site
does not ask anywhere else.

### The graph answers membership. Presence answers identity *(locked)*

This is the core of the design.

The process already knows the **identity** of every connected member: username,
title, `Playing` and `Busy`, keyed by account id. The database is asked one
question only, and it is a set-membership question:

> Of these N account ids that are online, which do I follow?

```sql
-- name: FollowedAmong :many
SELECT followee_id FROM follows
WHERE follower_id = $1 AND followee_id = ANY ($2::bigint[]);
```

The properties that follow from this are the reason to do it this way:

- **Cost is bounded by the online population, not by the follow list.** A player
  who follows 500 accounts costs the same as one who follows 3, because the
  scan is driven by the (small) array of connected ids.
- **It is an index-only scan on the primary key.** `follows` has no other
  columns to fetch for this query.
- **No joins.** No `users`, no `titles`, no `ratings`. The caller already holds
  the username, the title and the two state flags for every id in the answer;
  re-reading them from Postgres would be a second, worse copy of what
  `presence` just produced.
- **It is exact.** There is no cache to invalidate, so a follow made one second
  ago is visible in the next poll.

The seam matches the one `presence` already uses with `room`: `presence.Online`
takes the `seated` overlay as a parameter rather than importing `room`. Here,
the caller holds the presence snapshot and passes the ids down; the `db` layer
returns ids and never sees a `message.OnlineMember`.

**`presence.Online` must expose the map it already builds.** It folds sessions
into one record per member in a local `named` map and then discards everything
but a capped, sorted display slice. The snapshot grows one field:

```go
type Snapshot struct {
    Total    int
    Members  []message.OnlineMember          // capped + sorted, for display
    Anon     int
    Accounts map[int64]message.OnlineMember  // uncapped, keyed by account id
}
```

`Accounts` is the same data the walk already produced, so exposing it costs
nothing. `Members` stays the display roster and stays capped — a "Following"
section must be able to name somebody who is 40th in the site-wide roster.

**Fold presence by account id, not by username.** `presence.Online` used to key
its fold on the lowercased username, with the comment that one account on two
devices is one player. The account id is that identity directly, and it is
already on every socket (`channel.Socket.Acct.ID`). Keying on it makes
`Accounts` free and removes a string comparison from the hot walk.

One consequence: `message.OnlineMember` gains an `ID int64`, and the seated
overlay must set it. `room.snapshot()` builds those records from `r.players`,
which carries `*p.UserID` (already read this way in `room/moderation.go`). An
anonymous seat keeps `ID == 0` and `Username == ""`, and is counted as anonymous
exactly as it is today.

**The fold needs two passes, which the design did not anticipate.** The two
sources need not agree about whether a record carries an id: a socket always
knows it, but a seated overlay built by hand — as the presence tests build one —
might not. A single pass that keyed id-bearing records one way and id-less ones
another therefore *split* one person across two buckets and counted them twice,
which is the exact double-count the fold exists to prevent. `TestPlayingWinsAcrossAccountSessions`
caught it immediately.

So `Online` now walks the directory twice: the first pass learns which id each
online *name* belongs to, and the second folds, letting an id-less record borrow
the id another of that person's sessions reported. The by-name bucket survives
as a last resort for a record with no id anywhere, where it is a genuine
fallback rather than a splitter.

### Counts and lists are public *(locked)*

Anybody can see who follows a player and who a player follows, signed in or not.
This is consistent with the rest of the profile, and the counts are derivable by
anyone who can read the lists anyway.

Two consequences:

- **A closed (banned) account publishes nothing here either.** The profile page
  already replaces every statistic with a neutral card for a banned account
  (`ProfileModel.Closed`). The follow block is inside that rule: no counts, no
  lists, no follow control.
- **A banned account is excluded from everybody else's lists *and* from
  everybody else's counts.** The count and the list must agree, so both carry
  the same `banned_until` filter that `db/query/community.sql` uses. The edge
  row itself is left alone: a ban is not a delete, and an expired ban restores
  the row to both.

### A new follower is a notification. Nothing else is *(locked)*

When A follows B, B gets one durable notification: "A is now following you",
linking to `/@/A`. This reuses the notification system whole — one new `kind`
value, the existing table, the existing socket delivery, the existing panel.
There is no new transport and no new client.

Explicitly **not** built:

- "Somebody you follow came online."
- "Somebody you follow started a game" (with a spectate link).

Both need something the site does not have: a presence **event stream**.
`presence` is a snapshot walk with no notion of an edge, and adding one is not a
small job. A socket opens and closes on every page navigation, so a naive
connect/disconnect event would fire constantly, would need debouncing to avoid
flapping a member offline while they walk from the home page to a room, and
would need a reverse fan-out ("who follows this account?") on each event. That
is a feature of its own. See *Deferred*.

### Two surfaces, two liveness tiers *(locked)*

| Surface | Freshness | Cost |
|---|---|---|
| Home players card, "Following" section | Live — rides the existing 5s htmx poll | One extra query per poll |
| Header people button + popover | Fresh at render; refreshed when the popover opens | One query per signed-in render |

Neither is pushed. Making the header badge live needs the presence event stream
that was just declined, so the honest design is a number that is true when the
page is painted and true again when the menu is opened. Every navigation
repaints the header, and this site is navigated constantly.

The home card is the surface where the question actually gets asked ("who can I
play?"), and it is live because the poll it rides is already there.

### The create-game dialog is mounted site-wide

The header mounts `createGameModal` on **every** page. The following popover
rides in that same header, so its sword has to open something wherever it is
clicked; before this the dialog lived on the home and player pages only, and the
sword had to hide itself everywhere else.

What a seat suppresses is the **challenge affordance**, not the dialog.
`canChallenge` gained a `v.Seated` test, so a viewer who already holds a seat
gets no sword in the roster or the popover and no Challenge button on a profile
— a challenge issued from the board you are sitting at would commit you to a
second game you cannot play. The rule is now symmetric with the one that hides
the control for a *busy target*.

Gating the dialog itself on `Seated` was tried first and is wrong: the home
page's Quick Game and "Create a custom game" buttons open the same dialog, and
a player with a game in one tab must still be able to use them in another. A
missing dialog leaves those buttons dead rather than refused.

The client cannot work out whether the viewer is free, so the panel carries the
answer as `data-can-challenge`. The presence of `#modalCreateGame` no longer
says anything about it.

### The header gets a fourth icon, conditionally

`arch/NOTIFICATIONS.md` rejected a second header widget for challenges, and the
reason still holds: "the header is already narrow. The wordmark, the account
name, the preferences button and the theme button are there now. A fourth icon
makes the account name shorter on a telephone."

The mitigation is that this control **renders only for a viewer who follows at
least one account**. A new account never sees a fourth icon. Following somebody
is what creates it, which also makes the control self-explanatory when it
appears.

The count that gates it and the count on its badge come from one query, so the
gate is free (see `FollowSummary` below).

### No denormalized counters *(locked)*

There is no `users.followers_count`. Counting is a scan of one index over a set
that is small for every real account, and it is read on a profile render, not on
a poll. A counter column costs two extra writes per follow, a correctness
problem the first time a delete path forgets it, and a repair job.

If a profile ever gets hot enough to care, the answer is the TTL cache pattern
already in `db/community.go`, not a column.

## The schema

`db/migrations/00023_follows.sql`:

```sql
-- +goose Up

-- The follow graph: one row per directed edge (arch/FOLLOWING.md).
--
-- The pair IS the row. There is no surrogate id: a generated key would add 8
-- bytes plus its own unique index to a table whose whole content is two
-- integers, and nothing would ever read it. The primary key doubles as the
-- uniqueness constraint that makes a repeated follow a no-op.
CREATE TABLE follows (
    -- the account that follows. CASCADE: an account's outgoing follows have no
    -- meaning once the account is gone.
    follower_id BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    -- the account being followed. CASCADE for the same reason: a follow of a
    -- deleted account points at nobody.
    followee_id BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    -- when the follow happened. It orders both lists (newest first), and it is
    -- the only fact about a follow beyond its existence.
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (follower_id, followee_id),
    -- a self-follow is not a thing that can be meant
    CONSTRAINT follows_not_self CHECK (follower_id <> followee_id)
);

-- The reverse direction: "who follows this account". The primary key already
-- serves the forward direction (a person's following list, and the membership
-- probe behind the online filter), so this is the only additional index the
-- table needs.
CREATE INDEX follows_followee_idx ON follows (followee_id);

-- +goose Down
DROP TABLE IF EXISTS follows;
```

Two indexes, one per direction, and nothing else. An edge costs about 48 bytes
of heap plus its two index entries.

**Why the indexes do not carry `created_at`.** Both lists are ordered newest
first, which means a sort. Covering that with `(follower_id, created_at DESC)`
and `(followee_id, created_at DESC)` would let Postgres skip the sort — and
would make the primary key a third index that duplicates the first column of one
of them. A follow list is tens to a few hundred rows; sorting that is free, and
the storage saved is not.

`db/migrations/00024_follow_notifications.sql` adds the notification kind, in
the same shape as `00022_challenge_notifications.sql`:

```sql
-- +goose Up
ALTER TABLE notifications DROP CONSTRAINT notifications_kind_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_kind_check
    CHECK (kind IN ('mod_action', 'milestone', 'system', 'challenge', 'follow'));
-- +goose Down
-- (reverse, dropping 'follow')
```

`db.KindFollow` joins `NotificationKinds` in `db/notifications.go`, and the
client's row renderer in `lio-notify.js` gets an icon for it. A follow
notification carries no expiry and no action buttons: it is an ordinary durable
row that links to a profile.

## The queries

All in `db/query/follows.sql`, generated by `sqlc` into `db/gen`, wrapped by
`db/follows.go` in the established style (a nil `Pool` returns zero values, so a
Postgres-less local dev server simply has no follow feature).

```sql
-- name: Follow :execrows
-- Idempotent. execrows is 1 when a new edge was created and 0 when it already
-- existed, which is exactly the test the caller needs: notify on 1, stay quiet
-- on 0. Without it, unfollow/refollow would be a notification generator.
INSERT INTO follows (follower_id, followee_id)
VALUES ($1, $2)
ON CONFLICT DO NOTHING;

-- name: Unfollow :execrows
DELETE FROM follows WHERE follower_id = $1 AND followee_id = $2;

-- name: FollowedAmong :many
-- The online filter. See arch/FOLLOWING.md — the cost is bounded by the size of
-- the id array (who is connected), not by how many accounts $1 follows.
SELECT followee_id FROM follows
WHERE follower_id = $1 AND followee_id = ANY ($2::bigint[]);

-- name: FollowSummary :one
-- Everything the header needs, in one read: how many accounts this viewer
-- follows (which gates the control) and how many of them are online (the
-- badge). One scan of the primary key, filtered against the connected ids.
SELECT count(*)                                                   AS following,
       count(*) FILTER (WHERE f.followee_id = ANY ($2::bigint[])) AS online
FROM follows f
         JOIN users u ON u.id = f.followee_id
WHERE f.follower_id = $1
  AND (u.banned_until IS NULL OR u.banned_until <= now());

-- name: FollowCounts :one
-- The two numbers on a profile.
SELECT (SELECT count(*) FROM follows f JOIN users u ON u.id = f.followee_id
        WHERE f.follower_id = $1
          AND (u.banned_until IS NULL OR u.banned_until <= now())) AS following,
       (SELECT count(*) FROM follows f JOIN users u ON u.id = f.follower_id
        WHERE f.followee_id = $1
          AND (u.banned_until IS NULL OR u.banned_until <= now())) AS followers;

-- name: ListFollowing :many
-- One page of "accounts this player follows", newest follow first.
SELECT u.id, u.username, t.code AS title_code, t.name AS title_name
FROM follows f
         JOIN users u ON u.id = f.followee_id
         LEFT JOIN titles t ON t.id = u.title_id
WHERE f.follower_id = $1
  AND (u.banned_until IS NULL OR u.banned_until <= now())
ORDER BY f.created_at DESC
LIMIT $2 OFFSET $3;

-- name: ListFollowers :many
-- The mirror. Same shape, so one Go type and one client renderer serve both.
SELECT u.id, u.username, t.code AS title_code, t.name AS title_name
FROM follows f
         JOIN users u ON u.id = f.follower_id
         LEFT JOIN titles t ON t.id = u.title_id
WHERE f.followee_id = $1
  AND (u.banned_until IS NULL OR u.banned_until <= now())
ORDER BY f.created_at DESC
LIMIT $2 OFFSET $3;

-- name: RecentFollowNotice :one
-- Has this account already been told about this follower today? Suppresses the
-- follow/unfollow/refollow loop as a notification generator. It rides the
-- existing notifications_recent_idx (user_id, created_at DESC), so it needs no
-- index of its own: the range is one day of one account's messages.
SELECT EXISTS (SELECT 1
               FROM notifications
               WHERE user_id = $1 AND actor_id = $2 AND kind = 'follow'
                 AND created_at > now() - INTERVAL '1 day') AS found;
```

**Lists carry no rating.** A rating would need the `DISTINCT ON` sub-select that
`ListTopRated` uses, per row. The list is a directory of people; the name links
to the profile that holds the numbers.

**Paging is offset-based**, 25 to a page, matching `ListGamesForUser`. Keyset
paging on `(created_at, followee_id)` is the upgrade if a list ever gets deep
enough to care, which for a follow list it will not.

## The HTTP surface

One package, `www/handlers/api/follow`, wired at `/api/follow` behind
`middleware.AuthAPILimiter()` (the same limiter as the other account-reachable
groups).

```
GET    /api/follow/mine                — the viewer's followed players, online first
POST   /api/follow/:username           — follow
DELETE /api/follow/:username           — unfollow
GET    /api/follow/:username/followers — public list, ?page=N
GET    /api/follow/:username/following — public list, ?page=N
```

The first is `/mine`, not `/online` as designed: it lists the viewer's offline
follows too, muted, because the control is also their "who do I follow" entry
point. A name that says only half of what it returns is worse than a longer one.

The two writes are **one handler**, dispatched on the HTTP method. Everything
except the single `db` call — the gate, the lookups and every refusal — is
shared between them, and two copies of that list would be two places to forget
the same check.

> Register `/online` **before** the `:username` routes. This is the same trap
> that `/@/<username>` and `/game/:uuid` document against the room wildcards in
> `www.go`. There is deliberately no `GET /api/follow/:username`, so `/online`
> is the only static-versus-parameter collision and route order settles it.

Rules the handlers enforce, none of which the client is trusted for:

- The two writes are scoped to the session. The follower is always the
  signed-in account; no handler accepts a follower id. This is the rule that
  makes package `me` safe, applied here.
- A write refuses an anonymous caller, an unknown username, the viewer's own
  name (case-insensitively, like `canChallenge`), and a banned target.
- A write past the follow cap is refused with a message that names the cap.
- Both writes answer with the new state (`{"following": true, "followers": 128}`)
  so the button can settle without a second request.
- The two list reads are public and cacheable for a few seconds at most; they
  are `no-store` for a signed-in caller, because the response embeds the
  viewer's own follow state per row (see the modal below).

### The follow cap

An account may follow at most **1000** others (`db.MaxFollowing`). This is an
abuse bound, not a product limit: it bounds one account's contribution to the
table and to the cost of every query above.

It is enforced **inside `db.Follow`**, not in the handler, so every caller
inherits it rather than each new one having to remember. `db.ErrFollowLimit` is
a distinct error because the caller has something specific to say about it; a
generic failure would read as a bug.

The check counts with `CountFollowing`, which is deliberately *unfiltered* —
unlike every other count here, it does not exclude banned accounts. The cap
bounds rows this account owns, and a row pointing at a banned account occupies
the storage the cap exists to bound. It is also an index-only count of the
primary key with no join, which is what makes it cheap enough to run before
every follow.

The check is not atomic with the insert, so two concurrent follows from one
account can both pass it and land at `MaxFollowing+1`. That is acceptable: this
bounds storage against a script, and a cap overshot by one row under a
deliberate race has not failed at that.

### The notification

`notifyFollowed` runs after a `Follow` that reports a *created* edge — so
re-pressing a button nobody moved announces nothing — and consults
`db.RecentFollowNotice` first. This is the established producer shape
(`www/handlers/api/mod/actions.go`, `handle_room.go`): `notify.Push` writes the
row and delivers it to whatever socket the recipient already holds.

**The body names nobody.** It reads "You have a new follower", and the follower
is identified by `actor_id`. That is 00021's stated rule — the panel resolves
that id to a *current* username on every read, so a rename does not leave an
old name sitting in somebody's list. The row then renders as:

```
[users icon]  You have a new follower
              cdpplayer · just now
```

The **link** is the one copy of the name (`/@/<username>`) and the one part a
rename can make stale. Accepted trade: a notification worth clicking beats one
that is always correct and goes nowhere, and the name shown beside it is
resolved live either way.

Nothing is pushed on an unfollow. Being unfollowed is not news anybody needs,
and a site that reported it would be a site people are careful on.

The row wears the `--win` tint rather than the `--accent` every neutral kind
already has: a new follower is good news, and the panel's left border is where
it can say so.

**The mark is a drawn icon, not an emoji.** This one is the lucide "users"
glyph — the same glyph the home page's *vs Human* button carries (`iconUsers` in
`view/components.templ`) — stroked in `currentColor` so it sits in the row like
the rest of the site's chrome. `lio-notify.js` grew an `svgGlyphs` map, checked
before the emoji map, and its `icon()` helper now takes `[tag, attrs]` pairs
alongside path strings so a `<circle>` need not be written as two arcs.

That map is now the only one. On 2026-07-31 the remaining emoji marks (🛡, 📈,
⚙, 💬) were replaced by the site's own linework — an emoji is whatever the
reader's operating system decided it looks like, at a weight nothing else on the
page shares. Every kind is drawn, each one copied from the glyph the site
already uses for that idea, so a row's mark and the surface it points at agree:
`iconChart` for a milestone, `iconGear` for a system message, `iconMessage` for
the feedback row, lucide "shield" for a moderation decision. **The challenge row
had no glyph at all** and was falling back to a bare bullet; it now carries
`iconSwords`, the same crossed swords as every other challenge control. An
unknown kind falls back to lucide "info" rather than to a character. New kinds
belong in `glyphs`.

### The row follows back *(built 2026-07-31)*

The message says somebody is worth a look. The row now lets the reader answer it
without leaving the panel: a follow row carries the same two-state toggle the
follow lists render (`.follow-mini`), reading **Follow back** / **Following**.

```
[users icon]  You have a new follower        [ Follow back ]
              cdpplayer · just now
```

**The server sends the relationship, not the button.** `NotifyItem.Follows`
(`fw`) means "the reader already follows this actor". A field meaning "offer a
follow-back" would have nothing left to say the moment it was pressed, and the
control would vanish from under the reader with no way to undo a misclick. Two
states is also what `.follow-mini` already paints, everywhere else on the site.

**It is resolved once per page of rows, not once per row.** The panel's list
gathers the actor ids of its follow rows and asks `db.FollowedAmong` — the same
batched probe every other follow list makes — while an arriving message probes
`db.IsFollowing` for its single actor. That difference in cost is why
`notify.Item` takes a `FollowLookup` function rather than a resolved flag: the
mapping from a stored row to the wire shape stays the *only* one (the rule
`notify.Item` exists to enforce), and the compiler still makes every caller
answer the viewer-relative question. A `nil` lookup means "do not ask", which is
what a page of rows with no follow among them passes. `db.Notification` grew
`ActorID` to carry the id the name alone cannot answer with.

**A row with both a link and a control is two surfaces.** A button inside an
anchor is not valid HTML and every press would navigate, so the row becomes a
block and its own link moves inside as `.notify-row-link` — the roster pill's
split, for the same reason: a person, and what you can do with them. The link
keeps the row's flex layout, so a row with a button and one without put their
text on the same line. A follower who has since deleted their account leaves no
name, so that row stays a plain link with nobody to follow.

Pressing the toggle is left to bubble to the panel's read handler. Acting on a
message is dealing with it, so the row stops being new. That handler now marks
the *cached* row read as well as the DOM one: most rows navigate away on that
click and never notice, but a row pressed and stayed on would have its mark
restored by the next re-render.

**Nothing in the toggle holds a reference to its own button or item**, and this
is the one thing here that was a real bug before it was a rule. The panel
rebuilds its rows from the cache whenever a frame arrives while it is open — and
the read the press itself triggers is such a frame — while reloading the list
replaces the item objects wholesale. So the write landed, and then painted a
button that was no longer on the page: the edge changed and the label did not.
The press, the in-flight guard and the repaint all go through the row id, and
the button is rendered from the cached item every time
(`syncFollow`/`paintButton` in `lio-notify.js`). Any future per-row control in
this panel has the same constraint.

## The UI

### Profile: the control and the two counts

The hero grows one line under "Member since", and one button beside Challenge:

```
  GM drewtest
  Member since March 2026
  128 followers · 34 following          ← both are buttons; each opens the modal
  [ Challenge ]  [ Follow ]
```

- The Follow button follows the same visibility rule as the sword: hidden on
  your own page, hidden for a logged-out viewer, hidden for a closed account.
  Unlike the sword it is **not** hidden for a busy player — following somebody
  who is mid-game is exactly when you would want to.
- It toggles in place to a "Following" state. No layout shift: the button keeps
  its box and swaps its label and tint, per the site's standing rule.
- Both counts become buttons for every visitor, signed in or not, because the
  lists are public. A count of zero renders as a plain figure instead, rather
  than as a button that opens an empty list. *Phase 1 renders both as plain
  figures: there is no list to open yet, and a button that does nothing is
  worse than a number.*
- The counts line renders whenever the control does, **including at zero**. The
  button's whole effect is on the number beside it, and a figure that appeared
  only on the first press would read as the page changing shape under the
  person pressing it. For a visitor who cannot act, the line is hidden at zero
  (`FollowView.Show`), on the same reasoning `LifetimeView` uses.
- The button carries a status line *inside* the action row (`.follow-status`),
  so the row keeps the buttons' height and a message costs no reflow. It is
  where a refusal lands — the cap, a rate limit, a dropped network — and it is
  `aria-live`, which is what actually announces a state change that a tint and
  an `aria-pressed` flip would not speak.

`ProfileModel` gains `Followers`, `Following` (formatted strings, via the
existing `commas` helper), `ShowFollow` and `IsFollowing`. The counts join the
`errgroup` fan-out in `fillProfileStats`; the viewer's own edge is resolved in
`fillViewerH2H`'s neighbourhood, since it has the same "signed in, not
yourself" precondition.

### The modal

One modal component, two tabs (Followers / Following), opened on whichever
count was clicked. Tabs rather than two modals: the two lists are the same
shape, and comparing them is a thing people do.

The rows are rendered **in the client**, from JSON, for the reason
`arch/NOTIFICATIONS.md` gives for the notification panel: the list is paged, so
a Go renderer and a JavaScript renderer would both exist and would drift. The
first page loads on the first open; the tab remembers that it loaded.

Each row is: title badge, username (links to the profile), an online dot when
the account is connected, and — for a signed-in viewer looking at somebody other
than themselves — a Follow/Following toggle. That last field is why the
response is per-viewer: the handler resolves the viewer's edges to the page's 25
ids with one more `FollowedAmong` call, bounded by the page size.

Ordering is newest-follow-first and does **not** float online members to the
top. The list is a directory and paging must be stable; a row that jumps pages
because somebody opened a tab is worse than a row that is one line lower.

### Home players card: the "Following" section

`playersCard` gets a section above the "Active" roster:

```
  Players
  ── Following ────────────────────
  ● nova  [⚔]        ● kestrel playing
  ── Active ───────────────────────
  …
```

It lists only the followed members who are **online**, with the same
`roster-chip` component, the same `playing`/`waiting` tags and the same
`canChallenge` rule for the sword. Available members sort first — this section
exists to answer "who can I play right now", so the sortable answer leads.

It renders nothing when nobody followed is online, matching the card's existing
rule that an empty section is absent rather than an empty state. A member shown
here is **not** repeated in the "Active" roster below.

**The viewer is absent from "Active" too** (`rosterFor`). They know they are
here; their own chip is the one row in the list with nothing to do, since
canChallenge never offers a sword against yourself; and the section is for
finding somebody else. They stay in the headcount beside it, which counts the
site rather than the list.

Both exclusions happen after presence has capped the roster for display, so a
viewer who follows several online players sees fewer than the eight names the
cap allows. That is a property of the cap, not a bug in the filter, and it is
left alone: the card is a teaser, the headcount says how many more there are,
and moving the cap after the filter would mean either an uncapped sort on every
poll or a second walk.

`homeActivity()` already holds the presence snapshot and the viewer. It gains:
the ids from `online.Accounts`, one `db.FollowedAmong` call, and a map back
through `online.Accounts` to `[]message.OnlineMember`. `message.Community`
gains a `Following []OnlineMember` field.

### Header: the people button

A fourth `hdr-icon-btn`, left of the bell, rendering only when
`viewer(ctx).Following > 0`. It carries a count badge of how many are online,
in the shape of `notifyDot`, and opens a popover built exactly like
`notifyPanel`: hidden by default, opened by `navScript`, dimmed behind the
shared scrim, reset on a bfcache restore.

The popover lists the online ones first (with tags and swords) and the offline
ones below, muted. It fetches `/api/follow/mine` on open, so the list is current
even on a page that has been open for an hour; the badge that invited the click
came from the render.

**Its rows carry a sword and no follow toggle.** These are people the viewer has
already chosen; the only thing a toggle could do here is undo that choice by
accident, and the panel exists to start a game with one of them. The profile's
dialog is the opposite case — a directory of people you may not know yet — so it
keeps the toggle and has no sword. One `rowEl`, two option sets.

**"All" opens the whole list.** It links to `/@/<viewer>#following`, and
`lio-follow.js` reads the fragment (on load and on `hashchange`, since clicking
it while already on your own profile navigates nowhere) to open the dialog on
that tab. `#followers` works the same way, which also makes both lists
linkable.

`Viewer` gains two fields, populated by one `FollowSummary` call in
`viewerFrom`, beside the `UnreadNotifications` read that already happens there:

```go
Following       int64 // gates the control
FollowingOnline int64 // the badge
```

**The presence walk needs a cache for this path.** `viewerFrom` runs on every
signed-in page render, and `channel.Connected()` walks and snapshots every
`SockMap`. That walk is fine on the home poll; it is not fine per render. The
presence package therefore grows one TTL-cached accessor:

```go
// presence.OnlineIDs returns the account ids connected anywhere on the site,
// behind a short TTL so concurrent renders share one walk.
func OnlineIDs() []int64
```

Same pattern as `panelCache` in `db/community.go`. A TTL of about 2 seconds
bounds the staleness to less than the home page's own poll interval, so the
badge and the card can never visibly disagree. Callers that already hold a fresh
snapshot (the home path) use it directly and never touch the cache.

If that walk ever becomes hot anyway, the escalation is the account→socket index
that `channel.SendToAccount` already names as its own trigger: "Add that index
only if this walk ever becomes hot."

## Phases

1. **The graph.** ✅ Built 2026-07-30. `00023_follows.sql`,
   `db/query/follows.sql`, `db/follows.go`, `www/handlers/api/follow`, the hero
   counts and the Follow button (`view/follow.templ`, the `follow` block in
   `lio-profile.js`), `db/follows_test.go` and a view smoke test. Verified end
   to end in a browser: the button toggles, the count follows it, its width
   does not change across states, and the state survives a reload.
2. **The lists.** ✅ Built 2026-07-30. `ListFollowers` / `ListFollowing` /
   `FollowedAmong`, the two list endpoints, `presence.OnlineIDs`, the dialog
   (`followModal`) and its client renderer (`lio-follow.js`), the counts as
   openers, the per-row follow toggle. Verified in a browser: 25 rows then
   *Load more* appends the remaining 6, tabs keep their own loaded pages, the
   viewer's own row carries no button, an anonymous reader gets the lists and
   no buttons, and the dialog holds one height across every state.

   One correction came out of that run. The dialog was sized with `max-height`
   and so re-centred itself when a thirty-row list was swapped for a three-row
   one, moving the close button out from under the cursor that had just used
   it. It is a fixed height now; see the `.follow-modal` note in `app.css`.
3. **The notification.** ✅ Built 2026-07-30. `00024_follow_notifications.sql`,
   `db.KindFollow`, `db.RecentFollowNotice`, `notifyFollowed`, the drawn
   "users" glyph and the `kind-follow` tint. Verified across two browser contexts: cdpplayer
   follows cdpchallenger, and the badge appears on cdpchallenger's bell **with
   no reload** — it arrives on the `/socket/me` that page already held. The
   suppression holds too: unfollow and refollow inside the window leaves the
   panel with exactly one follow row.
4. **Presence integration.** ✅ Built 2026-07-31. `message.OnlineMember.ID`, the
   id-keyed two-pass fold in `presence.Online`, `Snapshot.Accounts`, the seated
   overlay carrying its id, and the home card's "Following" section
   (`rosterChip` extracted so both sections render the same row).
   `presence.OnlineIDs` had already landed in Phase 2.
5. **The header control.** ✅ Built 2026-07-31. `db.FollowSummary`, the two
   `Viewer` fields, the badged button, the popover wired into `navScript` like
   the other three, `/api/follow/mine`, and `lio-follow.js` split so one row
   renderer serves both the dialog and the popover.

   Two things the browser run caught. The badge landed on the **theme toggle**:
   `.notify-dot` is absolutely positioned and the new button was not a
   positioning context, so the dot escaped to the header's control cluster —
   hence `.hdr-badged`. And the popover was `w-72`, which truncated a name
   sitting beside an ONLINE tag, a sword and a Following button; it is `w-80`
   now, matching the bell's.

Phases 1–3 touch only new code plus the profile page. Phase 4 is the one that
edits a hot, shared path (`presence.Online`), so it lands on its own with the
presence tests green.

## Testing

- `db/follows_test.go` — against the local Postgres, in the style of
  `db/ratings_test.go`. Built: idempotent follow (`execrows` 1 then 0) and
  unfollow, direction (a follow is not mutual), the self-follow refusal at both
  the accessor and the CHECK constraint, the counts including a banned account
  leaving and returning on an unban, the cap (filled with two bulk statements
  rather than a thousand round trips) and the slot freed after it, and the
  cascade in both directions. Phase 2 added: list ordering (newest first),
  paging that neither repeats nor skips a row, a banned account leaving the
  list *and* its count together, and `FollowedAmong` returning exactly the
  followed subset — plus its two no-query paths (an anonymous viewer, an empty
  probe set).
  Phase 3 added the day-window suppression: nothing on record speaks, the same
  pair inside the window is silent, a different follower is not, and an aged
  row stops suppressing.
- `www/handlers/api/follow/follow_test.go` — `pageParam`, the one
  client-controlled input on the list endpoints, which feeds OFFSET directly.
  Note that `page=+3` arrives as `" 3"`: `+` is a space in a query string, so
  it is not a number and lands on page 1.
- `presence_test.go` — the id-keyed fold. The pre-existing tests already cover
  one account on two sockets folding to one member, and one of them is what
  caught the single-pass bug. Added: `Accounts` is uncapped while `Members` is
  capped, `Accounts` is produced even at limit 0, an anonymous session never
  reaches it, and a seated overlay carrying its id folds with the socket record
  rather than beside it.
- `www/handlers/home_following_test.go` — `withoutFollowed`, the split between
  the players card's two sections.
- A handler test for the write path's refusals (anonymous, self, unknown,
  banned, over the cap). Note the standing gotcha: a handler that publishes on
  the bus needs `bus.Up()` in the test.
- `view/smoke_test.go` — the profile hero with and without the follow control,
  the players card with a Following section, the header with and without the
  people button.

## Deferred

- **"Somebody you follow came online."** Needs a presence event stream with
  debouncing across navigations, plus a reverse fan-out per event. It is a
  feature, not a wiring job. If it is ever built, the header badge in this
  design becomes live for free.
- **"Somebody you follow started a game."** Same machinery, hung off room state
  transitions instead of socket connects. The spectate link makes this the more
  valuable of the two.
- **Blocking.** The counterpart to following — "this person may not follow me,
  challenge me or message me". It is a separate table with a separate meaning
  and it belongs with a broader anti-harassment pass, alongside the existing
  report queue. `follows` is designed so that a `blocks` table can filter it
  later without changing this schema.
- **A follows-only game filter** ("only accept challenges from people I
  follow"). It is a settings question, not a graph question.
- **Ratings in the lists.** Deliberately absent; see the note above.
- **Mutual-follow marking** ("follows you back" on a row). Cheap to add later —
  one `FollowedAmong` in the reverse direction over the same page of ids — and
  left out of the first build because it is decoration.

## Open questions

- **Does the "Following" section on the home card push the online roster below
  the fold on a phone?** The card already stacks Active / Arrivals. Three
  sections may be one too many at 400px, in which case the Following section
  caps at 5 names with the rest in the header popover.
- **Should a follow survive the followee's ban permanently?** Today it does (the
  row is untouched; both sides simply stop seeing it). A permanent ban makes
  that row dead weight forever. A cleanup that deletes edges pointing at
  accounts banned to `'infinity'` is possible, and is deliberately not in scope
  until there is evidence that it matters.

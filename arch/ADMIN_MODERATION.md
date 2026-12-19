# Site Administration & Moderation — Architecture Design

Status: **complete** — all five phases built (2026-07-25/26): roles, sanctions,
audit log, enforcement, public player pages, the moderation bar, runtime site
controls, the report queue, and the live ops view. Decisions marked *(locked)*
were chosen 2026-07-25.

## The shape of the problem

Two facts about lio determine everything below.

**There is no user-generated content.** No chat, no bios, no avatars, no forum.
The only free text a player publishes is their username, already gated at
registration by `auth/username.go` (pattern + reserved list + naughty-word
filter). So this is not content moderation — there is no queue of posts to
review, no delete-and-hide primitive to build. The entire object model is *one
user row*, and the console is account-centric.

What is left to moderate is **accounts and play behavior**: engine assistance
in rated games, rating manipulation between alt accounts, serial
abandonment/stalling, and the occasional username that beat the filter.

**Anonymous play is a first-class feature.** Anyone can play without an
account; only *rated* play requires one. An account ban therefore removes an
identity, a rating, and rated play — it does not remove access to the site. This
is an **identity sanction, not an access sanction** *(locked)*, and the UI
should say so plainly rather than implying an eviction it can't deliver. IP and
device bans are explicitly rejected: high collateral (shared NATs, households,
mobile carriers), trivially evaded, and they would be the only place in the
codebase that treats a network address as an identity.

## What already exists to build on

- **Sanction enforcement**: `sessions` + `db.DeleteSessionsForUser` + the ≤30s
  `sessionCache` with `cacheDrop`. Revoking rows and dropping cache entries at
  ban time makes a ban bite immediately instead of within the cache TTL.
- **The gate pattern**: `authed()` in `www/handlers/api/account/admin.go` is
  exactly the shape a `modOnly()` / `adminOnly()` guard should copy. (Note that
  file's "admin" means *self-service account admin* — password, sessions — and
  is unrelated to site administration. The naming collision is worth resolving
  when this lands.)
- **Identity threading**: the title work (`00014_titles.sql`, `src/title`)
  established the exact path a new account attribute takes to the render layer.
  Role follows a *shorter* version of it — seats never moderate, so
  `player.Player` is untouched.
- **Profile data**: `ListRatingsForUser`, `HeadToHead`, `CountGames` already
  exist. `ListPlayerGames` is keyed by session **uid**, not `user_id`, so the
  profile page needs one new query (`ListGamesForUserID`) against the
  `white_user_id`/`black_user_id` FKs.
- **Live ops data**: `presence.Online()`, the `tv` event stream, `room`'s
  `sync.Map` + `HomeListing`, and the stats API already compute nearly
  everything an ops view would show.
- **Route precedent**: `/game/:uuid` is registered *before* the `/:id` and
  `/:id/:num` room wildcards precisely so a literal path isn't captured as a
  room id. Profile routes need the same treatment.

## Two surfaces

*(locked)* Moderation lives on **player pages**, not in a monolithic console:

**`/@/<username>` — the player page.** Public to everyone: title badge,
username, per-time-control ratings, games played, join date, recent games. This
is a real gap today — nothing on the site links a name to a history — so the
moderation work ships a user-facing feature as its substrate. Moderators
additionally see a **mod bar** on the same page: set title, set role (admin
only), ban with duration + reason, prior actions taken against this account,
and open reports naming them. Registered before the room wildcards.

**`/mod` — the console.** Everything that isn't about one specific player: the
live ops view, the reports queue, the global audit feed, and site controls. Not
a player search box — searching for a player just navigates to their page.

## Permission model

*(locked)* A single ordered column, **not** a roles table. This is the deliberate
opposite of the titles decision: titles are pure display data, so they belong in
their own table where wording can change freely. Roles are **code-coupled** —
the server has to know what `mod` may do — so a role that isn't in the code is
meaningless, and the schema should say so.

```sql
users.role TEXT NOT NULL DEFAULT 'player' CHECK (role IN ('player','mod','admin'))
```

- `player` — everyone.
- `mod` — ban/unban, forced rename, resolve reports. **Cannot act on another
  `mod` or `admin`**, enforced server-side and not merely hidden in the UI.
- `admin` — everything, plus role changes and site controls.

The **first admin is bootstrapped in SQL** (`UPDATE users SET role='admin'
WHERE …`), exactly like titles today. No UI path can mint the first one.

A new leaf package `src/role` mirrors `src/title`: `type Role string`, the three
constants, and `AtLeast()` / `CanModerate()` / `CanAdmin()` predicates so no
handler compares role strings inline. It threads `db.UserRecord` →
`db.SessionRecord` → `auth.Session` → `user.Account` → `view.Viewer`, which is
what lets a templ component render the mod bar conditionally.

Role and the `MOD` *title* stay independent — a moderator shouldn't be forced to
wear a badge — but the role control offers "also grant the MOD title" as a
checkbox.

## Data model

```sql
-- 00015_moderation.sql
ALTER TABLE users ADD COLUMN role TEXT NOT NULL DEFAULT 'player'
    CHECK (role IN ('player','mod','admin'));
-- NULL = not banned. 'infinity' = permanent, so one column and one comparison
-- (banned_until > now()) covers both temporary and permanent sanctions.
ALTER TABLE users ADD COLUMN banned_until TIMESTAMPTZ;
ALTER TABLE users ADD COLUMN ban_reason TEXT;

-- Append-only record of every privileged action. The users columns above are
-- the cheap enforcement read; this table is the truth about what happened.
CREATE TABLE mod_actions (
    id             BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    actor_user_id  BIGINT      NOT NULL REFERENCES users (id),
    target_user_id BIGINT      REFERENCES users (id),  -- NULL for site-level actions
    action         TEXT        NOT NULL,  -- ban|unban|title|role|rename|setting|report
    detail         JSONB       NOT NULL DEFAULT '{}',  -- {"from":"player","to":"mod"}
    reason         TEXT        NOT NULL   -- required on every action, no exceptions
);
CREATE INDEX mod_actions_target_idx  ON mod_actions (target_user_id, created_at DESC);
CREATE INDEX mod_actions_created_idx ON mod_actions (created_at DESC);
```

Reports (Phase 4):

```sql
CREATE TABLE reports (
    id               BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    reporter_user_id BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    target_user_id   BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    game_id          UUID        REFERENCES games (game_id),  -- the evidence, when applicable
    category         TEXT        NOT NULL CHECK (category IN
                         ('cheating','sandbagging','stalling','username','other')),
    note             TEXT        NOT NULL DEFAULT '',
    status           TEXT        NOT NULL DEFAULT 'open' CHECK (status IN ('open','closed')),
    resolved_at      TIMESTAMPTZ,
    resolved_by      BIGINT      REFERENCES users (id),
    resolution       TEXT
);
-- One open report per reporter→target pair: a grudge cannot flood the queue.
CREATE UNIQUE INDEX reports_open_unique
    ON reports (reporter_user_id, target_user_id) WHERE status = 'open';
```

Site settings (Phase 3):

```sql
CREATE TABLE settings (
    key        TEXT PRIMARY KEY,
    value      TEXT        NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_by BIGINT      REFERENCES users (id)
);
```

Read through a `src/settings` package holding a whole-table snapshot refreshed
on a short TTL (~5s). That TTL doubles as the multi-instance propagation delay
when there is more than one instance — no pubsub needed, and honest about the
lag. Keys: `notice.text`, `notice.level`, `registration.enabled`,
`rated.enabled`, `maintenance.mode`.

## Ban semantics

*(locked)* A ban is **immediate, and forfeits any game in progress**. A banned
account does not get to finish the game it was cheating in. The ordered
sequence:

1. `UPDATE users SET banned_until, ban_reason`
2. `INSERT INTO mod_actions`
3. `db.DeleteSessionsForUser(target)` — every device, logged out
4. `auth.DropUserSessions(userID)` — new: the `sessionCache` is keyed by token
   hash with no user index, so this walks the (small) map and evicts entries
   whose `sess.UserID` matches. Without it, a cached session survives up to 30s
   past the ban.
5. `room.ForfeitUser(userID)` — new: walk the rooms `sync.Map`, and for each
   room seating that account, send a resign control **through the room's
   existing `controlChannel`**, never touching actor state directly. Reusing the
   ordinary resignation path means the game archives normally, the opponent gets
   a real win, and no new terminal state is invented.
6. The room's existing broadcast + redirect machinery pushes the client out.

Enforcement points beyond the ban action itself: `auth.Login` and the
MFA-completion path refuse with the reason and expiry; the session resolve
checks `banned_until` off the join it already performs (belt-and-braces — step 3
means it should rarely fire); `/new/*` and `room.Join` gate on it, since they
already read the account via `identityOf`.

## Live ops view (`/mod`)

Assembly of existing data, not new plumbing: online count from `presence`, live
rooms from the room map (each linking to the room to spectate), games in flight,
engine/dispatch load. The only new *capability* is force-closing a room, which
should go through the same control-channel discipline as the forfeit path.

## Site controls (`/mod`)

The runtime switches that currently require a deploy: site notice banner (the
`Meta.Notice` slot already renders one), disable registration, disable rated
play, maintenance/read-only mode. All admin-only, all logged to `mod_actions`
with `target_user_id IS NULL`.

## Safety rails

The tools need to be as auditable as the behavior they police.

- **Every action requires a reason.** `mod_actions.reason` is `NOT NULL` —
  including title grants.
- **No silent moderation.** Every mod sees every other mod's actions in the
  global audit feed.
- **Mods cannot act on peers.** Only admins act on `mod`/`admin` accounts.
- **Self-protection**: no self-ban, no self-demotion, and the last remaining
  admin cannot be demoted.
- **Server-side authorization on every route**, never inferred from a hidden UI
  control. The mod bar not rendering is cosmetic; the handler check is the
  security boundary.
- The mod API group gets its own rate limiter, like every other group.

## Phasing

1. **Roles + audit log.** `src/role`, the migration, the threading to `Viewer`,
   `modOnly()`/`adminOnly()` guards, `mod_actions` writes. No UI yet — actions
   still by SQL. Everything else gates on this.
2. **Player pages + player actions.** `/@/<username>` public page (the
   user-facing win), the mod bar, ban/unban/title/role, forfeit-on-ban.
3. **Site controls.** Small, high operational value, independent of the rest.
4. **Reports queue.** The only phase with a new *player-facing* surface (a
   report control on the game-over screen and archive pages) and a triage
   workflow.
5. **Live ops view.** Mostly assembling `presence`/`tv`/`room` into one page.

Phases 1–2 are the coherent first cut.

## Resolved decisions

All *(locked)* as of 2026-07-25.

- **Ban and ratings.** A forfeit rates normally — the opponent keeps a real win.
  The banned account's ratings simply stop being **displayed**, a state derived
  from the ban itself rather than a second column, so there is no flag to drift
  out of sync and an unban restores the display for free. Retroactively voiding
  a cheat's rating history (and reversing the deltas it inflicted) is
  deliberately *not* attempted: it means replaying Glicko-2 across an arbitrary
  game history, and it would be the only retroactive write in the archive.
- **Public visibility.** `/@/<username>` shows a neutral "this account is
  closed" to everyone — no reason, no duration. Moderators additionally see
  reason, expiry and full history. The *account holder* gets reason and expiry
  at the login refusal: they proved the password, so they are owed the detail
  the public state withholds. Archived games keep the name and the link, because
  the opponent's history has to stay coherent.
- **Title grants are a moderator action**, logged like any other. Titles are
  prestige, but they are also reversible and low-blast-radius; requiring an
  admin for every "CM" would make the ladder pointless.
- **Forced rename is a first-class sanction**, proportionate where a ban isn't
  (an offensive username that beat the registration filter). It bypasses the
  `username_changed_at` one-time guard and deliberately does not consume the
  player's own rename allowance — a sanction must not spend the player's
  entitlement.
- **Report categories**: cheating, sandbagging, stalling, username, other.
- **No re-authentication** for high-power actions at this scale. The audit log,
  the ladder rules, and the last-admin guard are the controls; a second password
  prompt would add friction without adding an attacker-relevant barrier (a
  hijacked live session can re-enter a password the attacker already has).

## Phase 1 as built (2026-07-25)

`00015_moderation.sql`, `src/role`, `src/db/moderation.go`,
`src/www/handlers/api/mod`. Notes on what differed from the sketch above:

- **`role.CanActOn(target)`** turned out to be the right home for the ladder
  rule (mods may not act on peers or admins). Keeping it in the role package
  rather than the handler means the rule is unit-testable in isolation and can
  never be half-applied by a new route. Self-action and the last-admin guard
  stay in the handler, which is where the actor's identity lives.
- **The ban check lives inside `auth.Login`**, not in its callers. Password
  login, every second-factor completion, and registration all funnel through it,
  so no path can mint a session for a banned account — including a ban that
  lands *between* the password and the second factor, which a caller-side check
  would have missed until the session cache expired. Cost is one primary-key
  read per login. It returns a typed `auth.BannedError` carrying the `BanState`
  so the handler can phrase reason and expiry.
- **`banned_until` decoding is its own tested unit** (`db.banFrom` /
  `db.banUntil`, `db/moderation_test.go`). Both directions of getting the
  NULL/`infinity`/dated encoding wrong are incidents — a permanent ban reading as
  unbanned lets a sanctioned account back in; an expired one reading as banned
  locks out someone who served their term — and neither is obvious from the call
  site.
- **A non-moderator hitting a `/api/mod` route gets 404, not 403.** A privilege
  boundary should not be an oracle for its own existence.
- `auth.Login` / `auth.NewPending` took an `auth.AccountInfo` struct instead of
  a fifth positional argument; `Pending` embeds it so the existing
  second-factor handlers keep reading `p.UserID` / `p.Username` unchanged.
- The Down migration drops the columns outright, so **role and ban state do not
  survive a rollback**. That is inherent to the columns not existing at v14, and
  is why the first admin is re-bootstrapped by SQL after any rollback.

## Phase 2 as built (2026-07-25)

`/@/:username` (`handle_profile.go`, `view/profile.{go,templ}`, `db/profile.go`,
`db/query/profile.sql`), the mod bar + `lio-mod.js`, the `/api/mod/*` actions,
and `room.ForfeitUser`.

**The socket hole, found by driving it.** The design above said a ban revokes
sessions and forfeits the game. Both were implemented — and a live browser test
showed the banned player *still connected and able to act*. Revoking session
rows stops new HTTP requests, but an already-open WebSocket authenticated once
at upgrade time and is keyed by session uid forever after; nothing re-checks it.
A ban that leaves the socket up is not a ban. Fixed with `channel.CloseForUID`
(close code **4002**), called for every state before anything else. The
follow-on behaviour is now verified end to end: the seat's socket drops in the
same millisecond as the action, and the browser's automatic reconnect comes back
as a *different, anonymous, seat-less* identity (`spectator=true` in the ws log)
because its session rows are gone.

**Ending the room is per-state, and it is not "forfeit" everywhere.** The first
cut resigned in `game_ongoing` and did nothing otherwise, which left a
`game_ready` room untouched. The rule now follows what the room already does
when a player simply walks away at that point:

| state | action | why |
|---|---|---|
| `game_ongoing` | resign their seat | a real game; the opponent gets a real win rather than waiting out a clock that will never move |
| `waiting_for_players` | cancel | an open challenge with nobody to wrong |
| `deploy` | cancel control | the deploy loop already treats Cancel as teardown; no move exists to award |
| `game_ready` | socket close only | this state has **no control handler** (it selects on moves, presence and its own timer). A buffered control would sit there and be consumed by a *later* game. The close is enough: a timed game expires on the existing one-minute first-move box, a casual game re-arms its presence-driven timer the instant the seat drops — the same abandon path a player who left before moving already takes |

A resignation archives as an ordinary resignation (`0-1`, `reason=resignation`),
so nothing about moderation reaches the archive, the PGN or the rating math.

**Other notes.**

- Actions post JSON and reload rather than updating optimistically: a moderation
  action must be shown as the server recorded it, not as the page hoped.
- Every mutating action calls `auth.DropUserSessions` on the *target*, not just
  bans — a demotion, retitle or rename is cached on their live sessions and
  would otherwise lag by a cache TTL. For a demotion that lag is a privilege.
- `parseDuration` refuses anything outside the offered set instead of
  defaulting; a mistyped duration silently becoming permanent is the worst
  available failure mode.
- The audit log's FK pins user rows: an account that has been moderated cannot
  be hard-deleted without first addressing `mod_actions`. Correct for
  production (accounts should be closed, not erased), but it makes dev cleanup a
  three-statement affair.
- `ListPlayerGames` was keyed by session **uid** and could not answer "this
  account's history"; `db/query/profile.sql` adds the `user_id` reads, riding
  the partial indexes 00006 already created.

## Phase 3 as built (2026-07-25)

`00016_settings.sql`, `src/settings`, `/api/mod/settings`, the `/mod` console
(`handle_mod.go`, `view/mod.{go,templ}`), and the site notice banner.

**Defaults live in Go, not in rows.** The table starts empty and only records
what an admin actually changed; an absent key *is* the default, and clearing a
switch deletes the override rather than writing the current default back. That
keeps "unset" and "explicitly set to today's default" from silently diverging
if a default ever changes.

**The snapshot fails open.** `settings.Current()` caches the whole table on a
5s TTL, and on a read error it keeps serving the last good snapshot (defaults
at boot) and retries after the TTL. A database blip must not close registration
or halt play across the site. Individual *values* fail the other way — only
`"1"` is true, so a malformed flag reads as off — because a garbage value could
only have arrived by hand.

**The 5s TTL is also the multi-instance propagation delay**, which is the whole
reason there is no pubsub here: a change is live everywhere within 5s. A write
invalidates the local snapshot immediately, so the admin who flipped a switch
sees it on their very next request instead of wondering whether it took.

**What each switch does and does not touch:**

| switch | effect | deliberately unaffected |
|---|---|---|
| `notice.text`/`.level` | banner above the header on **every** page | — |
| `registration.enabled` | new signups refused (403) | existing accounts keep signing in — closing signups is never a lockout |
| `rated.enabled` | new games created casual | games in flight keep the flag they were stamped with; a match's terms cannot change under the players |
| `maintenance.mode` | room creation and joining refused, redirected to `/?notice=maintenance` | every game in progress plays out normally |

**The banner reads settings directly in `siteNotice`**, rather than being
threaded through each page's `Meta`. A banner that has to be remembered on every
new page is a banner that will be missing from one. It is deliberately separate
from `Meta.Notice`, which stays a per-request one-shot on the home page ("that
room is gone", and now the maintenance refusal).

**Toggle buttons are labelled with the action, not the state** (`Turn off`
beside an `on` chip). A control labelled with its own state is how an operator
turns the wrong thing off during an incident; there is a smoke test pinning it.

Site controls are **admin-only** — they affect every visitor at once, a
different order of blast radius from a per-account sanction — and are logged to
`mod_actions` with a NULL target, so the audit log stays the record of
everything privileged, not only what was done to people.

### Phase 3 follow-up (2026-07-25): the switches became visible

A switch the player cannot see is a switch that reads as a broken site. Each
control now has a matching surface:

- **Registration closed** → the signup form stays rendered but goes inert (a
  wrapping `fieldset[disabled]` plus a notice saying why). Not removed: the
  modal must not change shape and the Sign up tab must not lead somewhere
  empty. Logging in is untouched.
- **Ratings paused** → the create-game modal forces Casual on and locks the
  toggle, with a hidden companion field because *a disabled checkbox submits
  nothing*. The existing `:has(.cg-casual-box:checked)` rules then resolve the
  rated badge to "Just for fun — unrated" on their own, so the state needed no
  new CSS. (Note this couples "unrated" to "untimed", which is what the Casual
  toggle means in this UI — see the caveat below.)
- **Maintenance** → its own standing bar above the admin notice, on every page.
  Deliberately not a variant of the admin banner: that banner is arbitrary copy
  that may be saying something else entirely, and "no new games can start" must
  not depend on someone having remembered to write it down. It states the
  consequence, not the mode name.

`/mod` became **`/system`**, with `/moderation` split off as the (Phase 4)
queue — site state on one page, people on the other — and both reachable from a
staff row in the profile popover.

Putting real navigation *inside* the profile popover exposed a latent bug: a
back/forward restore serves the page from the browser's cache with the DOM as it
was left and without re-running the inline scripts, so the popover (and its
scrim) were still open on return. `navScript` now closes the menus and sweeps any
open `.modal-shade` on `pageshow`, guarded on `event.persisted` — on a restore an
open overlay is stale by definition, while an ordinary load starts closed
anyway.

**Active notices** on `/system` list everything currently overriding a default,
each with a one-click stand-down. The controls answer "what can I change?"; the
only question that matters during an incident is "what is still switched on?".
Each X posts the same audited change its toggle would, and the notice's X sends
an *explicit empty* value — without that distinction it would helpfully re-post
the notice it was asked to take down.

The reason field is cleared before the post-change reload, because browsers
restore form values across a reload and a justification left in the box gets
attached to whatever someone does next.

**Known caveat:** pausing ratings forces *untimed* play, since the Casual toggle
in this modal means "unrated **and** unlimited time". If timed-but-unrated play
should stay available during a rating pause, the modal needs a separate unrated
indicator rather than reusing the casual switch.

### The audit log is permanent, and now navigable (2026-07-25)

`mod_actions` has been append-only and durable since it landed — nothing in the
codebase deletes or truncates it, and no boot path touches it. The only
destructive statement anywhere is the Down migration's `DROP TABLE`.

What it lacked was a way to *read* the history: the console showed the newest
100 entries and nothing else, which is fine on day one and useless the first
time someone needs an entry from three months ago. `/system` now has:

- **Search** — one box matching the reason *or either party's username*, rather
  than separate actor/target fields. "Everything involving this account" is the
  question a moderator actually asks; splitting it in two makes the common case
  take two tries.
- **An action filter** whose options are a fixed list, not derived from the
  data — a dropdown that only offers verbs something has already been logged
  under is a filter nobody discovers. Unknown verbs in a hand-typed query
  string normalize away rather than silently producing an empty feed.
- **Pagination** at 50/page, as real URLs (`/system?q=…&action=…&page=2`) so a
  filtered view can be bookmarked or pasted into a ticket, with htmx swapping
  the results in place via `/system/actions` and the plain form GET as the
  fallback. An out-of-range page clamps rather than showing an empty list under
  a pager insisting there is more.

The `ILIKE` has no index behind it. At this table's size a sequential scan beats
the `pg_trgm` extension it would take to index one, and `mod_actions_created_idx`
still serves the ordering — worth revisiting only if the log reaches a scale
where that stops being true.

A player page keeps showing the latest 20 entries *against* the account, now
with a count and a link into the filtered `/system` view for the rest, rather
than growing a second paginator that would drift from the real one. That link
deliberately widens to everything involving the name, actions taken *by* them
included.

### Admins, themselves, and each other (2026-07-25)

| actor → | player | mod | other admin | self |
|---|---|---|---|---|
| **mod** | yes | no | no | no |
| **admin** | yes | yes | only if they granted that admin | yes, minus ban + role |

**Admins may administer their own account** — title and rename are ordinary
edits and there is no reason to make an admin ask someone else. Ban and role
are refused: both would let one admin quietly reduce the site's operator
coverage, and neither has a legitimate self-service use.

**An admin may act on a peer admin only if they granted that admin role.** The
grantor comes from `db.AdminGrantor`, which reads the audit log itself — the
log is already the authority on who did what, so a second copy of that fact
could only disagree with it.

Two consequences worth stating:

- The gate covers **every action, not just demotion**. An admin who could ban a
  peer could remove them anyway; a rule with a route around it is not a rule.
- An admin promoted **outside the app** (the SQL bootstrap) has no grantor on
  record and is untouchable through the UI. That is deliberate: that account is
  the recovery path for when the UI is what has gone wrong, and it stays
  demotable the same way it was created.

A lookup failure denies. An authorization question that cannot be answered is
not an approval.

### One confirmation, and rows built to be scanned (2026-07-25)

**The reason moved into a confirmation modal**, shared by *both* privileged
surfaces — the site controls on `/system` and the moderation bar on a player
page. The old flow asked for a justification in a field at the top of each form
— before the operator had chosen what to justify — and then confirmed it with a
`window.confirm()` naming neither the action nor its effect. Now every
privileged change opens one modal stating the specific change, what it lands on,
and its consequence in the operator's terms, and asks for the reason in the same
breath. That is the order the decision actually happens in, and the reason is
typed against a change still visible on screen.

The player-page confirmations always **name the account** ("Ban account —
drewtest") and quote the chosen value ("7 days", "CM — Candidate Master"):
acting on the wrong person is the classic moderation mistake, and a moderator
may have several tabs open. The ban's standing warning moved out of the form and
into its confirmation, where it is read at the moment it matters rather than
sitting above a control nobody is about to press.

Each control carries its own `data-confirm` / `data-effect` because the *server*
knows the current state and therefore which direction a switch is moving. Only
the notice composes client-side, since its summary depends on what was just
typed. An action whose input is empty (a rename to nothing) does not open the
modal at all rather than confirming a change the server would reject.

**Four edge cases in that submit flow**, found by sweeping it once the modal
landed:

- **Browser form restoration outranks the server.** Both surfaces apply a change
  and reload, and browsers restore form values across a reload — so clearing the
  site notice with its X left the input still showing the text just deleted, and
  a title change left the picker on the previous title. `form.reset()` at script
  init puts every control back to its markup-declared default, which *is* the
  server-rendered truth. (Same root cause as the reason field clearing, and as
  the bfcache note above: JS-toggled and user-typed state both outlive
  navigation in ways the server cannot see.)
- **Clearing the banner now clears its level.** A `notice.level` with no text is
  not a state the site has — nothing renders it — so the orphaned row only meant
  the next notice quietly inheriting a styling choice made for an unrelated one.
- **`reasonOf` trims.** A reason of three spaces satisfied "not empty" at the
  API while telling a reviewer nothing; the browser trimmed, but the API is the
  boundary.
- **Double submit.** Disabling the confirm button is not enough:
  `form.requestSubmit()` — and Enter in the reason field — fires the submit
  event regardless, so a jammed key would have written two audit entries for one
  decision. An in-flight flag guards it, released on every failure path and
  deliberately *not* released on success, where the page is navigating away.

**Audit rows are scanned, not read**, so each field is its own tinted element
rather than a sentence: relative time (exact UTC on hover — "2 days ago" is
useless for reconstructing a sequence), a verb chip tinted by what it does
(sanctions read as losses, reversals as wins, edits as accent — the same
semantics a clock uses), actor and target visually distinguished and both
linked, payload chips in mono, reason in italic. Everything carries a `title`,
because the vocabulary is internal: "forfeited=1" is obvious to whoever wrote
the handler and opaque to the moderator reading it six weeks later.

**The payloads were thin, and one was wrong.** Fixed in the same pass:

| action | was | now |
|---|---|---|
| `title` | `to` was the **row id** (`to=3`) | the code, re-read from the row after the write so it records what was stored, not what was asked for |
| `unban` | no payload at all | what was lifted (`permanent` / `until …`) and the sanction's own reason |
| `ban` | `permanent`, `until` | plus a human `duration` and `forfeited` — how many live games it ended, which is the first thing asked about a disputed sanction, and is only knowable after the sweep runs (so the entry is written *after* enforcement) |
| `setting` | new value only | new **and** previous value per switch: "maintenance=yes" says what the site became, only "off → on" says whether this entry started an incident |

Chips sort with `from`/`to` first and the rest alphabetically — stable ordering,
because a feed whose rows reshuffle their own fields is one nobody scans
reliably.

**One row component serves both views of the log.** `auditRow(entry,
withTarget)` renders the `/system` feed and the player page's history from the
same `ModFeedEntry`; the player page passes `withTarget=false`, since on that
page the target *is* the page and repeating its name on every row is noise. Two
renderings of one dataset would have drifted apart the first time either
changed.

### CSS: three tokens that never existed

`var(--line)`, `var(--line-strong)` and `var(--panel)` were used across the
Phase 2 and Phase 3 stylesheets. **None of them are defined.** They are the
*Tailwind alias* names (`--color-line`, `--color-panel`) — the raw tokens are
`--border`, `--border-strong`, `--surface-2`.

The failure is silent and non-obvious: `border: 2px solid var(--line)` is
invalid at computed-value time, so the whole shorthand resets — including
`border-style`, which makes the computed width **0px**. The border simply is not
there, and no build step complains. It was caught by reading a computed style in
the browser rather than by looking at a screenshot, where a missing 2px border
reads as a design choice.

All uses are now the real tokens. When adding a rule to `app.css`, check the
name against the `@theme` block: `--color-x` is what markup uses as
`class="border-x"`, and `var(--x)` in hand-written CSS is a different name.

## Phase 4 as built (2026-07-26) — the report queue

`00017_reports.sql`, `db/reports.go`, `www/handlers/api/report` (player-facing),
`www/handlers/api/mod/reports.go` (resolve), `/moderation`, and `lio-report.js`.

**Reporting sits outside the `mod` package on purpose.** Everything there
requires a role and acts on someone; this requires only an account and merely
asks a moderator to look. Keeping them apart means the privileged group's gate,
limiter and audit conventions never grow an exception for the one endpoint that
is not privileged.

**Reports name accounts, not sessions.** An anonymous opponent has nothing to
sanction and a bot has no account, so the control renders only when the viewer
is logged in and the opponent is a real account — and the API re-checks every
one of those conditions. The target is named by *username* rather than id: it is
what the reporting player can see, it is identical on the live page and the
archive, and it saves threading account ids into the room payload purely so the
client can hand one back.

**Three origination surfaces, one dialog** (the archive and profile controls
landed 2026-07-26, after the game-over one). The live game-over card is where a
report is most informed, but it is also the easiest place in the site to miss:
it closes on a rematch, on a navigation, or on the tab being shut. So the same
control also sits in the archive page's info bar (`ArchiveModel.ReportTarget`,
resolved by `archiveReportTarget`/`reportTargetForSeats` in `handle_archive.go`
— the seat the viewer did *not* sit in, matched by account id first and session
uid second) and at the foot of a player page's hero (`ProfileModel.ShowReport`,
`fillReportControl` in `handle_profile.go`). The profile control is the one that
works with no game at all, which is what a player wants days later; its report
simply carries no evidence link.

`lio-report.js` finds the control by `data-report-target` rather than by id, and
reads the target per click, so it serves all three and a fourth would need no
change. Each page mounts the dialog and the script under the *same* condition as
the control — a control with no dialog is a dead button, and a dialog with no
control is dead weight on every page. Smoke tests assert both halves appear
together (`TestArchiveReportControl`, `TestProfileReportControl`).

**The profile control stands down for a moderator** who can act on that account
(`ShowReport` is mutually exclusive with `ShowMod`), and for a closed account,
which is already sanctioned. Reporting yourself is refused at the API too.

**A duplicate report answers 200, not an error.** `reports_open_unique` stops
one aggrieved player burying the queue in reports about one opponent, but from
the reporter's side "you have already told us" is complete and true — returning
a failure would only invite them to try again. Once the first report is
resolved, the same pair can legitimately recur; the index is partial for exactly
that reason.

**The queue carries no sanction controls.** Every row links to the reported
account's page, where the record is visible before anyone acts. Acting straight
from a queue row would mean acting on a one-line accusation with no context,
which is how a queue becomes a rubber stamp. Resolving is scoped to
`status = 'open'` in SQL, so two moderators working the queue at once cannot
both claim a row — the second gets a 409 rather than silently overwriting the
first's decision.

Resolutions log against the *reported account*, so a moderator reading a player
page sees both that a report was made and what was concluded, without going to
the queue. The player page also shows an open-report count linking back.

## Phase 5 as built (2026-07-26) — live ops

`/system` gained a "Right now" section: online count, games, challenges, and the
live rooms, each linking through to itself. A moderator watching a suspected
cheat spectates the game like anyone else rather than through a special viewer.
It is an assembly of counters the site already keeps for the home page —
`room.HomeListing` + `presence.Online` — placed where an operator looks when
something seems wrong, next to the switches that can act on it. The list is
capped, with the remainder counted rather than dropped silently, and the page
says "this instance" because everything it reports is process-local.

**Force-close is admin-only.** It is the bluntest tool in the console and,
unlike a ban, is aimed at a room rather than an account — so the ladder rules
that protect moderators from each other do not apply, and the admin gate is the
substitute. A game in progress is **abandoned, not decided**: there is no honest
result to award when an operator ends a game for operational reasons, and
inventing one would put a fabricated outcome in two players' archives. The audit
entry has no target account for the same reason — a room is not a person.

### The close that did nothing

First cut sent a Cancel control and dropped the sockets. The log said
`room closed by moderator`, the audit entry was written, the socket dropped —
and the room stayed in the list, because **`game_ready` had no control handler**
(the gap this doc already recorded for `ForfeitUser`). The Cancel sat buffered,
the player's client reconnected 240ms later, and the room carried on.

Tolerable for a ban, where the sanctioned account's session is already gone and
the room reaps on its own timer. Not tolerable for a button labelled Close: the
operator sees nothing happen and presses it again. `handleGameReady` now
consumes a Cancel and exits, the same shape the waiting and deploy states use.
Verified after the fix: room gone from the list, the player's socket stays
closed rather than reconnecting into a dead room, and a repeat close returns
409.

## The console is three pages (2026-08-01)

`/system` grew to ten cards in one 44rem column — a long scroll on a desktop and
an eternity on a telephone. It is now three routes, grouped by what an operator
is *doing* rather than by what the data is:

| Page | Cards |
|---|---|
| `/system` — Overview | Right now, Active notices, Site controls, Broadcast, Sent broadcasts, Instance |
| `/system/people` — People | Feedback inbox, Message a player, Staff |
| `/system/log` — Log | Audit log |

**The live picture and the controls are one page.** They were briefly two — an
Overview and an admin-only Site — and that was wrong for the case the console
exists to serve: "what is happening" and "what do I turn" are the same question
during an incident, and splitting them put a navigation between reading the
answer and acting on it. Folding them back also removed a tab a moderator could
never open.

**Real routes, not a client-side toggle.** Two things follow, and each is a
reason rather than a consequence:

- A tab is a URL. The audit feed already depended on that — a filtered view is
  something somebody pastes into a ticket — so `AuditURL` now builds
  `/system/log?…` and `fragmentURL` maps that to the htmx fragment.
- **Each page runs only its own reads.** The console's loads are not cheap: the
  overview probes three backends, and the old single page also ran the staff,
  feedback and audit queries on every visit. A moderator reading the log now
  pays for the log, and a moderator on the overview pays for none of the admin
  cards they cannot see.

**The tab was never the privilege boundary.** Admin-only cards are unrendered
within a page rather than given a page of their own; every `/api/mod` route
re-checks the caller's role independently, which is where the boundary has
always been.

**Plain links, where `/about`'s tabs are htmx swaps.** The decisive reason is
`lio-mod.js`: it resolves its forms once, at load, so a swapped-in Site tab
would leave the broadcast composer holding a null form — a controller that looks
present and does nothing, on the surface that writes to every account. The
console also already navigates this way; every action posts and then reloads,
so a tab change costs less than a button does. About swaps because its content
is static prose with no controller behind it.

**Two columns above `md`, one below.** The page widens 44rem → 3xl → 5xl, the
home page's ladder one step wider at the base. Columns are explicit stacks
(`.sys-col`) assigned in the template rather than a flow, so the single-column
order on a telephone is a decision somebody made rather than whatever the wrap
produced.

That matters most on the overview, where the two columns are **one reading order
folded in half** — below `md` the left is read out in full before the right, so
the split is chosen to make that single column come out right:

```
what is overridden                                    (full width)
what is happening  →  the process  →  the switches    (left)
tell everybody     →  what was told                   (right)
```

**Active notices runs full width above the columns, at every size.** It is the
page's alert line, and "what is still switched on?" is the one question here
whose answer must not depend on which column somebody read first — nobody should
have to hunt for the fact that maintenance mode was left on last week. Above the
grid rather than atop a column also keeps it first on a telephone, where a
column is merely the thing that comes before the other one. Its usual state,
"nothing is overridden", earns its two lines: during an incident that is a
positive answer, not an empty card.

The left column is then this instance and the switches that govern it, and the
right is everything outbound. The **instance panel sits directly under the live
picture** because the two are the same kind of reading — what the site and the
process are doing right now — one a level below the other. The same
adjacency rule keeps the feedback inbox and the composer that answers it
together on People, in that order. `TestSystemTwoColumns` pins the whole
sequence, including that Active notices renders outside the grid.

Two cards opt out of the columns entirely. The **audit log** takes the full
width alone: its rows are scanned across, not read down, and at 44rem they
wrapped. A **moderator's overview** renders as one card with no grid at all,
because a lone card at half width reads as a layout that failed rather than one
with nothing to put beside it.

**The tab strip scrolls rather than wraps.** Four short labels fit a 390px
screen with room to spare; the horizontal scroll is the guarantee for narrower
ones, because a strip that wrapped to two rows would move the whole page down.

One link moved with the inbox: the profile popover's **System** link carries the
unread-feedback dot, so it points at `/system/people` where the inbox actually
is. A dot that lands somewhere not showing the thing is a wasted dot. The
notification panel's derived staff row points there for the same reason.

## Who holds power is not a secret (2026-07-31)

The staff overview: every account holding a role above player, grouped by what
that role may do. Two surfaces, one query (`ListStaff`), one model
(`view.StaffList`).

- **`/system`** — a panel above everything that acts on anybody, visible to
  every moderator. Same audience as the audit feed, for the same reason: the
  tools are accountable to the people who hold them first, and nobody should
  have to ask who else can act.
- **`/staff`** — a public page, linked from the footer. Moderation here is not
  anonymous. The audit log already says there is no silent moderation *among*
  staff; this says the same thing outward, so a player who has been sanctioned,
  or who is deciding whether to report something, knows whose tools they are.

**Two groups, not one list with a role column.** What separates a moderator from
an admin is what they may do, and that is the question a reader arrives with; a
column makes it a detail they have to scan each row for. Each group's heading
carries the capability rather than the count — "Admins" alone tells a player
nothing, and the whole point of the page is that it should.

**The appointment trail is staff-only, and the gating is in the model.**
`StaffListOf(members, detailed)` does not populate `GrantedBy`, `GrantedAt` or
`Sanctioned` at all on the public render, rather than carrying them and hiding
them in the template. A field present in the model of a public page is one
render mistake away from being on the page. It comes out of `mod_actions`, which
is not public either.

**The appointment is read from the audit log, not stored twice.** A LATERAL
picks the most recent `role` action whose `detail->>'to'` is the role the
account holds *now*, so an admin who was a moderator first shows the promotion
that put them where they are. This is the same source `AdminGrantor` uses for
the "only the admin who promoted this account may act on it" rule, which is why
the two cannot disagree.

**No grantor is a fact, not a gap.** The bootstrapped first admin was promoted
by hand in SQL and has no row in the log. The panel marks it `bootstrapped`
rather than leaving the field blank, because a blank reads as missing data — and
this is precisely the account that cannot be demoted through the UI, which is
worth stating where somebody is looking at the roster.

**A sanctioned staff account renders loudly.** It should never exist. It is
surfaced because the only thing worse than it happening is it happening
unnoticed.

**No cache.** The staff is a handful of rows read on two page renders. A cache
here would be a second copy of who holds power, and it could be stale at the
moment somebody checks.

### Broadcasts are an admin control

The broadcast composer lives on `/system` and is admin-only, on the same
reasoning as the site controls: writing to one account is moderator work,
anything every visitor sees is an admin's, and a broadcast reaches every account
at once. The design is in `arch/NOTIFICATIONS.md` (*A broadcast is one row*);
what belongs here is the gate and the `broadcast` audit verb, which is logged
with a NULL target like a settings change and carries the message itself as its
payload — what was said is exactly what needs to be reviewable.

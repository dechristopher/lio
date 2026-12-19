# Notifications — Architecture Design

Status: **complete** (2026-07-29) — all three phases built: the bell, the panel,
the `notifications` table, the socket delivery, the feedback badge folded into
the bell, direct challenges end to end, and the operator message composer. Scope
agreed the same day; decisions marked *(locked)* come from that scoping pass.

Two things were added on 2026-07-31, and each closes an entry that was deferred
above: **broadcasts** (*A broadcast is one row*) and the **acknowledgement
flag** (*A message can ask a question*).

One deferred item was built after that: site-wide presence now reads the socket
directory instead of the home page's HTTP poll. See *Presence is read from the
sockets*.

Three things came out different from the design below, and each one is recorded
where it belongs: delivery keys on the **account**, not the session uid (see
*Delivery walks the channel directory*); the panel renders its rows in the
**client**, not in templ (see *The panel*); and Phase 1 has one `read_at`
column, so "seen" and "read" are the same event (see *Read state*).

Rating milestones are named as a Phase 1 producer below and are **not built**.
`ratings` records only a current rating, so a "new peak" needs either a
`peak`/`peak_at` column or a derivation from the per-game rating snapshots, and
the games-played counter that would feed a simpler milestone is written inside
the rating transaction (`db/ratings.go`). Neither is a producer wiring job; both
want their own decision.

## The shape of the problem

The site has three surfaces that look like notifications. They share no code.

1. The site notice and the maintenance notice (`view/components.templ`). An
   operator sets the text in `/system`. The server renders the text on every
   page. There is no per-account state.
2. The unread feedback dot (`unreadDot` in `view/feedback.templ`). Only a
   moderator sees it. `lio-notify.js` polls `/api/mod/feedback/unread` one time
   each minute to keep the dot correct.
3. The open challenges panel on the home page. The panel shows rooms that wait
   for an opponent. htmx polls `/home/activity` one time each 5 seconds.

Each surface has its own storage, its own transport and its own markup. None of
them can tell one account that something happened to that account. A direct
challenge needs exactly that. A moderator action, a rating record and an
operator message need it too.

The gap is not the dot. The gap is that the site has no way to deliver a message
to one person.

### Three different lifetimes

The word "notification" includes three different types of message. They have
different lifetimes. They need different displays.

| Type | Example | Lifetime | Per-account state |
|---|---|---|---|
| Broadcast | Maintenance, a new release | Until an operator clears it | None |
| Durable and personal | A moderator action, a rating record | Until the person reads it | Read state |
| Short and actionable | A direct challenge | 30 seconds to 2 minutes | Expiry, not read state |

The banner is sufficient for the broadcast type. This design covers the other
two types. The two types share one display. They do not share one store: a
challenge expires, and an expiry is not a read state.

## Decisions

### One bell, one panel *(locked)*

The header gets one bell icon. The bell opens one panel. The panel shows the
items that need an action at the top, because those items expire. The panel
shows the other items below, and the newest item is first.

The rejected alternative is two header widgets, one for notifications and one
for challenges. Two widgets show the difference in lifetime more clearly. But
the header is already narrow. The wordmark, the account name, the preferences
button and the theme button are there now. A fourth icon makes the account name
shorter on a telephone. One bell also gives a person one place to look.

### The socket carries notifications. There is no poll *(locked)*

Each notification goes to the browser on a WebSocket. No page polls for
notifications.

The socket layer has all of the necessary parts:

- `SockMap` keys its sockets by uid and then by connection id
  (`channel/types.go`). `SocketsFor(uid)` gives all of the connections that one
  account holds on a channel. Delivery to one account is possible now.
- `connHandler` (`www/ws/ws.go`) already sends one-shot frames to a new socket.
  It sends `IdentityMessage`, `ServerInfoMessage` and, on the TV channel, the
  TV grid snapshot. The notification snapshot is a fourth one-shot frame.
- `Socket.Enqueue` is safe from any goroutine. The write pump owns all writes.

A poll cannot show a challenge quickly enough. A 30-second poll makes the person
who sends the challenge wait. A 5-second poll on every page costs more than the
socket, and the socket is already open on the two pages that matter most.

### One socket for each page. The socket always carries notifications *(locked)*

A page holds one socket at a time. The socket that a page holds always carries
the notification frames. When a page has no other reason to hold a socket, the
notification client opens one.

| Page | Socket | Owner |
|---|---|---|
| Room, in play | `/socket/<room id>` | `lio.js`, called from `lio-game.js` |
| Room, create and wait | `/socket/wait/<room id>` | `lio.js`, called from `lio-room-create.js` |
| Home | `/socket/tv` | `lio-tv.js` |
| All other pages | `/socket/me` | `lio-notify.js` |

The server does not know which socket it uses. `notify.Send` asks for the
sockets of one uid and writes to all of them. A person with three tabs open gets
the frame on all three tabs. Each tab corrects its own badge.

**Ownership.** `lio.js` and `lio-tv.js` set `window.lioSocketOwner` when they
load. The header loads `lio-notify.js` with the `defer` attribute, so
`lio-notify.js` runs after them. `lio-notify.js` opens `/socket/me` only when
`window.lioSocketOwner` is not set.

**Handoff.** `window.lioStopReconnect()` in `lio.js` is the hook. `lio-game.js`
calls it in three places when the room is intentionally gone. The function must
also clear `window.lioSocketOwner` and call `window.lioNotify.takeover()`. The
takeover function opens `/socket/me`. The close with code 4001 (no identity)
uses the same path.

`lio-notify.js` must not use `connect()` from `lio.js`. That function builds the
socket URL from `location.pathname`, and the notification socket has a constant
URL. `lio-notify.js` uses the shape of `lio-tv.js`: a small, independent client
with its own backoff, and a call to `window.lioConn` for the header indicator.

### Presence is read from the sockets *(built 2026-07-30)*

The table above says something the site did not use at first: after Phase 1
every page holds exactly one socket, so the channel directory *is* the list of
people who are here. Presence no longer infers it from anything else.

`channel.Connected` walks the directory and returns one entry for each session
uid, with the account that session authenticated as. `presence.Online` folds
that walk into the headcount and the named roster. No page reports its presence
over HTTP.

What this replaced was narrow, late, and a guess. The home page polled
`/home/activity` every 5 seconds, `presence.Touch` recorded the timestamp, and a
viewer counted as present for 12 seconds after their last poll. Three things
were wrong with it:

- It could only ever see the home page. A signed-in reader on a profile, on the
  archive or on the about page was invisible, and so was the creator of a
  challenge sitting on their own waiting page — that page holds a
  `wait/<room id>` socket, which the old walk did not look at either.
- It disagreed with itself on a backgrounded tab. `PERF_SECURITY_AUDIT.md` P6
  stops the poll while `document.hidden`, which is right for the fragment and
  wrong for presence: the reader's socket stays open, and the site said they had
  left.
- A departed viewer stayed for up to the TTL after the tab closed. A socket
  answers the same question the instant the connection drops.

**Seats stay the room's answer.** A socket knows who is connected. It cannot
know whether that person is at a board, so `room.HomeListing` returns the seats
and `presence.Online` overlays them. The intersection is the point: a seated
player who has dropped their connection is not online, and a connected person
with no seat is online but not playing. `HomeListing` no longer walks the socket
maps at all, and no longer seeds `stats.Playing` — one answer, in one place.

**The socket carries the name.** `channel.Account` grew `Name` and `Title`
beside the id that delivery already needed, resolved at the same upgrade. The
roster is rebuilt on every home-page poll, so a query for each row was not an
option, and an index from account to socket is the second copy of the truth this
document rejected once already.

One thing improved along the way: a signed-in spectator used to be counted as
anonymous, because the old room walk knew a socket's uid and only the *seats*
carried names. The socket now carries its own.

**An anonymous visitor is counted where a socket exists, and nowhere else** —
the home page and any room. `lio-notify.js` opens `/socket/me` only when the
header renders a bell, so a signed-out reader on the about page counts for
nothing. The HTTP inference did no better, and opening a socket for every
anonymous page view is a real cost for a headcount that is already close.

### `/socket/me` is a reserved channel *(locked)*

`/socket/me` follows the precedent of `/socket/tv`. `connHandler` calls
`room.Get` for each channel that is not the TV channel. The notification channel
needs the same bypass: a `notify.IsNotify(id)` test beside the `tv.IsTV(id)`
test.

The reserved name must not collide with a generated room id. This is the same
constraint that the TV channel has.

One `SockMap` holds all of the notification sockets. The map keys them by uid,
so `SocketsFor(uid)` works there without a change.

### Delivery walks the channel directory *(locked)*

`channel.SendToAccount(acctID, frame)` ranges over `channel.Map`. For each
`SockMap` it takes a snapshot of the sockets and enqueues the frame on every one
whose `AcctID` matches.

**It keys on the account, not on the session uid.** This is the one correction
the build made to the design. The socket maps key by uid, and a uid is a
*session*: one person signed in on a laptop and a phone holds two of them. A
notification is addressed to the person, so a uid-keyed send reaches one device
and silently misses the other. `channel.Socket` therefore carries an `AcctID`,
resolved once at upgrade time beside the uid, and 0 for an anonymous session.
`SendToAccount` refuses an account id of 0, because every anonymous socket
carries 0 and matching on it would send one person's message to every anonymous
visitor on the site.

The rejected alternative is an index from account to socket, which `Track` and
`UnTrack` maintain. An index is faster. But an index is a second copy of the
truth, and a second copy can become wrong. The comments in `channel/types.go`
record an earlier bug of that type: a stale connection removed a live
connection of the same account. Notifications are rare, and the walk costs one
snapshot for each active channel. Correctness is more important than speed here.

If the walk becomes expensive, add the index then. Do not add it first.

`CloseForUID` in the same file is the shape this follows. It is moderation's
socket reach and it walks the directory for the same reason.

### The connect frame carries a count. The panel loads the list *(locked)*

There is one new payload tag, `nt`.

- On connect, the frame carries the unread count only. The server runs one
  indexed `COUNT` for an account that is signed in.
- On arrival, the frame carries the new count and the new item. The client shows
  the item without an HTTP request.

The connect frame carries a second count, `s`, for a moderator: the site-wide
unread feedback the panel shows as a derived item. The client adds the two into
one badge, because a moderator has one bell and does not care which of the two a
mark is for. `notify.Connect` takes that role as an argument rather than looking
it up: the WS handler already resolved the account's role from the session it
authenticated, and this package would need a query for it.

The arrival frame carries no `s`. It goes to the recipient of one message, and
whoever sent that message knows nothing about whether the recipient moderates.
The client only replaces a count it is actually sent, so an absent `s` leaves the
last one the connect frame gave it.

**Both counts are pointers**, and the difference between absent and zero is
load-bearing in both directions:

- A staff frame goes to every moderator at once and cannot know any one of their
  personal counts, so it must omit `n`. A zero there would blank each
  moderator's own badge.
- A known count of zero must still be sent. Zero is the value that clears a
  badge after the last message is read, and an `omitempty` int64 would drop it
  and leave the badge lit until the next navigation.

A plain int64 cannot express both. `proto_notify_test.go` pins the three frame
shapes so the pointers are not simplified back into values.

### The shared feedback count needs its own push *(locked)*

The staff half of the badge is not one account's state — every moderator shares
it, because feedback read state is site-wide. So it has no recipient to address
and it cannot ride the personal frames.

`notify.SendStaffCount` reads the moderator ids (`db.ModeratorIDs`) and fans the
count out through `channel.SendToAccounts`, which matches a set of accounts in a
single walk of the directory. Call it wherever the number changes:

- a player submits feedback (`api/feedback`),
- a moderator marks one read, or clears the backlog (`api/mod`).

Without these three calls the staff count is only correct at the moment a socket
connects — which is to say, only after a navigation. The old badge poller hid
that by asking once a minute; removing the poll is exactly what made an explicit
push necessary. This was a real regression, found in use before Phase 1 shipped.

The panel loads the full list over HTTP when a person opens it the first time.
This is the pattern that `#ratingsSummary` uses in the profile popover: the
markup carries `data-loaded="false"`, and the client fetches the content on the
first open.

This keeps the connect path small. A list query for each socket connect is not
necessary, because most people never open the panel.

### The connect frame makes the badge correct again *(locked)*

Each socket connect sends the count. This one rule repairs the badge after each
of these events:

- A deploy drain. The server closes each socket with code 1012. The client
  reconnects and receives a new count.
- A restore from the back/forward cache. The page opens a new socket.
- A navigation to a page with a different socket owner.
- A missed frame.

This is why the design needs no poll and no acknowledgment protocol. The badge
is correct at each connect, and it is live between connects.

### Feedback stays a derived item *(locked)*

The panel shows unread feedback to a moderator. It does not write a
`notifications` row for each feedback message.

Migration `00020_feedback.sql` made the read state site-wide on purpose. The
badge answers one question: is there feedback that nobody read? A row for each
moderator gives a different, less useful answer, and it needs a join table.

The panel therefore has two sources:

1. Rows from the `notifications` table, which belong to one account.
2. A small set of derived items. Phase 1 has one derived item: the unread
   feedback count for a moderator.

`db.UnreadFeedback()` already caches the count behind a short TTL. The connect
frame includes the derived count for a moderator. `view.Viewer.UnreadFeedback`
stays as it is, because the server-rendered dot must agree with the socket.

Phase 1 stops the poll loop in `lio-notify.js`. Phase 1 keeps
`/api/mod/feedback/unread` and its tests, because the endpoint is cheap. Delete
the endpoint after Phase 2 shows that the socket badge is correct in production.

### A direct challenge creates a room first *(locked)*

A direct challenge is an open challenge with an invited account. The person who
sends the challenge creates the room and waits in it. The notification carries a
link to that room.

- Accept: open the room. This is the path that exists now.
- Decline: close the room.
- Expiry: close the room, in the same way that an abandoned open challenge
  closes.

The notification system does not know what a challenge is. It delivers a message
and a link.

The rejected alternative is a challenge record with no room. That alternative
creates no unused rooms. But it needs a new state before the room, its own
expiry, its own persistence and a new path that creates a room on accept. The
locked design reuses the waiting room, the deploy phase and the clock without a
change.

### The bell is for accounts only *(locked)*

An anonymous visitor has a uid and opens sockets. An anonymous visitor has no
name, so no person can address a message to that visitor. The header shows the
bell only when the viewer is signed in.

### Phase 1 has no toast *(locked)*

The three kinds in Phase 1 are `mod_action`, `milestone` and `system`. A person
can read all three later. None of them justifies an interruption.

The toast, the sound and the rule that follows arrive with challenges in
Phase 2, because a challenge is the first kind that expires.

**The rule for Phase 2:** while a clock runs, the client must not show a toast
and must not play a sound. It updates the badge only. A toast over the board
during a game is an interruption at the worst moment.

## Schema

```sql
CREATE TABLE notifications (
    id         BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    user_id    BIGINT      NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    kind       TEXT        NOT NULL CHECK (kind IN ('mod_action', 'milestone', 'system')),
    actor_id   BIGINT      REFERENCES users (id) ON DELETE SET NULL,
    body       TEXT        NOT NULL CHECK (body <> ''),
    link       TEXT        NOT NULL DEFAULT '',
    read_at    TIMESTAMPTZ
);

CREATE INDEX notifications_unread_idx ON notifications (user_id)
    WHERE read_at IS NULL;
CREATE INDEX notifications_recent_idx ON notifications (user_id, created_at DESC);
```

The columns are discrete. There is no JSON payload column. This follows the
`feedback` and `reports` tables.

`actor_id` is the account that caused the notification: the moderator, or later
the person who sends the challenge. The renderer uses `actor_id` to show the
name and to link to `/@/<name>`. A name inside `body` becomes wrong after a
person changes that name.

`ON DELETE SET NULL` on `actor_id` is different from the `CASCADE` on `user_id`.
When a person deletes an account, the database must keep the notifications that
the account caused for other people. The renderer shows a removed actor as a
plain message with no link.

`kind` uses a `CHECK` constraint, like `feedback.kind`. Phase 2 adds
`'challenge'` and an `expires_at` column in a new migration.

**The renderer must have a fallback.** During a deploy, two versions of the site
run at the same time. An older page can receive a row with a newer kind. An
unknown kind shows `body` as plain text. It must not fail.

## The reads

| Route | Method | Function |
|---|---|---|
| `/api/me/notifications` | GET | The list for the panel. Newest first, with a limit. |
| `/api/me/notifications/read` | POST | Mark one row read. |
| `/api/me/notifications/read-all` | POST | Mark all rows read. |

All three routes need a session. All three routes read `user_id` from the
session. A route must never accept a `user_id` from the client.

The list route sends `Cache-Control: no-store`. The content changes for each
account and for each request.

`notify.Push(db.NewNotification, actor)` is the write path. It writes the row and
then sends the frame. The write happens first. A frame that arrives before its
row makes the panel disagree with the badge.

`actor` is a display name for the frame only. The row stores `actor_id`, so the
panel resolves the current name on every read and a later rename leaves no old
name behind. The caller has the name in hand, which saves this path a query.

Both writes answer with the new count and also push it to the account's other
connections. The tab that made the request learns the count from the response;
every other tab and device holds its own badge, and nothing else would tell them
the backlog is gone.

## The interface

### The bell

The bell goes in the control group in the header, to the left of the account
name. The account name is the element that becomes shorter when the header is
narrow, so the icons stay together on the right.

The bell uses the `hdr-icon-btn` class, like the preferences button and the
theme button. The unread mark reuses the `unread-dot` class, which the moderator
badge uses now.

### The panel

The panel uses the pattern of `prefsPopover` and `profilePopover`:

- The scrim is `#menuScrim`. `navScript` opens and closes the panel.
- The panel resets on the `pageshow` event when `event.persisted` is true. A
  page that returns from the back/forward cache must not show an open panel.
- The panel has a maximum height. The list scrolls inside the panel.

```
┌─ Notifications ───────────── Mark all read ─┐
│ ⚔  drewtest challenges you        0:42 left │   ← Phase 2
│    1+0 rated · [ Accept ] [ Decline ]       │
├─────────────────────────────────────────────┤
│ ▎🛡 A moderator reviewed your report    2h  │
│ ▎📈 New peak rating in 1+0 blitz: 1687  6h  │
│   💬 3 unread feedback messages     (staff) │   ← derived
└─────────────────────────────────────────────┘
```

Each row has an icon for its kind, the message, and the time. The complete row
is a link when the row has a link. An unread row has a mark on its left edge,
like `feedback-row` with the `is-unread` class.

An empty panel shows a short sentence. It does not show an empty box.

**The rows are built in the client, not in templ.** Only the badge and the empty
panel come from the server. The list endpoint returns JSON, and a message that
arrives on the socket is the same shape as a row in that list — the HTTP
response reuses `proto.NotifyItem` for exactly this reason. One renderer then
serves both paths. A templ row renderer would mean a second one in JavaScript
for the arrival case, and the two would drift apart the first time a kind was
added. The cost is that the row markup is not covered by the view smoke tests;
the bell and the panel shell are.

An unknown kind must render. During a deploy two versions of the site run at
once, so a page can be handed a row whose kind it does not know. The client uses
a neutral glyph and shows the body, which is readable on its own. The CSS agrees:
`kind-*` only sets the stripe color, so a missing rule costs a tint, not a row.

**A row may be viewer-relative.** The follow row carries a follow-back toggle,
which is state about the reader rather than about the message, so `notify.Item`
takes a lookup for it and both paths — the panel's list and the arrival frame —
must supply one. That is the same rule the mapping already enforces for every
other field, extended to the first field whose value depends on who is reading:
one path resolving it and the other not is the bug the single mapping exists to
prevent. See *The row follows back* in `arch/FOLLOWING.md`.

### Read state

Phase 1 has one timestamp, `read_at`, so "I have seen that something arrived"
and "I have dealt with it" are the same event. Opening the panel clears the
badge and marks everything read.

This follows the locked intent — the badge should not nag after it has been
seen — but it is not the two-state model the design first described. That model
needs a `seen_at` beside `read_at`, and one column cannot express both.

The rows on screen keep their unread mark for the viewing they were opened in.
Stripping the marks in the same instant the panel opened would take away the one
thing the reader opened it to see: which of these are new. The next render shows
them read.

A row also marks itself read when it is clicked, which is what stops a followed
link from still being tinted on the way back.

### Constraints from earlier work

- The panel and the toast must not move the page content. The panel is
  absolutely positioned. The toast is fixed. This follows the rule that the site
  uses now: fade an element and disable it in place, and never use
  `display: none` on content that has a size.
- Tailwind removes the classes that it does not find in the source. The client
  builds some class names at run time from the kind. Add those names to a safe
  list, or write the complete name in the markup.
- Add each new `lio-*.js` file to the list in `src/Dockerfile`. esbuild
  minifies the files in that list. A file that is not in the list ships
  unminified.
- Run `templ generate ./view` after each change to a `.templ` file.
- Run `sqlc generate` after each change to the migrations or the queries.

## Phases

### Phase 1 as built (2026-07-29)

1. Migration `00021_notifications.sql`, `db/query/notifications.sql` and the
   `db/notifications.go` wrapper.
2. `channel.Socket.AcctID` and `channel.SendToAccount`, with tests in
   `channel/sendaccount_test.go` covering two devices on two channels, a second
   account, and the anonymous case.
3. The `notify` package: `Channel`, `IsNotify`, `Connect`, `Push`, `SendCount`.
4. The `/socket/me` bypass in `connHandler`, beside the `tv.IsTV` test, plus the
   account id and the moderator flag resolved at upgrade.
5. The `nt` payload tag and `proto_notify.go`, and the count frame at connect.
6. `www/handlers/api/me`: the list and the two writes, wired at `/api/me`.
7. `bellButton`, `notifyDot` and `notifyPanel` in `view/notifications.templ`,
   the badge on `Viewer.UnreadNotifications`, the panel joined to the popover
   group in `navScript`, and the component CSS in `app.css`.
8. `lio-notify.js` rewritten: it is the notification client for every account
   now, and it owns the badge, the panel, the `/socket/me` socket and
   `takeover`.
9. The ownership claim in `lio.js` and `lio-tv.js`, the `nt` route in both, and
   the handoff in `window.lioStopReconnect`.
10. Producers: a forced rename, a granted or removed title, and a lifted ban. A
    role change joined them on 2026-07-31 — see *What a moderation action tells
    the account* below.
11. Staff-count pushes on feedback submitted, read and cleared, with
    `db.ModeratorIDs`, `channel.SendToAccounts` and `proto.NotifyStaffMessage`.

**The acting moderator is not recorded as the actor.** The audit feed names them
for other staff, which is where that belongs. Naming them to the person they
sanctioned invites retaliation and tells that person nothing they can act on. A
ban is also not notified: the ban screen at the next login says more than a bell
can.

#### What a moderation action tells the account

The test each action is held to is the one `RenameHandler` states: *can the
player find this out any other way?* A rename changes their name under them, a
title appears beside it, a lifted ban restores a login — none of those announces
itself, so each is pushed.

A **role change** joined the list on 2026-07-31 (`roleNotice` in
`www/handlers/api/mod/actions.go`) and passes the same test twice over. An
appointment is invisible: nothing on screen says "you may now moderate", and the
tools simply appear the next time the new moderator happens to look. So the
message links to `/system`, which is the first useful thing they can now open.

A **demotion** is announced too, for the reason a removed title is: the controls
disappear, and discovering that by pressing one is worse than being told. It
carries no link — the page it would point at is the one they no longer have.
Standing an admin down to moderator is written as the appointment it also is
("You are now a moderator"), because the sentence should name the tools the
person still has rather than the ones they do not.

`roleNotice` is a pure function of the two roles and is tested as one
(`actions_test.go`). The copy is the whole feature here, and a wrong or missing
sentence is indistinguishable from not having built it.

**A player's own username change is deliberately not notified.** The one-time
casing change (`www/handlers/api/account/profile.go`) is made by the account
holder, in a dialog that reports the result. A bell for something somebody just
did to themselves is noise, and it would train them to ignore the bell for the
forced rename — which is the case that matters.

**Rating milestones are not built.** See the status note at the top.

### Phase 2 as built (2026-07-29)

1. Migration `00022_challenge_notifications.sql`: the `'challenge'` kind and
   `expires_at`. The challenge itself is **not** stored — see below.
2. `room.Params.InvitedUserID` / `InvitedName`, the authoritative gate in
   `Instance.Join`, and `IsInvited` for the advisory callers. No `PersistedRoom`
   field: a room is only persisted once both seats are committed, by which point
   the invitation is spent.
3. `/new/game` takes an `invite` username. `resolveInvite` refuses an unknown
   name, the challenger themselves, a banned account, an anonymous challenger,
   and any bot game; a targeted room is forced private.
4. `notifyChallenge` pushes the invitation with a link to the room.
5. `POST /api/me/challenge/decline`: the invited account closes the room through
   the existing `Cancel`, which is what tells the challenger — their waiting page
   already listens for it. Accept needs no endpoint; it is the room link.
6. `message.OnlineMember.Busy`, the `room` busy index (`room/busy.go`), the split
   pill on home roster chips, and the Challenge button on `/@/<name>`.
7. Challenge rows with Accept/Decline and a live countdown, the toast, the sound,
   and suppression while in a game.

**A challenge cannot outlive its challenger, and that is the model.** A waiting
room lives 5 minutes before anyone connects and about 60 seconds after its
creator's socket drops (`roomExpiryTime` / `reconnectGrace` in
`room/handlers.go`). So a direct challenge means "I am waiting for you right
now", not an invitation that waits for days. Confirmed as the wanted behaviour
when Phase 2 was scoped; the alternative is a stored pending-challenge record,
which reverses the locked "room up front" decision.

**The room is the only authority on whether a challenge is open.** There is no
state column: accepted, declined and expired are all answered by the room, and a
second copy here could disagree with it. `expires_at` is a display bound only —
it stops the panel offering an action that is certainly dead, and it is defined
as `room.ChallengeExpiry` so it cannot drift from the room's own grace. Accepting
a challenge whose room has gone lands on the existing room-gone redirect.

**Read-all leaves a live challenge unread.** Opening the bell means "I have seen
these", which finishes every other kind. A challenge is not finished until it is
accepted, declined or runs out, so marking it read would clear the one row that
still needs an answer — and the badge would stop saying somebody is waiting.

**Accepting retires the row, from the join.** Read-all deliberately skips a live
challenge, and decline retires its row explicitly — which left accept as the one
outcome that finished nothing. The invitation stayed unread in the panel,
counting against the badge and still offering an Accept for a game the person
was already playing, until it expired and some later read-all swept it.

The fix follows the same rule as decline: *the room is the authority*, so this
hangs off the join rather than off the click. Accepting has no endpoint to put
it in — the panel's Accept is the room link, and the ordinary join follows — so
`RoomJoinHandler` calls `retireChallengeNotification` once `room.Join` succeeds.
Doing it there rather than in the client also covers every other way in: the
notification link opened by hand, a shared room URL, a second tab.

The row is matched by its `link`, which is the only thing tying a notification
to a room (there is no room id column, and no state column — see above). Both
sides therefore build that link through one function, `challengeLink`: written
by `notifyChallenge`, matched by `db.MarkChallengeReadForRoom`. Drift between
them would make the UPDATE match nothing, silently, so `TestChallengeLink` locks
the shape. A room that names no account skips the query entirely
(`challengeToRetire`), so an ordinary open room's join costs nothing.

A failure is logged, not surfaced. The join has already succeeded and the game
is starting; the worst outcome is a stale row the recipient can clear
themselves, and refusing the join over it would be far worse. The new count is
pushed with `notify.SendCount` for the same reason the decline path does it:
every other tab and device holds its own badge and would otherwise keep counting
the accepted challenge until its next socket connect.

**Availability is an index, not a scan.** `room.AccountBusy` answers in constant
time from a package-level count of seats per account. It was a registry walk
first, which would have grown with the number of live games — the one thing a
lookup on every rendered roster name must not do. Like any second copy of the
truth it can drift, so each room reconciles only its **own** contribution
(`setBusySeats` diffs against what that room last registered, so a repeat call is
a no-op and a room can only remove what it added), and all four places a room's
seats change are covered: creation, a joiner claiming the seat, rehydration after
a restart, and teardown. Rematches flip colors between the same accounts, which
is not a membership change. `Busy` is deliberately wider than `Playing`: somebody
sitting on their own waiting page is not playing, but they are committed to the
next game.

**The roster chip is one split pill, not a chip and a button.** The name half
links to the player's profile, the sword half opens a challenge: two targets,
separately clickable and separately hovered, that read as a single object —
because that is what they are, a person and what you can do with them. The seam
is the sword's own left border, so no divider element is needed, and the left
half only gives up its right edge when there *is* a right half. The Arrivals
chips share the `.roster-chip` class and sit outside `.roster-item`, so none of
this reaches them.

Because the seam belongs to the sword, **the hovered half claims it**: hovering
the name lights the sword's left border to the colour the chip's own border
takes, and hovering the sword lights all four of its edges including that same
line. Without that rule the name half recolours only three of its four edges on
hover and reads as open-ended, since the fourth is somebody else's border.

An unavailable player reads as unavailable three ways at once: the sword is
gone, the presence dot turns from green to `--warn` amber, and a tag says which
kind of busy they are — `playing` at a board, `waiting` in a challenge of their
own. The tag is not decoration. The roster's rule is that state never rests on
color alone, and it also answers the question the missing sword raises.

**A declined challenger is told, not just dropped.** Cancelling the room sends
its waiting page home, and by default that is the generic "that room is gone" —
which reads as a fault when it is in fact an answer. So decline broadcasts a
redirect to `/?notice=challenge-declined` first, and `IndexHandler` owns the copy
for that key. The order matters: cancelling tears down the channel the redirect
is written to. It is best effort — the challenger may have closed the page, and
the socket teardown can race the write — with the room-gone path as the fallback,
so the worst case is the old wording rather than nothing. `RedirectWaiting` takes
its destination from the caller: the room knows which sockets are waiting, the
web layer knows where a person should go and what to tell them.

**The toast's dismiss is its own surface.** It was a glyph floating over the
message's corner, which overlapped the row inside and read as part of the
message. The card is now two surfaces side by side — the message, and dismiss as
a full-height strip with its own edge — the same idiom as the roster pill.
Dismiss and Decline must not be confusable: dismiss clears the card and leaves
the challenge in the bell, so it is neutral and separated, while Decline sits
inside the message and turns `--loss` red on hover.

**Accept and Decline are a tick and a cross**, not two words. The pair is one
yes/no question, and matched icon buttons read as a pair where two labels of
different lengths do not; the accessible name carries the word. They are built
with `createElementNS` rather than `innerHTML`, matching how the rest of that
file builds DOM and staying clear of the site's CSP.

**Toasts are suppressed on a page that owns the room socket**, rather than
strictly "while a clock runs". The clock's state lives in `lio-game.js`, and
reaching into it from the notification client would couple the two to suppress a
card during the few pre-game seconds when it would be just as unwelcome. The
coarser rule is also the safer one.

**The create dialog is reused, with three settings already answered.** The
Challenge button opens the existing create-game modal stamped with the target, so
every option the site supports comes free and there is one creation path.
Challenge mode **hides** the Opponent field, the Open Challenge toggle and the
Allow Anonymous toggle: the opponent is the named player, an invitation is not a
seek, and it is not open to anonymous joiners.

Hiding is the opposite of the rule the rest of that dialog follows, and the
difference is what the control reacts to. Choosing the computer *fades* the
public toggle because that choice is made inside the open dialog, and a layout
that jumps while somebody flips between opponents is exactly what the no-shift
rule exists to prevent. Challenge mode is fixed for the whole life of one
opening — nothing inside can turn it on or off — so the dialog simply opens
smaller and nothing moves under anyone. Three dimmed controls that can never
apply are noise in a dialog whose only job is the terms of one game.

Hidden is not harmless: those controls still submit whatever an earlier opening
of the same dialog left them holding, so `setChallenge` puts all three into the
state a challenge means on every open, and the Computer radio is disabled as
well. The server forces the same three regardless. That is also why the player
page carries the create dialog but **not** the bot difficulty modal: the picker
it would hand off to is unreachable there.

### Phase 3 as built (2026-07-29)

The message composer on `/system`: find one player, write to them, send. The
message arrives in their bell as a `system` notification.

1. `db.SearchUsers` and `GET /api/mod/users/search` — a substring match, closest
   first, capped at 8.
2. `POST /api/mod/notify` — length-bounds the body, resolves the recipient by
   id, pushes the notification and writes the audit entry.
3. `messagePlayer` in `view/system.templ`, under the feedback inbox, and its
   controller at the end of `lio-mod.js`.

**A search box, not a list.** The site has more players than any picker could
hold, and an operator writing to somebody already knows who — typing two
characters is faster than finding a name in a directory. The match is a
substring rather than a prefix, so somebody who remembers the middle of a name
still finds it, and results are ordered by closeness (an exact name, then the
shortest) rather than alphabetically. Two characters is the shortest term the
server answers: one matches most of the site and tells the operator nothing.

**It is a moderator tool, not an admin one.** It writes to one account, like
every other action a moderator takes, rather than changing something every
visitor sees — which is the line `/system` already draws between the audit feed
and the site controls.

**No actor on the notification, but an audit entry.** The message speaks for the
site; naming the individual operator to the person they wrote to invites a reply
nobody is watching for. The audit entry names them for other staff, and carries
the message itself as its reason — what was sent is exactly what needs to be
reviewable, so there is no second justification to ask for.

**No confirmation dialog**, unlike the moderation actions on the same page.
Those change what an account may do and are hard to undo; this sends a message,
and asking for confirmation on every one would train an operator to click
through the dialog that guards the bans. The send button is held down for the
duration of the request instead, because a double press would send twice.

**Typing again clears the chosen player.** Otherwise somebody could search for a
second name, not click it, and send to the first.

## A broadcast is one row *(built 2026-07-31)*

Migration `00026_broadcasts.sql`. One message stored one time, read by every
account.

The shape this is **not** is a `notifications` row for each account. That stores
the same sentence once per user, makes the write grow with the user table, and
still misses everybody who registers afterwards. So the message is one row and
each reader's state is derived:

- **`users.broadcast_seen_at`** — a watermark. Everything sent up to that moment
  has been seen. One timestamp, updated on read-all, is what makes reading
  affordable: reading is the common event and must not write a row per message.
- **`broadcast_acks`** — one row per *answer*, and only where somebody actually
  answered. Sparse by construction: an announcement stores nothing here.

`COALESCE(broadcast_seen_at, users.created_at)` is the watermark's floor, so an
account that registers today does not open its bell onto a year of
announcements. The same test on the message (`b.created_at > u.created_at`) says
it from the other side.

**The panel merges two stores, and the reader has one bell.** `/api/me/
notifications` appends the live broadcasts to the account's own rows and sorts
by time; the badge is `notify.Unread`, which is the two counts added. Splitting
them into "messages" and "announcements" would make somebody look in two places
for the same thing.

**The two id spaces are separate, which the client has to know.** A notification
and a broadcast can both be row 5. `NotifyItem.Broadcast` (`bc`) is therefore
half of the client's row key — `key(item)` in `lio-notify.js` is `"n5"` or
`"b5"` — and every lookup, the toast map and both busy sets go through it. It
also routes the writes: marking a notification read stamps its row, marking a
broadcast read moves the reader's watermark (monotonically, so an old message
read after a new one cannot bring the new one back).

**The one place the client may move the count itself.** A broadcast frame
carries no unread count and cannot: one frame goes to every signed-in socket and
their totals all differ, exactly as with the staff frame. So the client adds
one — and here that is *exact*, not an estimate: a message that was just created
is unread for every account that existed before it, without exception. The bump
is keyed on the row so a repeated frame cannot count twice, and the next socket
connect replaces the total outright.

**An anonymous visitor gets nothing.** `channel.SendToEveryAccount` skips
account id 0. A broadcast lands in the bell, a signed-out visitor has no bell,
and a message they can never clear is worse than no message. Reaching them is
still the site notice banner's job — which is why both exist and neither
replaces the other.

**A broadcast leaves no per-account history.** Once it is retired it is gone
from every panel, where a notification stays until its reader clears it. That is
the cost of one row, and it is the right trade for an announcement; something
one player needs to keep is addressed to them through the composer beside it.

**Admin-only, unlike the one-player composer.** That is the line `/system`
already draws: writing to one account is moderator work, and anything every
visitor sees is an admin's. It goes through the confirmation modal for the same
reason the site controls do — the one-player composer is deliberately
unconfirmed because it is frequent and small, while this reaches every account
at once and cannot be unsent, only retired after everyone has seen it. Logged
with a NULL target, like a settings change, and the message is the payload.

**Retiring is expiring now.** One column answers "when does this stop showing",
whether the moment was chosen in advance or forced. There is no separate state,
so nothing can disagree with `expires_at`.

**The tally has no denominator.** "How many accounts could have answered" is a
scan of the users table per row, for a number that moves every time somebody
registers. The answers are what an offer was sent to find out.

**The common case costs nothing.** `db.AnyLiveBroadcast` caches how many
messages are live, process-wide, invalidated on every write. While it is zero —
the site's usual state — no socket connect, no page render and no panel open
touches the broadcast tables at all. That matters because the count runs on
every connect of every signed-in account.

## A message can ask a question *(built 2026-07-31)*

`choices TEXT[]` and `response TEXT`, on **both** `notifications` and
`broadcasts`. A row with choices is not finished by being seen — only by being
answered.

This is the general case of a rule the site already had. *Read-all leaves a live
challenge unread* was the first instance: opening the bell means "I have seen
these", which finishes every ordinary row and none that is waiting on an answer.
The client now folds both into one predicate, `needsAction`, which decides three
things at once: what floats to the top of the panel, what survives read-all, and
what raises a toast.

**It is a property of a notification, not of a broadcast.** The question is
worth asking of one player as well as of everybody — a moderator answering a
report can ask that player to confirm they have read the decision — so both
composers offer the same control and the client has one renderer.

**The options are validated in SQL, in both stores.** `choices @> ARRAY[$choice]`
is part of the UPDATE and of the INSERT ... SELECT, so an answer that was never
offered matches no row and writes nothing. No handler holds a list of acceptable
answers, and no caller can forget the check.

**The first answer stands.** `ON CONFLICT DO NOTHING` on a broadcast, `response
IS NULL` on a notification. An offer that could be retracted and re-answered
would make its own tally a moving number; the panel shows the reader what they
chose instead of offering the buttons again, which is also what stops a second
tab answering twice.

**The answer is stored as its own label, never as an index.** An index becomes
meaningless the moment the options are edited, and a stored answer has to stay
readable years later. That is also why two options that read the same are
refused at the composer: they would tally as one, and nobody could tell which
button was pressed.

**Nothing else may clear the row.** `MarkNotificationRead` carries
`AND choices IS NULL` and read-all carries `AND (choices IS NULL OR response IS
NOT NULL)`, so clicking a question — from the panel, or from a link — cannot
finish it. The client stops there too, but the query is the guarantee.

**An ordinary broadcast raises no toast.** Toasts are for what cannot wait: a
challenge, which expires, and a question, which stays. An announcement reaches
everybody at once, which makes it the easiest thing on the site to over-use, so
it goes to the badge and waits like any other message somebody can read later.
Dismissing a question's card is still not answering it — the same distinction
dismiss and Decline already draw.

## Deferred

- **Delivery across instances.** The deployment is one host
  (`arch/STATE_PERSISTENCE_SCALING.md`). An in-process fan-out is correct today.
  That document already lists the surfaces that need work for more than one
  instance. Notifications join that list. The count at connect limits the
  damage: a missed frame corrects itself at the next connect.
- ~~**A broadcast to all accounts.**~~ Built on 2026-07-31, in the shape this
  entry named: one row, with a per-account read watermark. See *A broadcast is
  one row* below.
- **Preferences for each kind.** Phase 1 has three kinds, and a person cannot
  turn them off. Add preferences when the number of kinds makes that necessary.
- **Mail and browser push.** Out of scope. Both need a delivery service and a
  consent flow.
- ~~**Presence from the notification channel.**~~ Built on 2026-07-30. See
  *Presence is read from the sockets* above.

## Verification

Done for Phase 1:

- `go build ./...`, `go vet ./...` and `go test ./...` from `src/`. The only
  failure is `crypt`, which needs `DEV_CRYPTO_KEY` and fails the same way on a
  clean tree.
- `go test ./channel/ -race`, because the delivery walk reads the socket maps
  while connections start and stop.
- `channel/sendaccount_test.go`: two sockets for one account, on two different
  channels, both receive the frame; a socket for another account and an
  anonymous socket receive nothing. The group send is covered the same way,
  including that an account id of 0 in the set matches nothing.
- `www/ws/proto/proto_notify_test.go`: the three frame shapes, and the zero
  counts that must survive serialization.
- `room/challenge_test.go`: the join gate — a stranger with an account and an
  anonymous visitor are both refused, the invitee is admitted, a room with no
  invitation still admits anyone, and accepting registers both players busy.
- `room/busy_test.go`: the index tracks seats, counts two rooms for one account
  separately (a flag would clear on the first teardown), and ignores anonymous
  and bot seats so no stray `0` key can make `AccountBusy(0)` meaningful.
- `view/smoke_test.go`: the sword is offered only to a player who is neither
  playing, waiting in a room of their own, nor the viewer themselves; and the
  message composer ships to a plain moderator as well as an admin.
- `view/smoke_test.go`: the bell renders for an account and not for an anonymous
  visitor, the badge appears only above zero, unread feedback counts into it, and
  the client ships to every account rather than to moderators only.
- The 13 new component classes were confirmed in the built `app.css`, including
  the `kind-*` names the client builds at run time.

Done for the follow-back toggle and the role notification (2026-07-31), driven
through two logged-in browser contexts against a local Postgres:

- A real follow arrives on the recipient's open page with no reload, and the row
  offers **Follow back**. Pressing it writes the edge, settles on **Following**,
  and the row stops being unread. The state is still **Following** after a
  navigation to another page, which is what proves it comes from the server
  rather than from the click.
- The button's geometry is identical in both states (84×25), so the row does not
  move when it is pressed.
- An appointment renders as *You are now a moderator.* linking to `/system`; a
  removal renders as *Your moderator access has been removed.* with no link, as
  a block rather than an anchor.
- No client-side errors on any of it.

Still to do, and it needs a database:

- Manual checks with the `verify` skill:
  1. Sign in on two tabs. Write a notification. Both badges change.
  2. Open a room. Write a notification. The badge changes on the room socket.
  3. Leave the room after the game ends. Confirm that `/socket/me` opens.
  4. Restart the server. Confirm that the badge is correct after the reconnect.
  5. Navigate back to a page with an open panel. Confirm that the panel is
     closed.

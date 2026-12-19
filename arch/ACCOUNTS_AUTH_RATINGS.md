# Accounts, Auth & Ratings

Design + phased implementation reference for the lioctad user account system:
usernames, password auth with TOTP/passkey MFA, a unified server-side session
system, and Glicko-2 ratings. This is the living document for the work — update
the phase status markers as phases land.

Status: **Phases 1–3 complete** (built, unit + PG-integration tested,
browser-verified; not yet released). **Phases 4–5 built** (unit + view smoke
tested, full `go build`/`vet`/`test` green; PG-integration run + browser E2E
pending the polish pass — needs Docker). None released yet.

## Why

Lioctad has been fully anonymous: a random 16-char base58 `uid` inside an
AES-GCM-encrypted `lio` cookie (+ a plaintext JS-readable `uid` cookie),
seats/sockets/archives keyed off that uid, and generic player labels
("You"/"PLAYER"/"Opponent"/"BOT") everywhere. Accounts bring identity that
survives devices and cookie clears, usernames in every surface that shows a
generic label (rooms, pregame/challenge views, archive, OG images), and rated
play. The codebase anticipated this: `games`/`rooms` uid TEXT columns carry a
migration comment about future users FKs, `ListPlayerGames` exists unused,
`.clockRating` spans are stubbed at "0", and a `#loginButton` + "Accounts are
coming" modal stub ships today.

## Locked decisions

- **Unified sessions, single cookie.** The legacy `lio` + `uid` cookie pair is
  eliminated. Every visitor — anonymous or authenticated — carries one `sid`
  cookie holding an opaque 256-bit token; the server stores SHA-256(token) in a
  Postgres `sessions` table with a nullable `user_id` (NULL = anonymous) and a
  per-session `uid` (seat/socket identity, same 16-char base58 shape as
  before). Logging in upgrades the anonymous session **in place**: token
  rotated (session-fixation defense), `user_id` set, `uid` preserved so a live
  game seat survives mid-match login. Multi-device = multiple session rows per
  user. Sessions are revocable auth artifacts, never identity history — **no
  games→sessions joins, ever**.
- **Password hashing**: Argon2id (OWASP params), PHC string storage with
  params-in-string algorithm agility, rehash-on-login when params change,
  dummy-hash verification on unknown usernames (enumeration/timing defense).
- **MFA**: TOTP (pquerna/otp, secret encrypted at rest with the existing
  `crypt/` AES-GCM + `crypto_key` secret) and passkeys
  (go-webauthn/webauthn) as second factors, plus single-use recovery codes.
  Passkey credential storage is passwordless-ready (user handle, discoverable
  flag, AAGUID, transports) so first-factor passkey login later is
  handler-only work.
- **Ratings**: Glicko-2, per time-control category (`variant.Group`),
  hand-written `src/rating/` package, updated transactionally inside the
  archive commit. Rated games require both players logged in.
- **Anonymity**: anon play stays for casual/bot games ("Anonymous" label);
  only rated games require login. Email optional at signup (no email infra;
  no recovery without it — warned at signup).
- **Game↔user association**: nullable `white_user_id`/`black_user_id`/
  `creator_user_id` BIGINT FKs on `games` and `rooms`, stamped at archive time
  (NULL = anon/bot). The uid TEXT columns stay for anon/backfill continuity.
- **Username policy**: `^[A-Za-z0-9][A-Za-z0-9_-]{2,19}$`, case-insensitive
  unique (`lower()` index), display case preserved, reserved-word list, no
  renames initially.

## Integration constraints (verified)

- Cookies MUST be `SameSite=Lax` — Strict cookies are unreliably attached to
  WS upgrades by WebKit (webkit.org #255524); this is why game sockets ended
  up seated as spectators historically. The `/socket` path resolves the `sid`
  cookie **read-only** (never mints), preserving the old decode-only
  semantics; a missing/unresolvable session → empty uid → existing 4001 close
  + one guarded client reload, with the WS identity echo as desync detector.
- `view.Render` deliberately renders with `context.Background()`; viewer
  identity flows to templ via a render-context `Viewer` value only.
- `lio-game.js` read `getCookie('uid')` in ~8 places (turn checks, draw/
  rematch attribution, deploy color); the uid is now server-rendered as
  `window.__uid` (it is public — broadcast in move payloads as `w`/`b`).
- Clocks/timeline rows anchor to *players* not colors (`AnchorColor`/
  `AnchorID`); name display maps White/Black names through the anchor.
- Archival PGN `White`/`Black` tags carried raw uids and `backfill.go` parses
  them; Phase 2 moves uids to new `WhiteUID`/`BlackUID` tags with fallback.
- Bot uid is `''`; backfilled rows have `room_id=''` and historic uids — new
  columns are nullable, no FKs on the TEXT uid columns.
- `crypt/` loses its only consumer (the `lio` cookie) but is retained for
  TOTP secret encryption (Phase 4).
- `MutationGuard` (prod-only Sec-Fetch-Site/Origin) + Lax cookies = CSRF
  cover for all new POST endpoints; no token layer needed.
- `golang.org/x/crypto/argon2` is already vendored; `skip2/go-qrcode` is
  vendored (invite QR) and reused for TOTP enroll.

---

## Phase 1 — Unified sessions + accounts + login/register

Replaces cookie identity with server-side sessions; register/login/logout;
header shows username. Anon play behavior unchanged from the user's view.

- Migration `00005_users_sessions.sql`: `users` (id BIGINT IDENTITY, username
  TEXT display-case, email NULL, password_hash PHC TEXT, created_at;
  `lower(username)` unique index) and `sessions` (token_hash BYTEA UNIQUE,
  uid TEXT, user_id BIGINT NULL FK CASCADE, created_at/last_seen/expires_at,
  user_agent; partial index on user_id, index on expires_at).
- Queries `db/query/users.sql` + `sessions.sql`: CreateUser, GetUserByID,
  GetUserByUsernameLower, UpdatePasswordHash; CreateSession,
  GetSessionByTokenHash (LEFT JOIN users), RotateSessionToken (the login
  upgrade), TouchSession, DeleteSession, DeleteSessionsForUser[Except],
  ListSessionsForUser, DeleteExpiredSessions.
- New `src/auth/`:
  - `password.go` — Argon2id m=19456KiB t=2 p=1, 16B salt, 32B key;
    `HashPassword` / `VerifyPassword(phc, pw) (ok, needsRehash, err)`;
    precomputed `dummyPHC`; `subtle.ConstantTimeCompare`.
  - `username.go` — validation + reserved list.
  - `session.go` — cookie `sid` (HttpOnly, Secure=!local, Lax, Path=/);
    `NewToken` (32B crypto/rand → base64url; SHA-256 hash); `MintAnon`
    (7d sliding anon expiry), `Resolve` (expired→delete; throttled touch
    >5m stale slides expiry, 30d authed), `Upgrade` (rotate token + set
    user_id in place); ~30s in-process token_hash→Session cache (bounds
    revocation latency); in-memory store fallback when `!db.Ready()` keeps
    PG-less local dev working (anon-only, auth endpoints 503).
  - `middleware.go` — `SessionMiddleware` replaces `user.ContextMiddleware`:
    `/socket` resolve-only; static-asset paths skipped entirely (never mint
    for assets); page/API paths mint anon on miss; stale legacy `lio`/`uid`
    cookies actively expired.
  - `ratelimit.go` — in-process token bucket keyed `IP|usernameLower`,
    10 login attempts / 5 min.
- `src/user/` rework: `Context` becomes `{UID string; Account *Account}`
  (Account `{ID int64; Username string}` defined in `user` to avoid an import
  cycle); `GetID`/`GetContext` keep signatures; cookie codec deleted.
- Endpoints `/api/auth`: `POST register` (validate → create → Upgrade current
  session), `POST login` (rate-limit → dummy-hash on unknown → verify →
  rehash-on-login → Upgrade; Phase 4 inserts the MFA branch), `POST logout`
  (delete row, clear cookie), `GET username-available`. All 503 when
  `!db.Ready()`.
- Hourly `DeleteExpiredSessions` sweep (in-process ticker, persister pattern).
- UI: `view.Render` injects `Viewer{UID, LoggedIn, Username, AccountsEnabled}`
  into the render context; header shows username button + minimal profile
  popover when logged in, else the login modal (reworked `accountModal` with
  login/register tabs); `layout.templ` sets `window.__uid`; new
  `lio-auth.js` (added to the Dockerfile esbuild list); `lio-game.js` uid
  reads go through `myUid()`.

### Phase 1 — as built (notes; landed 2026-07-19, unreleased)

Implementation diverged from the sketch above in a few names/details worth
recording for later phases:

- **Function names**: `session.go` exposes `Mint(c)` (anon), `FromRequest(c)`
  (resolve, cache-first, throttled touch), `Login(c, sess, userID, username)`
  (the in-place upgrade — rotates token, preserves uid; also mints fresh if
  `sess==nil`), and `Logout(c)`. `Enabled()` == `db.Ready()` gates every auth
  endpoint. There is no `Upgrade`/`MintAnon`/`Resolve` — those were the
  planning names.
- **Cookie/TTL split**: the `sid` cookie is `MaxAge` 60d (client), while the
  server-side row slides at **7d anon / 30d authed** (`FromRequest` refreshes
  `expires_at` only when `last_seen` is >5m stale). A cookie pointing at an
  expired/missing row just resolves to nothing and a fresh anon session is
  minted.
- **uid to JS**: shipped as a server-rendered `<meta name="lio-uid">` read by
  `lio-game.js` `myUid()` — **not** a `window.__uid` global. The WS identity
  echo (`handleIdentity`) overwrites `sessionUid` if it ever disagrees, so the
  socket stays the dynamic authority. `getCookie` was removed from
  `lio-game.js` entirely (the plaintext uid cookie is gone).
- **Asset-skip rule**: `SessionMiddleware` skips any path whose final segment
  contains a `.` (`isAssetPath`) — hashed js/css, fonts, sounds, piece art,
  manifest.json, **and the OG card PNGs** (`/og/room/:id.png`). Page/API
  routes are dotless (room ids are base58). Legacy `lio`/`uid` cookies are
  expired on the same response that first mints a `sid`.
- **DB accessors**: `db/users.go` (`CreateUser` maps the 23505 unique
  violation to `db.ErrUsernameTaken`, `GetUserByUsername`, `UsernameTaken`,
  `UpdatePasswordHash`) and `db/sessions.go` (`CreateSession`,
  `GetSessionByTokenHash` → `SessionRecord`, `RotateSessionToken`,
  `TouchSession`, `DeleteSessionByTokenHash`, `DeleteSessionsForUser[Except]`,
  `DeleteSessionByID`, `ListSessionsForUser`, `DeleteExpiredSessions`). These
  do **not** degrade on `Pool==nil` — the auth package guards `Enabled()`
  first and uses its in-memory fallback store.
- **Endpoints** live in `www/handlers/api/account/account.go`, wired at
  `/api/auth` behind `middleware.AuthAPILimiter()` (30/min/IP) on top of the
  keyed per-username `AllowLogin` limiter (10 / 5min). Logout works even when
  accounts are disabled (still sheds the anon session).
- **Request logging**: the logger's leading identity field switched from
  `${cookie:uid}` to `${locals:uid}` (set by `SessionMiddleware`); asset
  requests log it empty.
- **Sweeper**: `auth.UpSweeper()` (hourly `DeleteExpiredSessions` + memStore/
  cache hygiene), started from `main.go` after `db.UpEvaluator()`.
- **Tests**: `auth/*_test.go` (password round-trip/rehash/malformed-PHC,
  username policy, token round-trip, limiter with injected clock);
  `db/sessions_test.go` (`TestSessionLifecycle` behind `DEV_LIO_PG_DSN`:
  mint → resolve → login upgrade preserving uid → touch → revoke, cleans up
  its user row); `view/smoke_test.go` `TestRenderHeaderViewerStates`
  (logged-out/in/disabled header via `renderSmokeViewer`).
- **Dev fixtures**: `drewtest` / `cdpplayer` accounts kept in local dev PG.

## Phase 2 — Username display everywhere + game/user association

- Migration `00006_game_user_ids.sql`: nullable user-id FKs on `games` and
  `rooms` + partial indexes.
- `player.Player`/`Snapshot` gain `UserID *int64`, `Username` (+ Phase-5
  fields `Rated`, `RatingDisplay` now — one snapshot break); **bump
  `persistVersion` → 2** (in-flight room snapshots dropped at that deploy —
  quiet window). New `player.Identity{UID, UserID, Username}` threaded through
  `room.NewParams` / `Instance.Join`; `RoomTemplatePayload` gains
  `WhiteName/BlackName/CreatorName`.
- Display rules: bot → `BOT`; logged-in seat → username shown to everyone
  including self; anonymous seat → self sees `You`, others see `Anonymous`.
  Touch points: `view/view.go` label helpers, `clock()`, timeline `.tl-name`,
  `game_info.templ`, `room_pregame.templ` ("{CreatorName} set up this game"),
  `handle_archive.go seatLabel` (+ LEFT JOIN users in archive queries), OG
  title/subtitle ("Challenge from {name}").
- Archive stamping: `db.GameRecord` gains `WhiteUserID/BlackUserID/
  CreatorUserID *int64`. PGN `White`/`Black` tags become display names;
  raw uids move to new `WhiteUID`/`BlackUID` tags; backfill prefers the UID
  tags with fallback to `White`/`Black` (old archives replay identically).

### Phase 2 — as built (notes; landed 2026-07-19, unreleased)

- **Migration `00006_game_user_ids.sql`**: nullable
  `white_user_id`/`black_user_id`/`creator_user_id BIGINT REFERENCES users(id)`
  on both `games` and `rooms`; partial indexes on the two games seat columns
  `WHERE … IS NOT NULL`. All nullable, no data migration — NULL = anon/bot,
  the TEXT uid columns are untouched.
- **`player.Player` / `player.Snapshot`** gained `UserID *int64`, `Username`,
  and the Phase-5 slot `RatingDisplay` (all `omitempty` in the snapshot).
  `player.DisplayName()` returns the raw username ("" for anon). New
  `player.Identity{UID, UserID, Username}` is the seat identity handlers pass
  to the room.
- **persistVersion → 2** (`room/persist.go`): folds in the account fields
  **and** the Phase-5 fields now, so Phase 5 needs no further snapshot break.
  `PersistedRoom` + `Params` gained `CreatorUserID *int64`, `CreatorName`,
  `Rated bool`; the seat account fields ride in `player.Snapshot`. v1 snapshots
  are dropped at the deploy — ship in a quiet window.
- **Room seams**: `NewParams(creator player.Identity, variant)` and
  `Instance.Join(seat player.Identity, joinToken)` now take identities (test
  call sites pass `player.Identity{UID: …}`). `GenTemplatePayload` fills
  `WhiteName/BlackName/CreatorName`. The `archiveRec` assembly (under stateMu)
  captures `WhiteUserID/BlackUserID/CreatorUserID` + the PGN display names via
  `seatArchiveName` ("BOT"/"Anonymous"/username). Handlers build the identity
  with `identityOf(c)` (`handle_room.go`) from `user.GetContext`.
- **Display rules** (`view/view.go` `seatColorLabel` + `topClockColor`/
  `bottomClockColor`): bot → "BOT"; logged-in seat → username (shown to
  everyone, including that player and in the archive); anonymous own seat →
  "You"; any other anonymous human → "Anonymous". Names resolve by color, then
  through the anchor for spectators. `RoomTemplatePayload` carries
  `WhiteName/BlackName/CreatorName` (username or "").
- **Archive** (`handle_archive.go`): the `gen.Game` rows now carry the
  `*_user_id` columns (`SELECT *`); `seatLabel(seatUID, seatUsername,
  viewerUID)` resolves them, with usernames fetched by
  `db.UsernameForID(*int64)` (new `GetUsernameByID` query). OG room card +
  `view.RoomMeta` interpolate the creator's username ("Challenge from
  drewtest").
- **PGN/backfill compat**: `buildArchivePGN(g, rec, end)` writes display names
  in `White`/`Black` and raw uids in new `WhiteUID`/`BlackUID` tags;
  `backfill.seatUID` prefers the UID tags and falls back to `White`/`Black`
  for pre-accounts PGNs. Tests: `TestBuildArchivePGNSeatTags`,
  `TestParsePGNSeatUIDTags`.
- **No JS changes**: `lio-game.js` only *reads* `.tl-name` (PGN export), so
  exported PGNs pick up usernames for free; the `.clockRating` span stays "0"
  until Phase 5.
- **Verified**: two logged-in accounts (drewtest vs cdpplayer) see each
  other's usernames on clocks + timeline + joiner page + OG title; a resigned
  drewtest-vs-bot game stamped `games.white_user_id=1, black_user_id=NULL,
  creator_user_id=1` and its archive page shows "drewtest" vs "BOT".

## Phase 3 — Profile popup account administration

- `view/account.templ` `profilePopover()` mirroring `prefsPopover` UX
  (hidden toggle, outside-click/Escape): username header, ratings summary
  slot, `<details>` sections — Change password, Sessions (lazy htmx-style
  fragment via `IsHTMXFragment`), Security (Phase 4), Log out / everywhere.
- Endpoints: `POST /api/auth/password` (verify current → rehash → revoke all
  other sessions), `GET /api/auth/sessions` fragment, `POST
  /api/auth/sessions/revoke`, `POST /api/auth/logout-all`.

### Phase 3 — as built (notes; landed 2026-07-19, unreleased)

- **auth helpers** (`session.go`): `CurrentSession(c)` (= `FromRequest`, the
  admin gate + current-session id source), `LogoutAll(c, userID)` (deletes all
  the user's sessions incl. current, drops the current cache entry, clears the
  cookie). `db.GetUserByID` added for the password-verify read.
- **Endpoints** in a new `www/handlers/api/account/admin.go`, wired via
  `wireAdmin` into the same `/api/auth` group: `POST /password`, `GET
  /sessions`, `POST /sessions/revoke`, `POST /logout-all`. An `authed(c)`
  helper resolves the session and writes 401 when not logged in (503 when
  accounts are disabled). Password change: verify current (403 on mismatch),
  `ValidatePassword` new (422), rehash, `UpdatePasswordHash`, then
  `DeleteSessionsForUserExcept(userID, currentID)` — the changer stays in, all
  others are revoked. Revoke is owner-scoped (`DeleteSessionByID(id, userID)`)
  and refuses the current session id (use Log out). `describeUA` reduces the
  stored User-Agent to a coarse "Browser on OS" (no versions); `relativeTime`
  renders "N minutes/hours/days ago" (date past a week).
- **UI**: `profilePopover` moved to a new `view/account.templ` and expanded
  (widened to `w-80`) — ACCOUNT header + username, then `<details>` sections
  (Change password form, Active sessions, Security Phase-4 stub) and the Log
  out / Log out everywhere row. `SessionList([]view.SessionView)` (type in
  `view/account.go`) is the fragment served by `GET /api/auth/sessions` — the
  current session is badged "This device" and has no Revoke button. Styles
  (`.account-section`/`.account-summary` collapsible rows, `.session-*` list,
  `.auth-ok`) added to `app.css`.
- **JS** (`lio-auth.js`): change-password submit (client-side confirm match →
  POST → success line), `logoutAllButton`, and the sessions section lazy-loads
  its fragment on first `<details>` toggle (injected via `innerHTML`) with
  event-delegated Revoke buttons that re-fetch the list.
- **Revocation latency**: revoking *another* session takes effect immediately
  in the DB but that session may still resolve from its ≤30s cache entry (only
  the current session's cache is dropped on self-actions). Documented, fine at
  single-instance scale.
- **Tests**: `view/smoke_test.go` (popover sections + `SessionList` fragment
  current/other rows + empty state), `db/sessions_test.go` `TestSessionAdmin`
  (list, owner-scoped revoke, except-sweep, `GetUserByID`). Browser + curl
  verified end-to-end: sessions list with "This device", revoke, password
  change (wrong current 403 / short 422 / valid 204 revoking the other 7 of 8
  sessions and keeping the changer), logout-all (2→0 + cookie cleared),
  unauthenticated 401s. cdpplayer's password was changed and restored during
  the check.

## Phase 4 — MFA: TOTP + recovery codes + passkeys

- Vendor `pquerna/otp` and `go-webauthn/webauthn` (vendor-size bump from
  transitive cbor/go-tpm).
- Migration `00007_mfa.sql`: `users.totp_secret_enc` (crypt.Encrypt),
  `totp_confirmed_at`, `webauthn_user_handle`; `recovery_codes` (SHA-256
  hashes — 80-bit random codes justify a fast hash; single-use `used_at`);
  `webauthn_credentials` (credential_id UNIQUE, public_key, aaguid,
  sign_count, transports, discoverable, backup flags, nickname).
- `auth/totp.go` (confirm-before-activate, ±1 step skew, replay guard,
  5/min limit), `auth/recovery.go` (10 codes, shown once, regenerate
  invalidates), `auth/webauthn.go` (RPID from `config.SiteURL()` +
  localhost origin; challenge SessionData in 5-min in-process TTL map),
  `auth/pending.go` (MFA-pending token — 5-min TTL, NOT a session;
  completing any factor performs the session Upgrade).
- Login-time endpoints `login/totp|recovery|webauthn/begin|finish`;
  management endpoints require password re-verify; TOTP enroll returns
  otpauth:// URL + QR data-URI (skip2/go-qrcode) + copyable secret and
  recovery codes exactly once at confirm.
- WebAuthn works on `http://localhost` (secure-context exception); LAN-IP
  dev does not — noted in dev docs.

### Phase 4 — as built (notes; landed 2026-07-20, unreleased, E2E-pending)

Diverged from the sketch in a few names/details; recorded for Phase 5 + release:

- **Deps**: `github.com/pquerna/otp v1.5.0` (+ transitive `boombuler/barcode`)
  and `github.com/go-webauthn/webauthn v0.17.4` (+ transitive `fxamacker/cbor`,
  `google/go-tpm`, `go-webauthn/x`) vendored. QR is rendered with the already-
  vendored `skip2/go-qrcode` from the otpauth URL (not pquerna's image path).
- **Migration `00007_mfa.sql`**: `users.totp_secret_enc BYTEA` /
  `totp_confirmed_at TIMESTAMPTZ` / `webauthn_user_handle BYTEA` (all NULLable,
  additive); `recovery_codes` (SHA-256 `code_hash`, `UNIQUE(user_id,code_hash)`,
  `used_at` NULL = usable); `webauthn_credentials` (credential_id UNIQUE,
  public_key, attestation_type, aaguid, sign_count BIGINT, transports (comma-
  joined TEXT), backup_eligible/backup_state/discoverable, nickname, last_used_at).
  Queries in `db/query/mfa.sql`; accessors in `db/mfa.go`
  (`WebAuthnCredentialRecord` decouples gen from auth). `UserRecord` gained
  `TOTPConfirmed` (read off the login row — no extra query for the TOTP case).
- **auth core** (all in-process, single-instance like the session cache):
  - `totp.go` — `EnrollTOTP` (secret + otpauth URL + PNG-data-URI QR),
    `Encrypt/DecryptTOTPSecret` (crypt AES-GCM), `VerifyTOTP` (±1 step skew, used
    at confirm), `ConsumeTOTP` (login: 5/min limiter + per-user replay guard).
  - `recovery.go` — 10 × 80-bit codes, base32 grouped `xxxx-xxxx-xxxx-xxxx`
    display, case/dash-insensitive `HashRecoveryCode` (SHA-256).
  - `pending.go` — the MFA-pending token (5-min TTL, opaque, **not** a session);
    `NewPending`/`ResolvePending` (non-consuming, so a failed factor retries)/
    `ConsumePending`.
  - `webauthn.go` — RPID/origin from `config.SiteURL()` (localhost:PORT in dev,
    octad.gg in prod), lazy `webauthn.New` via `sync.Once`; 5-min challenge
    store keyed per-session (`reg:<sessID>`) for enroll and per-pending-token for
    login; `waUser` adapter mints the user handle once on demand; passkeys are a
    **second factor** (UV preferred, ResidentKey preferred + credProps so they're
    passwordless-ready later). Uses the parse-body + `CreateCredential`/
    `ValidateLogin` variants (fiber has no `*http.Request`).
- **Endpoints** (`www/handlers/api/account/mfa.go`, wired via `wireMFA` into the
  same `/api/auth` group): `LoginHandler` now branches — after the password
  verifies, if `loginMFAMethods` reports TOTP or a passkey it returns
  `{mfa:true, pending, methods:{totp,passkey,recovery}}` instead of logging in.
  Completion: `POST /login/totp|recovery` `{pending,code}` and
  `POST /login/webauthn/begin|finish?pending=` (raw assertion body) →
  `finishPendingLogin` does the real `auth.Login`. Management (all password
  re-verify via `checkPassword`): `/totp/begin|confirm|disable`,
  `/recovery/regenerate`, `/webauthn/register/begin|finish?nickname=`,
  `/webauthn/credentials/rename|delete`, and `GET /mfa/status` (JSON the
  Security modal renders from). **Recovery codes: generate-once** — issued only
  when the account's first factor activates (`maybeIssueRecoveryCodes`), returned
  once, kept until explicit regenerate; the last factor's removal clears them
  (`cleanupRecoveryIfNoMFA`).
- **UI**: login modal gained an `#mfaStep` (single code field serving TOTP or
  recovery, a passkey button, alt-method switch links; tabs/forms hidden while
  up; reset on modal open/close). MFA management lives in a dedicated
  `securityModal` (a modal, not the popover — room for the QR + one-time codes,
  and no outside-click dismissal mid-ceremony), opened by the popover's
  "Two-factor & passkeys" button. `lio-auth.js` (already in the Dockerfile
  esbuild list) drives everything client-side incl. the WebAuthn
  base64url↔ArrayBuffer plumbing and `navigator.credentials` ceremonies; the
  Security section renders from `GET /mfa/status` JSON. New CSS in `app.css`
  (`.modal-wide`, `.auth-alt`, `.mfa-*`, `.pk-*`, `.qr-frame`, `.totp-secret`,
  `.recovery-*`).
- **No new startup wiring**: the pending-token + challenge stores sweep
  opportunistically; the existing `auth.UpSweeper` is unchanged.
- **Tests**: `auth/{totp,recovery,pending}_test.go` (verify/replay,
  code format+normalization, pending lifecycle+expiry), `db/mfa_test.go`
  (full accessor lifecycle behind `DEV_LIO_PG_DSN`), `view/smoke_test.go`
  (login MFA step + security modal presence). **Pending**: PG-integration run +
  browser E2E (TOTP/recovery/passkey) — deferred to the polish pass (needs
  Docker).

## Phase 5 — Glicko-2 ratings + rated games

- `src/rating/glicko2.go`: `Rating{R, RD, Sigma, Games}`, default
  1500/350/0.06, τ=0.75, per-game `Update` (single-opponent period),
  `Provisional()` (RD>110), `Display()` ("1650" / "1500?"). Tests pin
  Glickman's paper example (→ r'≈1464.06, RD'≈151.52) + RD inflation +
  symmetry.
- Migration `00008_ratings.sql`: `ratings(user_id, category, rating, rd,
  volatility, games, updated_at; PK(user_id, category))`; `games`/`rooms`
  gain `rated BOOLEAN NOT NULL DEFAULT false`. Rating history table
  deferred (reconstructable from rated games rows).
- Rated flow: `room.Params.Rated`; create requires logged-in creator +
  human opponent + non-casual variant (modal toggle rendered only for
  logged-in viewers, default Casual, server-validated); anon join of rated
  room → 403 + login prompt; same UserID on both seats refused. Rating
  update inside the `db.archiveGame` tx when rated + both user ids + real
  outcome: `SELECT … FOR UPDATE ORDER BY user_id` (deadlock avoidance),
  default-if-missing, update both sides, upsert. Aborted games never reach
  `storeGame` → no update.
- Display: `Player.RatingDisplay` captured at seat-claim (no per-render DB
  reads); `.clockRating` fills; pregame "{name} ({rating})"; OG "Challenge
  from drew (1650?)"; popover ratings summary. Archive shows names only
  (rating-at-game-time not stored — future work with rating history).

### Phase 5 — as built (notes; landed 2026-07-20, unreleased, E2E-pending)

- **`rating/glicko2.go`**: pure hand-written Glicko-2. `Rating{R,RD,Sigma,Games}`,
  `New()` = 1500/350/0.06, `tau=0.75`, `scale=173.7178`. `Update(opp, score)` is a
  one-game rating period (the way lio applies it); an internal `updatePeriod`
  takes any opponents + an explicit tau (tests drive it with the paper's three
  opponents + tau=0.5). `Provisional()` (RD>110), `Display()` ("1650"/"1500?"),
  and inactive-period RD inflation capped at the 350 default. Tests
  (`glicko2_test.go`) pin Glickman's example (r'≈1464.06, RD'≈151.52, σ'≈0.05999)
  plus win-raises/RD-shrinks, symmetry, RD inflation, and Display.
- **Migration `00008_ratings.sql`**: `ratings(user_id, category, rating, rd,
  volatility, games, updated_at; PK(user_id,category))` + `rated BOOLEAN NOT NULL
  DEFAULT false` on `games` and `rooms` (additive; existing rows unrated with no
  data migration). `rated` added to the `InsertGame`/`InsertGameIfNew`/`UpsertRoom`
  queries (insert-only on rooms). Queries in `db/query/ratings.sql`
  (`GetRatingForUpdate` FOR UPDATE, `UpsertRating` ON CONFLICT, `GetRating`,
  `ListRatingsForUser`); accessors + the transactional update in `db/ratings.go`.
- **Rating update** runs inside `archiveGame` (`applyRatingUpdate`), **only on the
  live path** (`!ifNew` — backfill never mutates ratings). No-op unless rated +
  both seats are distinct logged-in accounts + a real outcome (`rec.Outcome` ∈
  1-0/0-1/1/2-1/2; "*" aborted skips). Category = `rec.VariantGroup`. Both rating
  rows are locked `FOR UPDATE` in ascending user_id order (deadlock avoidance);
  missing rows default to unrated; both sides update off the *pre-game* opponent
  rating, then upsert. `db` imports `rating` (no cycle).
- **Create flow (ratings are implicit — no toggle)**: `newRoom` derives
  `params.Rated = !vsBot && creator.UserID != nil && !variant.Casual`, so a
  competitive (non-casual) human game created by a logged-in player is rated with
  no opt-in; bot/casual/anonymous games are always unrated. This applies to every
  creation path (custom, quick match, etc.). An **anonymous** creator's
  competitive human game still plays — just unrated — so anonymous timed play and
  quick match keep working (decision 2026-07-20: "rated only when logged in").
  There is no `rated` form field. The create modal shows a passive
  `.cg-rated-note` for logged-in creators ("Timed games against another player
  are rated", dimmed via `:has()` when the pick is bot/casual — no layout shift)
  and the Casual toggle hint now says "unrated". A logged-in creator's rated room
  therefore requires the opponent to log in too (the `room.Join` guard) — the
  only way a logged-in user gets a timed *unrated* human game is Casual mode.
- **Join guard**: `room.Instance.Join` authoritatively refuses an anonymous or
  same-account joiner for a rated room; `IsRated()` accessor + a friendlier
  handler pre-check redirect anonymous joiners back to the room page (which shows
  a "log in to play" prompt). The pre-game joiner view swaps the Join button for
  a "Log in to play" button (opens the login modal) when rated + viewer anon.
- **Display**: `RatingDisplay` captured at seat-claim — creator in `room.Create`,
  joiner in `room.Join` — via `captureSeatRating`/`ratingCategory` (no per-render
  DB read). `RoomTemplatePayload` gained `White/BlackRating`, `CreatorRating`,
  `Rated`; `clock(name, rating)` renders `.clockRating` only when non-empty; the
  pre-game summary shows a "Rated" badge + the creator's rating; `RoomMeta` +
  the OG card interpolate "Challenge from {name} ({rating})". The profile popover
  has a lazy-loaded ratings summary (`GET /api/auth/ratings` → chips), fetched on
  first popover open by `lio-auth.js`. Archive still shows names only.
- **Per-game rating history + archive display (added 2026-07-20)**: migration
  `00009_game_ratings.sql` adds `games.white_rating`/`black_rating` TEXT (the
  seat's display rating **going into** that game — "rating at the time of the
  game") + `white_rating_delta`/`black_rating_delta` SMALLINT (the signed change
  that game applied), all NULL for casual/anon/bot and pre-tracking rows. They
  are snapshotted in `archiveGame` (which now runs `applyRatingUpdate` **before**
  the game insert; `SeatRating.AtGame` carries the pre-game display). The archive
  page — server-rendered per game, since its timeline links do a full
  `/<room>/<n>` navigation — reads them into `ArchiveModel.Top/BottomRating` +
  `…RatingDelta` (oriented like the names) and the shared `clock(name, rating,
  delta)` component renders "1650 +8" (green gain / red loss via `.clockRatingDelta`).
  Live clocks pass delta 0 (no delta on the clock — that lives in the game-over
  popup). Note: the archive shows the **pre-game** rating (historical), whereas
  the live game-over popup shows the **resulting** rating + delta — live is
  current, archive is at-the-time.
- **Live rating change (added 2026-07-20)**: `applyRatingUpdate` returns a
  `db.RatingResult` (per-seat new display + signed delta, keyed by uid);
  `ArchiveGame` surfaces it, and `archiveToDatabase` (storeGame goroutine) calls
  `Instance.applyRatingResult`, which refreshes each seat's stored
  `RatingDisplay` under `stateMu` and broadcasts a new `proto.RatingUpdatePayload`
  (tag `rc`; `ru` was taken). The client (`handleRatingUpdate` in lio-game.js)
  maps White/Black to clocks by the finished game's color orientation (same as
  the clocks), so the **clock ratings update in place and persist through a
  rematch's color flip**, and fills a compact **game-over card row** per player
  (name · new rating · green/red ±delta — `#result-ratings` / `.rr-*`, cleared by
  `showResult`, collapsed for casual). Delivery is transactional + async but the
  archive (fast local PG write) beats the result card's 1000ms fade-in;
  `channel.Broadcast` is per-socket FIFO so `rc` can't precede the game-over `g`.
  Reconnects miss the one-shot `rc` but re-render correct ratings from the
  updated `RatingDisplay`.
- **Tests**: `rating/glicko2_test.go`, `db/ratings_test.go` (transactional update
  + no-op guards + the returned `RatingResult` deltas/uids, behind
  `DEV_LIO_PG_DSN`), `view/smoke_test.go` `TestRenderRoomRated` (clock ratings +
  OG title + `#result-ratings` slot in-game; "Rated" badge + creator rating in
  the pre-game; casual shows neither). **Pending**: PG-integration run + a full
  rated game E2E (incl. the live delta + rematch clock refresh) — deferred to the
  polish pass.

---

## Polish pass (post-Phase-5, unreleased)

Follow-on refinements once Phases 1–5 were built. Tracked here as they land.

### Edit Profile — email + one-time username casing change (built 2026-07-21)

The profile popover header gained a pencil button (`#editProfileButton`,
`iconPencil`) that opens a new **Edit Profile modal** (`editProfileModal` in
`view/account.templ`, `#modalEditProfile`, rendered in the logged-in header
block beside `securityModal`). Two low-stakes edits, driven by `lio-auth.js`
`initEditProfileModal()`:

- **Email** — set / change / clear the optional account email. Endpoint `POST
  /api/auth/email`; empty value clears it (`email` → NULL). No password
  re-verify (no recovery value yet, no email delivery). Query `UpdateEmail`.
- **Username** — the single allowed change, **restricted to capitalization**.
  Migration `00010_username_change.sql` adds `users.username_changed_at
  TIMESTAMPTZ` (NULL = unused). Endpoint `POST /api/auth/username`: validates
  the policy, requires `strings.EqualFold(new, current)` (casing-only, 422
  otherwise), rejects a no-op (422) and any second attempt (409). The
  once-only + casing rule is also enforced atomically in SQL —
  `UpdateUsernameCasing` (`:one … WHERE username_changed_at IS NULL AND
  lower(username)=lower($2) RETURNING username`; no row = refused). On success
  `auth.DropSessionCache(c)` drops the ≤30s cached resolution so the client's
  follow-up reload re-renders the new casing (the session carries `Username`
  from the sessions LEFT JOIN). Because it's casing-only the `lower()` unique
  index is unaffected — no collision.

`GET /api/auth/profile` prefills the modal (username, email,
`usernameChangeAvailable`) on open — no per-render DB read, matching the
sessions/ratings lazy-load pattern. `UserRecord` gained `UsernameChanged`
(`username_changed_at.Valid`). `parseEmail` is shared by register + email edit.
Handlers in `www/handlers/api/account/profile.go` (wired via `wireProfile`);
`authed(c)` gate reused. Smoke test asserts the modal markup + username prefill.
**Verified** (local PG + CDP, 2026-07-21): email set/clear/reject-bad, casing
change → one-time lock (409), non-casing (422), no-op (422), unauth (401); DB
shows updated display case + stamped `username_changed_at`; modal renders with
prefilled values + availability-driven lock. Throwaway accounts cleaned up.

### Anonymous "create account" shim on live room pages (built 2026-07-21)

A thin, dismissible CTA above the game grid nudging anonymous viewers to sign
up. `roomAnonCta()` (`view/room.templ`) renders `#roomCta` as the first child
of `.game-room` — gated `!viewer(ctx).LoggedIn && viewer(ctx).AccountsEnabled`
so it never shows to logged-in users or in PG-less dev — matched to the grid
width (`min(96vw,60rem)`→48rem at ≥900px) so it aligns with the board + rail and
barely shifts them down (~41px tall). Copy names both hooks ("username and rated
games"). The **Create account** button (`#roomCtaCreate`) opens the header's
existing `#modalAccount` straight to the **register** tab (`lio-auth.js` calls
`activateTab('register')`, in scope in the logged-out modal section). The **×**
(`#roomCtaDismiss`) sets `localStorage.roomCtaDismissed=1` and
`html[data-roomcta="off"]`; the head no-flash script (`layout.templ`) reads that
key and stamps the attribute **before first paint**, and `.room-cta` CSS hides
on it — so a dismissed shim never flashes back on reload ("if they close it, it
should not come back"). Styles live in `app.css` (`.room-cta*` in the components
layer). Smoke test `TestRenderRoomAnonCta` covers all three gate states. Browser
E2E verified (2026-07-21): shim above board, Create→register tab, dismiss→hidden
+ persisted across reload, no console errors.

### Pre-game room overhaul (built 2026-07-21)

`view/room_pregame.templ` redesigned around three decisions made with the user
(challenger card / share-first creator hero / plain-language clock):

- **Joiner — challenger card**: a `.challenger-card` block under the head makes
  the challenger unmissable — initial-letter `.avatar-chip` (accent-tinted
  circle; "?" for anonymous), username or "Anonymous player", `.rating-chip`
  ("1500?"), and "Challenger · plays {White|Black|a random color}"
  (`challengerColorName` — the joiner's `PlayerColor` is the open seat, so the
  challenger holds the other side; `BlindColor` hides it). Head sub simplified
  to "The game starts the moment you take the seat."
- **Creator — share-first hero**: `.wait-hero` regridded to `"invite invite" /
  "qr summary" / "qr actions"` (≥34rem; mobile stacks invite → summary → QR
  fold → cancel). The invite link + copy button lead full-width; the QR demoted
  to a compact tile (`.qr-tile-sm`, 8.5rem); **Cancel demoted from btn-danger
  to a quiet `.cancel-ghost`** (loss-tinted on hover, bottom-right) — a waiting
  room's loudest element should never be the destructive one. Logged-in
  creators get a `.wait-identity` head line: "Playing as {name} ‹rating›".
- **Clock decode**: `gameSummary` (game_info.templ, pre-game only) gained a
  `wait-note` line from `humanClock(v)` (view.go) — "30 seconds each + 1 second
  per move", minutes preferred ("3 minutes each"), delay-only ulti → "5 seconds
  delay per move", casual → "Unlimited time" — plus " · arrange your pieces
  before play" for Deploy variants.

JS hooks preserved: `#qrFold` (closed on load <34rem by lio-room-create.js),
`#copyInviteButton`, `#gameInviteLink`. `.rating-chip` is shared by both views.
Smoke tests extended (creator identity line, ghost cancel + no btn-danger,
humanClock text, challenger card anon/named/blind-color states). Browser
verified across creator/joiner × desktop/mobile × anon/rated (2026-07-21).

### Player titles (built 2026-07-21)

Lichess-style account **titles** ("GM"/"WFM"/…) shown to the left of a
player's name wherever a name renders, highlighted in the current board theme's
`--accent` (so the badge retints with the theme). **No assignment UI by design**
— an operator points an account at a title row directly in the DB.

- **Migration `00012_user_title.sql`**: nullable `users.title TEXT` (NULL for
  the vast majority). `GetUserByID`/`GetUserByUsernameLower` (`SELECT *`) pick it
  up into `db.UserRecord.Title`; `GetSessionByTokenHash` gains `u.title` →
  `db.SessionRecord.Title`; new `GetUserDisplayByID`/`db.UserDisplayForID`
  resolves username+title together for the archive (which has no live player
  record).
- **Identity flow** (mirrors username exactly): `SessionRecord` → `auth.Session`
  → `user.Account` → `view.Viewer` (header + own seat), and `player.Identity` →
  `player.Player`/`Snapshot` (captured at seat-claim, like `RatingDisplay`) →
  `RoomTemplatePayload.White/Black/CreatorTitle`. `auth.Login` and `auth.Pending`
  carry `title` alongside `username` so a just-logged-in render shows it without
  waiting for the ≤30s session cache to re-resolve.
- **No `persistVersion` bump**: `player.Snapshot.Title` + `PersistedRoom.Creator
  Title` are additive `omitempty` fields — an older snapshot restores with an
  empty title (a purely cosmetic gap for the rest of that one restored game; the
  title never touches game logic or archival), which is strictly better than
  dropping every in-flight room at deploy.
- **Render**: a single `playerTitle(title)` templ component (accent badge, emits
  nothing when empty) placed before the name at every site — header
  `#profileButton`, live + archive clocks (inside `clock()`), match timeline
  `.tl-name`, pre-game creator identity + challenger card. OG surfaces
  (`view.RoomMeta` + `handle_og.go` challenge card) prefix the creator's title
  into "Challenge from GM drew". CSS `.player-title` (`app.css` components layer):
  `color: var(--accent)`, bold, font-size inherited so it scales to each context.
- **templ gotcha hit + fixed**: `@playerTitle(x){ name }` on one line parses the
  `{ name }` as the component's **children block** (dropping the name), and an
  `@playerTitle(x)` inline in a running-text line renders as **literal text**.
  Both broke initially (header button + "Playing as" line). Fix: put the
  component call on its own node line with the following name as a separate node
  (`<span>{ name }</span>` or a sibling element) — never `){` adjacent and never
  `@call` mid-text.
- **Tests**: `view/smoke_test.go` `TestRenderPlayerTitle` (clock badge present
  when titled / absent when not) + header viewer-states asserts the own-title
  badge; `auth/pending_test.go` round-trips title through the pending record;
  `db/sessions_test.go` `TestSessionLifecycle` asserts the title rides the
  sessions↔users join. Build/vet/full suite green. **Pending**: live browser E2E
  with a DB-assigned title (set `UPDATE users SET title='GM' WHERE …`).
- **Fixed after first cut**: `db.GetSessionByTokenHash` selected `u.title` and
  `SessionRecord` had the field, but the hand-written struct mapping never copied
  `s.Title` into `rec.Title` — so every session *re-resolved from the DB* came
  back title-less. `auth.Login` sets the title directly (from the login user-row
  read) and caches it, so it showed right after login but vanished once the ≤30s
  session cache expired or the process restarted (cache cleared → forced
  DB re-resolve), and returned only on the next re-login. One-line mapping fix +
  the `TestSessionLifecycle` regression assertion.

### Titles as rows + per-title tooltip (built 2026-07-25)

The free-form `users.title` string became a **relation**: a title is an object
with its own identity, and an account references one by id. The badge now
hovers the title's full name ("GM" → "Grandmaster") instead of the generic
"Player title" tooltip, and renaming a title (or fixing its wording) is one
`UPDATE` rather than a rewrite across every account holding it.

- **Migration `00014_titles.sql`**: `titles (id SMALLINT identity, created_at,
  code TEXT, name TEXT)` + `UNIQUE (lower(code))` — codes are matched
  case-insensitively like usernames, so "gm"/"GM" can't coexist. Seeded with the
  site titles (OG/DEV/MOD) and the chess-style ladder (GM…WCM, LM). `users`
  gains `title_id SMALLINT REFERENCES titles (id) ON DELETE SET NULL` with a
  partial index (`WHERE title_id IS NOT NULL` — titled accounts are a rounding
  error of the table), backfilled from the old column: distinct free-form values
  not covered by the seed mint their own row (code doubling as name) before
  `users.title` is dropped. The Down reverses it (code written back into a
  restored `title TEXT`); the round trip was exercised against the dev DB.
- **`title.Title` value type** (new leaf package, zero deps, `variant.Variant`
  naming precedent): `{Code, Name}` — the display half of a titles row, with
  `Set()` and `Tooltip()` (name, falling back to code). The row id stays in the
  data layer; nothing above it does anything but render the badge. It replaces
  the `string` at *every* hop of the identity flow above (`UserRecord` →
  `SessionRecord` → `auth.Session`/`auth.Pending` → `user.Account` →
  `view.Viewer`, and `player.Identity` → `player.Player` →
  `RoomTemplatePayload`), so there is no seam where the tooltip could be lost.
  Queries resolve it with a `LEFT JOIN titles` (`GetUserByID`,
  `GetUserByUsernameLower`, `GetUserDisplayByID`, `GetSessionByTokenHash` —
  which the ≤30s session cache already shields from per-request cost).
- **Still no `persistVersion` bump**: the room snapshot keeps the title *flat*
  (`player.Snapshot.Title`/`TitleName`, `PersistedRoom.CreatorTitle`/
  `CreatorTitleName`) rather than embedding the struct, so `"tt"` stays wire-
  compatible with what older builds wrote — a v2 snapshot restores code-only
  and its tooltip falls back to the code. Persisting the display strings (not
  the row id) also means a restored room never re-reads the DB for a badge.
- **Render**: `playerTitle(t title.Title)` emits
  `<span class="player-title" title="{Tooltip}">{Code}</span>`; PGN seat names
  and the OG challenge card use `.Code` (the tag/card format is unchanged, so
  archived PGNs stay byte-identical).
- **Tests**: `TestRenderPlayerTitle` now asserts the code, the full-name
  tooltip, and the code fallback for a name-less title; `TestSessionLifecycle`
  assigns via `title_id = (SELECT id FROM titles WHERE code = 'GM')` and asserts
  both fields ride the sessions↔users↔titles joins.

## Cross-cutting risks

1. **iOS/WebKit**: `sid` is Lax; `/socket` never mints; 4001 + guarded
   reload recovery unchanged.
2. **Session-per-visitor rows**: mint only on page/API routes; 7d anon
   expiry + hourly sweep bounds growth; crawler heuristic only if table
   size ever warrants it.
3. **Legacy cookie migration**: old `lio`/`uid` cookies ignored and
   actively expired — a one-time identity reset (equivalent to the old
   MaxAge-0 browser-close expiry).
4. **fasthttp ctx reuse**: `strings.Clone` anything from fiber ctx that
   outlives the request (precedent `ws.go`).
5. **persistVersion → 2** once (Phase 2, including Phase-5 snapshot
   fields): in-flight room snapshots dropped at that deploy.
6. **`db.Ready()` degrade**: in-memory anon store for PG-less dev; auth
   503 + disabled login button; prod already refuses to boot without PG.
7. **In-process state** (session cache, rate limiter, MFA-pending,
   WebAuthn challenges): single-instance only; Redis `lio:*` namespaces
   are the escape hatch when multi-instance lands.
8. **Build system**: `lio-auth.js` in the Dockerfile esbuild list; per
   phase run `templ generate ./view`, `sqlc generate`,
   `bin/build-assets.sh`.
9. **Same-account-both-seats**: refused for rated; allowed casual.

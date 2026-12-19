# Performance & Security Audit — octad.gg

*Audited 2026-07-09 against `master` @ `0ae37db0` (v0.9.16). Scope: the Go
server (`src/www`, `src/user`, `src/crypt`, `src/assets`, middleware), the
templ view layer / client asset loading, and the deploy surface
(`src/Dockerfile`, `deploy/docker-compose.yaml`, `src/fly.toml`). Pure game
logic (octad library) and the engine were out of scope.*

Findings are grouped by area, each with a severity, evidence, and a concrete
fix. A proposed prioritization is at the end — nothing here has been changed
yet.

Severity scale: **Critical** (exploitable now, meaningful impact) · **High**
(real weakness, needs deliberate fix) · **Medium** (worth fixing soon) ·
**Low** (hygiene / polish).

---

## 1. Security

### S1. Identity cookie uses unauthenticated AES-CFB, not AEAD — **High** — [DONE]

> **[DONE 2026-07-09]** Replaced AES-CFB with authenticated **AES-GCM**.
> `crypt.gcm()` now returns a `cipher.AEAD`; `Encrypt` seals with a fresh random
> 12-byte nonce prepended to the output, and `Decrypt` splits the nonce and
> calls `Open`, which verifies the auth tag and returns an error on any
> tampering/truncation. This closes the cookie-forgery vector: bit-flipping the
> enclave cookie to rewrite the `ID` field now fails authentication instead of
> silently decrypting to attacker-influenced bytes.
>
> **Cookie cleanup / migration:** `user.ContextMiddleware` was refactored so a
> cookie that fails to decrypt or validate — which includes *every* cookie from
> the old CFB scheme, plus any tampered/mismatched pair — is treated exactly
> like a missing cookie: a fresh anonymous identity is minted **in place**
> (overwriting both cookies) and the current request proceeds. This replaces the
> old wipe-cookies-and-302-home path, so the GCM cutover is invisible to
> existing visitors (no bounce to `/`) and stale cookies self-clean on next
> request. Decode/validate/mint logic is extracted into `decodeContext` and
> `mintAnonymous` helpers (the `/socket` path reuses `decodeContext`, preserving
> its never-mint/never-redirect contract). `wipeContext` was removed.
> **Implications:** GCM ciphertext is ~12B larger (still tiny); the old
> `testDecrypt` (which relied on CFB "succeeding" on raw plaintext) was
> repurposed into `testTamperDetected`, a positive regression test for the AEAD
> guarantee. No accounts exist yet, so no real sessions are disrupted.

*Original finding:*

**Where:** `src/crypt/cipher.go`, `src/crypt/encrypt.go`, `src/crypt/decrypt.go`

The helper is named `gcm()` but it only builds a raw AES block cipher; the
actual mode is **CFB with no MAC** (`cipher.NewCFBEncrypter`). CFB provides
confidentiality only — the ciphertext is *malleable* and `Decrypt` has no way
to detect tampering (it only fails on bad base64 or a too-short input; any
other tampered input "successfully" decrypts to garbage or, worse, to
attacker-chosen bits).

Why this matters here: the `lio` enclave cookie is the server's identity
mechanism. `user.ContextMiddleware` trusts any cookie that decrypts to JSON
whose `ID` matches the (plaintext, attacker-settable) `uid` cookie. CFB
bit-flipping lets an attacker who knows their own plaintext (they do — it's
their own anonymous context, with a known JSON shape) flip bytes of the
ciphertext to rewrite the `ID` field to a victim's uid, then set the matching
`uid` cookie. That forges a seat as any known player — enough to move/resign
in their live games via the WS session, since `IsPlayer(uid)` is the only
seat check (`src/www/ws/ws.go:123`).

**Fix:** use real AES-GCM (`cipher.NewGCM` + random nonce, nonce prepended to
ciphertext; `Open` fails closed on any tampering). The function name says this
was the intent all along. Old cookies will fail to decrypt after the switch —
that path already exists and is graceful (`wipeContext` re-mints an anonymous
identity). Small, self-contained change; `crypt_test.go` should gain a
tamper-detection test.

### S2. No security response headers at all — **High** — [DONE]

> **[DONE 2026-07-09]** Added `middleware.SecurityHeaders()`
> (`src/www/middleware/security.go`), wired globally in `www.go` right after
> panic recovery so the headers ride on every response — pages, static assets,
> redirects, and error pages. Sets on all responses: `X-Content-Type-Options:
> nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy:
> strict-origin-when-cross-origin`, `Permissions-Policy` (camera/microphone/
> geolocation/browsing-topics all disabled), and a `Content-Security-Policy`.
> Adds `Strict-Transport-Security` (2yr, includeSubDomains) **prod-only** —
> local dev is http, so pinning localhost to https would break iteration.
>
> **CSP shape & a key constraint:** the policy is
> `default-src 'self'` with `script-src 'self' 'unsafe-inline'`,
> `style-src 'self' 'unsafe-inline'`, `img-src 'self' data:`,
> `font-src/media-src/connect-src 'self'`, `frame-ancestors 'none'`,
> `base-uri/form-action 'self'`, `object-src 'none'`. `'unsafe-inline'` for
> scripts is **required, not lazy**: the view layer uses inline `onclick`
> handlers (theme/prefs buttons, 404 back button) which are authorized *only* by
> `'unsafe-inline'` — a nonce or hash does not cover inline event handlers, so a
> nonce scheme would silently break those buttons. Same for the inline `style=`
> on the theme swatch and the no-flash `<script>`. This is enforced (not
> Report-Only); the CSP still blocks injected external scripts, plugins, framing,
> and cross-origin connects/images.
> **Implications:** the game WebSocket relies on `connect-src 'self'` covering
> same-origin `wss:` (CSP3 behavior, stable in all current browsers) — this is
> the one line to smoke-test after deploy. **Tightening path** documented in
> code: move the `onclick` handlers to `addEventListener` in `lio.js`, then swap
> to `script-src 'self'` + per-request nonce and drop `'unsafe-inline'`.

*Original finding:*

**Where:** `src/www/www.go` `wireHandlers` / `src/www/middleware/middleware.go`

No handler or middleware sets any of: `Content-Security-Policy`,
`X-Content-Type-Options`, `X-Frame-Options` / `frame-ancestors`,
`Referrer-Policy`, `Permissions-Policy`, or `Strict-Transport-Security`.
Notably:

- **Framing:** nothing stops another site iframing lioctad and clickjacking
  the game UI. `frame-ancestors 'none'` (+ `X-Frame-Options: DENY`) is free.
- **MIME sniffing:** `X-Content-Type-Options: nosniff` is free.
- **Referrer:** room URLs are capability-ish (`/:id`, and the cancel token
  travels in a form); `Referrer-Policy: same-origin` (or
  `strict-origin-when-cross-origin`) keeps them out of third-party logs.
- **CSP:** the highest-value header but needs staging: the view layer has
  legitimate inline `<script>` blocks (no-flash theme script in
  `view/layout.templ`, modal + nav scripts in `view/components.templ`,
  notfound back button) and one third-party script (howler via cdnjs, see P2).
  A realistic starting policy: `default-src 'self'; script-src 'self'
  'unsafe-inline' https://cdnjs.cloudflare.com; style-src 'self'
  'unsafe-inline'; img-src 'self' data:; connect-src 'self' wss:;
  media-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action
  'self'`. Tighten later by moving inline scripts to hashed/nonce'd blocks
  (templ supports nonce via context) and self-hosting howler, which removes
  the cdnjs allowance.
- **HSTS:** TLS terminates at Cloudflare (tunnel ingress per
  `deploy/docker-compose.yaml`), so either enable HSTS at Cloudflare or send
  it from the app; the app can't see scheme, but sending it unconditionally is
  fine since prod is HTTPS-only.

**Fix:** a small custom middleware (or fiber's `helmet`) in `middleware.Wire`,
with the CSP behind a constant so it's easy to iterate. Suggest starting with
`Report-Only` for CSP for a deploy or two.

### S3. State-changing GET endpoints + no CSRF story beyond SameSite — **Medium** — [DONE]

> **[DONE 2026-07-09]** Both fixes from the audit landed.
> **(1) GET → POST:** `/new/human/quick` and `/new/computer` are now POST
> (grouped under `/new` in `www.go`). The two home quick-game `<a href>` links
> became POST `<form>`s (`display:contents` so the submit button stays the grid
> item — layout unchanged), and the bot-rematch fallback in `lio-game.js`
> (`window.location.href = …`) became a `postNavigate()` helper that submits a
> transient POST form (query params preserved in the action, read server-side via
> `c.Query`). This is the load-bearing fix: with `SameSite=Lax`, a cross-site
> POST arrives **cookie-less**, so a forged room can't be created under a
> victim's identity (a cross-site *GET* navigation would have carried the cookie).
> **(2) Mutation guard:** new `middleware.MutationGuard()`, wired globally, is a
> stateless/token-free CSRF check on POST/PUT/PATCH/DELETE — prefers
> `Sec-Fetch-Site` (rejects `cross-site`), falls back to an `Origin` allowlist
> (the same list WS `okOrigin` uses; absent Origin allowed for non-browser
> clients). Safe methods (WS upgrade, all GETs) pass through.
> **Implications:** all legitimate flows are same-origin (`Sec-Fetch-Site:
> same-origin`) so nothing breaks; `/:id/join` and `/:id/cancel` POSTs are now
> also covered. This matters most once accounts exist. `<button>`+`.btn` already
> renders identically to the old `<a>`+`.btn` (createGameButton is precedent), so
> no visual change.

*Original finding:*

**Where:** `src/www/www.go:146-147` (`GET /new/human/quick`,
`GET /new/computer`), room POSTs at `:151-152`

Cookies are `SameSite=Lax` (deliberately, for the iOS WS bug — documented in
`src/user/middleware.go`). Lax **does** attach cookies on top-level GET
navigations, so any site can `<a href>` / redirect a victim to
`https://octad.gg/new/computer` and create rooms under their identity —
classic "GET with side effects" CSRF. The POST endpoints (`/new/game`,
`/:id/join`, `/:id/cancel`) are protected *only* by Lax cookie withholding;
there is no token or `Origin`/`Sec-Fetch-Site` check.

Impact today is low (anonymous identities, a junk room gets created), but it
becomes real the moment accounts exist, and it's also the room-spam vector in
S4.

**Fix (cheap, layered):**
1. Convert `/new/human/quick` and `/new/computer` to POST (the "same settings
   rematch" client nav in `lio-game.js` would submit a form or `fetch` POST +
   follow redirect instead of `location.href`).
2. Add a tiny middleware on mutating methods: reject when `Sec-Fetch-Site` is
   present and not `same-origin`/`none` (all evergreen browsers send it), or
   fall back to an `Origin` allowlist — same list `okOrigin` uses for WS.
   This costs no tokens/state and covers all POSTs at once.

### S4. No rate limiting anywhere — **Medium** — [DONE]

> **[DONE 2026-07-09]** Added `middleware.RoomCreateLimiter()` (Fiber's `limiter`,
> vendored) on the `/new/*` group — 20 room creations per client per minute,
> redirecting home when exceeded. Room creation is the expensive path (goroutines,
> a clock, engine CPU for bot games), so this is where the cap matters most.
> **Critical detail — the rate-limit key:** the app's only ingress is the
> Cloudflare tunnel over loopback, so Fiber's `c.IP()` sees `127.0.0.1` for
> *every* request — a useless key that would rate-limit all users as one. The
> `clientIP` KeyGenerator instead reads `CF-Connecting-IP` (Cloudflare's
> authenticated client IP, not client-spoofable at the edge), falling back to the
> first `X-Forwarded-For` hop, then `c.IP()` for local/dev.
> **Implications:** bounds room-spam per real client; generous enough that a human
> never hits it. `go.mod` unchanged (limiter is a subpackage of the already-required
> Fiber module; only `vendor/` grew). **Deliberately left for later** (noted, not
> done): a per-uid live-room cap in `room.Create` (survives IP rotation) and a
> broad global request ceiling — both higher-risk of false positives, not worth it
> until traffic data justifies them.

*Original finding:*

**Where:** whole `www` surface; confirmed nothing imports a limiter.

- Room creation (`/new/*`): each room spins goroutines, a clock, and for bot
  games engine work (`calcSearchLocked` budgets real CPU). A dumb loop can
  mint thousands of rooms and exhaust memory/CPU. Rooms do get cleaned up,
  but only on their own timers.
- `/home/demo` builds/serves demo games; `/home/activity` renders a fragment.
- WS connects: unbounded sockets per IP/uid.

Fly's old `hard_limit = 25` connections (`src/fly.toml`) incidentally throttled
this; the compose+cloudflared deployment has **no equivalent**, so the app is
now the only backstop.

**Fix:** fiber's `limiter` middleware with a modest per-IP budget on `/new/*`
(e.g. 10/min) and a saner global ceiling; optionally a per-uid live-room cap
in `room.Create` (defense that survives IP rotation). Cloudflare rate-limit
rules are a complementary edge layer.

### S5. WebSocket inbound frames have no size limit — **Medium** — [DONE]

> **[DONE 2026-07-09]** Added `c.SetReadLimit(maxInboundMessage)` (4096 bytes)
> in the WS read-loop setup in `src/www/ws/ws.go`, alongside a documented
> `maxInboundMessage` const. A frame over the limit makes `ReadMessage` return
> an error, which unwinds the read loop and tears the socket down cleanly.
> **Implications:** bounds per-socket memory and defuses a compressed-frame
> decompression bomb (permessage-deflate stays on). All legitimate client
> messages are tiny JSON, so 4KB is comfortably above the real ceiling; revisit
> only if a future protocol message grows large.

*Original finding:*

**Where:** `src/www/ws/ws.go` read loop; `channel/common.go` has deadlines but
no read limit.

`Conn.SetReadLimit` is never called, so a client can send arbitrarily large
frames; with permessage-deflate enabled (`EnableCompression: true`) a small
compressed frame can balloon on inflate (zip-bomb style memory pressure).
All legitimate client messages are tiny JSON (`{"t":"m", ...}`).

**Fix:** `c.SetReadLimit(4096)` (or even 1024) right where the pong handler is
installed. One line, eliminates the class.

### S6. Runtime container: full Go toolchain, runs as root, debug flags on — **Medium** — [DONE]

> **[FOLLOW-UP 2026-07-10] Non-root broke secret reading in prod.** The non-root
> user (uid 10001) surfaced a gotcha after deploy: `docker compose` (non-swarm)
> bind-mounts file secrets with their *host* permissions and ignores the
> secret's `uid`/`gid`/`mode`, so a root-owned/`0600` secret is unreadable by
> uid 10001 — `config.ReadSecret` fails, falls back to the unset `CRYPTO_KEY`
> env, and the app dies with `crypto/aes: invalid key size 0`. **Fix:** the
> deploy script (`deploy-compose.sh`) now `chmod o+r`s the host secret files
> (keeping `deploy/secrets/` `0700` for host protection), and the compose file
> sets `uid`/`gid`/`mode: 0440` on each secret (honored under `docker stack`,
> documents intent under compose). The key name and crypt params were unchanged —
> this was purely the runtime-user switch.

> **[DONE 2026-07-10]** Rewrote the Dockerfile final stage: `FROM
> golang:1.26.4-alpine3.24` → **`FROM scratch`** (revised from an initial
> `alpine:3.24` pass after weighing scratch vs distroless — see note). The binary
> is `CGO_ENABLED=0` (fully static), so the runtime image is *only* the binary
> plus the CA bundle copied from the build stage
> (`/etc/ssl/certs/ca-certificates.crt`, for outbound TLS to the object store).
> No shell, no package manager, no libc, no busybox — the smallest possible image
> and attack surface. Runs unprivileged via a bare numeric `USER 10001:10001`
> (no `/etc/passwd` needed — verified the app does no name-based user lookups,
> touches no `/tmp`, needs no `HOME`). Debug flags moved **out of the image**:
> `ENTRYPOINT` is bare `["/lio"]`, current prod verbosity preserved via
> `command: ["--debug", "room,dispatch,clock"]` in `deploy/docker-compose.yaml`.
>
> **scratch vs distroless (the decision):** size is effectively a tie — the
> ~20–40MB Go binary dominates and distroless/static adds only ~2MB; the real
> 15× win was dropping the golang toolchain image, which both options share.
> distroless bundles certs/passwd/tzdata/`/tmp`/nonroot-user, but this app was
> verified to need none of them, so scratch is strictly smaller **and** has zero
> external base dependency (nothing from gcr.io to pin/track) — matching the
> repo's hermetic ethos.
> **Healthcheck consequence (closes O3):** scratch has no `wget`, so the compose
> healthcheck can't shell out. Implemented the previously-stubbed `--health`
> (`cmd/lio/main.go` `executeHealthCheck`): a loopback GET to `/lio` (JSON status,
> no side effects / object-store dependency) that exits 0/1. Wired as both the
> Dockerfile `HEALTHCHECK` and the compose `test: ["CMD", "/lio", "--health"]`.
> Verified locally: exit 0 against a live server, exit 1 with a clear error when
> down.
> **Implications:** `src/fly.toml` (legacy; compose replaced it) has no command
> override, so a fly deploy would run without debug flags — acceptable, noted in
> case fly is revived. Log timestamps use UTC on scratch (no tzdata) — same as
> alpine-without-TZ, no regression; embed `time/tzdata` if local-TZ logs are ever
> wanted.

*Original finding:*

**Where:** `src/Dockerfile` final stage

The final image is `golang:1.26.4-alpine` with `git` installed — an entire
compiler toolchain shipped to prod for a static binary, enlarging both the
image (~250MB vs ~15MB) and the exploitation toolkit available to anyone who
lands in the container. It also runs as **root** (no `USER`), and the
entrypoint bakes in `--debug room,dispatch,clock` (verbose logging in prod,
minor info exposure in logs + I/O overhead).

**Fix:** final stage `FROM alpine:3.24` (or distroless/static +
`ca-certificates` copied from build), add a non-root `USER`, and move debug
flags out of the image (compose `command:` override for when you want them).

### S9. Home page bypassed ALL app middleware (no CSP, no identity cookie) — **High** — [DONE]

> **[DONE 2026-07-10] — discovered while verifying Tier 4.** `GET /` (the home
> page — the single most common entry point) was silently bypassing the entire
> app-level middleware chain: **no CSP or any S2 security header, no CORS, and —
> most seriously — no identity cookie minted.** Every other route (`/about`,
> `/news`, `/db`, `/api/*`, 404s) went through correctly; only the bare root `/`
> was affected. This had been latent since before this audit; the S2 work simply
> made it visible (the headers were missing on `/`).
>
> **Root cause:** the static-file middleware is a catch-all `Use`. For the bare
> root `/` — a *directory* request — fasthttp's fileserver writes a response that
> clobbers the headers and `Set-Cookie`s the upstream middleware had already set.
> For a normal missing file (`/about`) it 404s cleanly and passes through, so only
> `/` was hit. **Fix:** a one-line `Next: func(c) bool { return c.Path() == "/" }`
> on the static config (`middleware.go`) so it skips the root, which is never a
> static asset — the page handler serves it with the security middleware intact.
> **Verified** with a full route sweep: `/` and all pages now return CSP + minted
> cookies; assets, robots.txt, and the JSON API still serve 200. (I briefly also
> removed a no-op `r.Group("/")` while chasing this, but that wasn't the cause and
> was reverted to keep the fix surgical.)
> **Implications:** first-time visitors landing on `/` now get their anonymous
> identity immediately (previously deferred until their next navigation or a POST),
> and the home page is now covered by the clickjacking/CSP/referrer protections.

### S7. Version/uptime disclosure — **Low** — [DONE]

> **[DONE 2026-07-10]** Trimmed the `Server` header from
> `octad.gg <version>` to just `octad.gg` (`fiber.Config.ServerHeader` in
> `www.go`). The version is still available where it's actually useful (the `/lio`
> status JSON and the footer); it's just no longer broadcast on every response for
> casual fingerprinting. Verified: `Server: octad.gg`.

**Where:** `Server` header = `octad.gg v0.9.16+<rev>` (`www.go:46`);
`GET /lio` returns version + exact boot time to anyone.

Mostly harmless for an AGPL project whose version is public anyway; the boot
timestamp is a minor recon aid. Consider trimming the header to `octad.gg`
and keeping `/lio` as-is (it's the natural healthcheck target — see O2).

### S8. Fiber server timeouts unset — **Low** — [DONE]

> **[DONE 2026-07-10]** Added to `fiber.Config` (`www.go`): `ReadTimeout: 10s`
> (bounds how long a client may take to send a request — slow-loris hardening),
> `IdleTimeout: 65s` (keep-alive idle bound), and `BodyLimit: 64KiB` (down from the
> 4MiB default; the largest legitimate body is a tiny create-game form). No
> `WriteTimeout` — it would cut long responses, and the realtime path is a hijacked
> WebSocket anyway (it sets its own deadlines in ws.go, unaffected by these).
> **Implications:** the WS upgrade request reads its headers well within 10s, so
> ReadTimeout doesn't affect the socket.

*Original finding:*

**Where:** `fiber.New(fiber.Config{...})` in `www.go`

No `ReadTimeout`/`WriteTimeout`/`IdleTimeout` → slow-loris style connection
hoarding is possible against the app itself. Cloudflared ingress absorbs most
of this in prod (and the WS paths need long-lived conns regardless — set
timeouts only on the HTTP side via `ReadTimeout` which fasthttp applies to
header read). Cheap hardening: `ReadTimeout: 10s`, `IdleTimeout: 65s`.
Also consider dropping `BodyLimit` from the 4MB default to something like
64KB — the largest legitimate body is a small form.

---

## 2. Performance

### P1. Unhashed sub-resources are cached 1 year with no busting — **High (correctness-of-caching)** — [DONE]

> **[DONE 2026-07-09]** Split the static cache policy (`src/www/middleware/
> middleware.go`) using the static middleware's `ModifyResponse` hook. In prod,
> the base `MaxAge` dropped from 1 year to **1 hour** (`staticShortMaxAge`), so
> literal-URL assets (fonts, sounds, piece/board art, icons, `manifest.json`)
> now go stale in bounded time. `immutableIfHashed` then upgrades only
> **manifest-known content-hashed** URLs (e.g. `app.<hash>.css`, hashed
> JS/CSS/theme-CSS via `view.asset`) back to `public, max-age=31536000,
> immutable` — safe because their bytes can't change under a fixed URL. Dev is
> unchanged (MaxAge 0, no header, hook no-ops).
> **Implications:** changing a font/sound/piece SVG now propagates within an
> hour instead of never; hashed assets keep their optimal permanent+immutable
> caching. This chose audit **option 1** (policy split); option 2 (rewriting
> `url(...)` references through the manifest) remains available if asset churn
> ever justifies making *everything* immutable. Note: embedded-FS files have a
> zero modtime, so `If-Modified-Since` revalidation may not 304 — the 1h window
> is the real freshness bound. Left the old 1yr behavior gone for literal assets.

*Original finding:*

**Where:** `src/www/middleware/middleware.go:54-61` (`MaxAge = 1y` in prod for
*all* static files) vs. the asset manifest (`src/assets/assets.go`) which only
rewrites URLs referenced through `view.asset(...)`.

Everything referenced by a **literal** URL bypasses the content-hash scheme
but still gets `max-age=31536000`:

- fonts: `url("/res/fonts/inter-var.woff2")` etc. inside `view/app.css`
- piece art: `url('/res/img/alpha/wP.svg')` etc. inside every piece/board
  theme CSS
- sounds: `"/res/sfx/*.ogg"` in `lio.js`
- icons/manifest: `/res/ico/*`, `/manifest.json` in `view/layout.templ`

Change any of these and returning visitors keep the stale copy for **a year**
(no revalidation — the old "hash busts the cache" guarantee only holds for
top-level assets). This is a latent footgun, exactly the class the assets
package was built to kill.

**Fix options (pick one):**
1. **Split the cache policy** (small, safe): in `strictFs`/static config,
   serve manifest-known hashed paths with `max-age=1y, immutable` and
   everything else with something short (`max-age=3600` or
   `no-cache` + ETag). Requires a custom header hook since fiber's `static`
   sets one MaxAge — a tiny wrapper middleware that rewrites `Cache-Control`
   on the response when the request path wasn't in the manifest.
2. **Hash-rewrite CSS/JS references at build** (complete, more work): a pass
   in `assets.Build` that rewrites `url(...)` in CSS using the manifest
   (two-phase: hash leaf assets first, then CSS). JS sound paths could use a
   manifest injected as a small JSON global. This makes *everything* immutable.

Option 1 now, option 2 if/when asset churn justifies it.

### P2. Howler loaded from cdnjs — third-party origin on the game path — **Medium** — [DONE]

> **[DONE 2026-07-09]** Self-hosted howler 2.2.3. Downloaded the exact cdnjs
> build (verified byte-identical against the old SRI hash) to
> `src/cmd/lio/static/howler.min.js` (committed, following the `htmx.min.js`
> precedent for pinned third-party minified libs). `scriptsBase` now loads it via
> `asset("howler.min.js")` — content-hashed, same-origin — with the cdnjs URL,
> SRI, and `crossorigin` attrs removed. No Dockerfile/build-assets.sh change
> needed: `COPY . .` embeds it and the esbuild step only re-minifies the
> hand-authored `lio-*.js`. The CSP's cdnjs allowance (S2) was dropped, making
> `script-src` a pure `'self'`.
> **Implications:** removes the last third-party origin — no extra DNS/TLS
> handshake on the game path, no cdnjs availability/privacy dependency, and a
> tighter CSP. howler is now content-hashed (immutable 1yr cache) instead of
> cdnjs-cached.
>
> **Preload-on-first-visit (your question): YES — implemented via `rel=prefetch`,
> not `preload`.** Added a `soundPrefetch()` templ rendered in the shared
> `<head>` (`layout.templ`), so **every** page — including the first one a
> visitor lands on — warms howler.js and all five sfx (`move/capture/check/
> confirmation/end.ogg`) into the browser cache. By the time the visitor starts a
> game (a full navigation, since play isn't an SPA transition), those bytes are
> served from cache and playback is immediate.
>
> Why `prefetch` and not `preload`: `preload` is high-priority and meant for
> the *current* page; a browser warns ("resource preloaded but not used within a
> few seconds") on the home/about pages that never play sound, and it would
> compete with those pages' own critical resources. `prefetch` is the correct
> hint for a *future* navigation — low priority, fetched during idle, cached for
> the next page, no warning. One caveat worth stating plainly: this guarantees
> the **bytes** are ready, but it cannot bypass the browser **autoplay policy** —
> audio still can't play until the first user gesture, at which point howler
> unlocks the audio context. So "always available" = zero-latency once the user
> interacts, which is the real-world goal. The sfx are prefetched by literal URL
> to match howler's own fetches; howler.js by its hashed `asset()` URL.

*Original finding:*

**Where:** `src/view/scripts.templ:6`

The only external resource on the site. Costs a DNS + TCP + TLS handshake on
the room page's critical path, adds an availability dependency (cdnjs outage =
no sounds, blocked `onload` ordering), leaks player IPs to Cloudflare cdnjs,
and forces the CSP in S2 to allowlist the CDN. SRI is already present (good),
version is pinned (good).

**Fix:** vendor `howler.min.js` (2.2.3, ~10KB gz) into `static/` like
`htmx.min.js`, serve it via `asset(...)`, and add it to the Dockerfile esbuild
list is *not* needed (already minified). Drops the last third-party origin —
then CSP can be `script-src 'self'` (+ inline hashes).

### P3. `htmx.min.js` is render-blocking in `<head>` — **Medium** — [DONE]

> **[DONE 2026-07-09]** Added `defer` to the htmx `<script>` in
> `view/layout.templ` (and regenerated `layout_templ.go`). **Implications:**
> htmx no longer blocks first paint; it self-initializes on `DOMContentLoaded`
> so behavior is unchanged. `defer` preserves execution order, and the inline
> no-flash theme script above it stays blocking (as required). Body-end page
> scripts were left as-is (already effectively deferred by position).

*Original finding:*

**Where:** `src/view/layout.templ:90`

52KB (~20KB gz) synchronous script in `<head>` blocks first paint on every
page. htmx only needs to run after DOM parse; it self-initializes on
`DOMContentLoaded`.

**Fix:** add `defer`. One attribute. (The theme no-flash `<script>` must stay
inline/blocking — that's its job. The body-end page scripts are already
effectively deferred by position; they can also gain `defer` for parse-time
wins but ordering matters: `octadground.js` before `lio-*.js` — `defer`
preserves document order, so it's safe.)

### P4. Hashed assets lack `immutable`; favicon middleware caching — **Low**

**Where:** `middleware.go` static config; favicon middleware.

`max-age=1y` without `immutable` still triggers revalidation storms on
hard-reload; adding `immutable` for manifest-known paths (falls out of the P1
fix). Fiber's favicon middleware serves `/favicon.ico` with its own default
`max-age` (24h in v3) — fine, just noting it's a separate policy.

### P5. No font preload → FOUT on first visit — **Low** — [DONE]

> **[DONE 2026-07-10]** Added two `<link rel="preload" as="font">` hints in the
> shared head (`layout.templ`): **Inter** (`inter-var.woff2`, body text
> everywhere) and **Poppins 700** (`poppins-700.woff2`, the brand + card
> headings — verified 700 is the above-fold display weight). Literal URLs (to
> match the `@font-face` refs, which aren't content-hashed) with the required
> `crossorigin` (so the preload matches the CORS-mode font fetch instead of
> double-downloading). JetBrains Mono and Poppins 600 are left to load on demand.
> **Implications:** first paint no longer waits on app.css parsing to discover the
> two dominant fonts, killing the common-case FOUT. Verified both links render.

*Original finding:*

**Where:** `view/layout.templ` head; `view/app.css` `@font-face` (swap)

`inter-var.woff2` is discovered only after `app.css` downloads and parses, so
first render swaps fonts visibly. `<link rel="preload" as="font"
type="font/woff2" crossorigin href={ asset("res/fonts/inter-var.woff2") }>`
for Inter (the body font) removes the common-case FOUT. Don't preload all
four — just Inter, maybe Poppins-600 (headings). *Note: pairs with P1 —
preloading the unhashed URL while CSS references the same unhashed URL is
consistent today; if P1 option 2 lands, both sides use the manifest.*

### P6. Home page polls `/home/activity` every 5s per open tab — **Low** — [DONE]

> **[DONE 2026-07-10]** Paused the poll while the tab is backgrounded — but **not**
> via the audit's suggested `hx-trigger="every 5s [expr]"` filter. That approach is
> incompatible with our own CSP: htmx compiles a trigger `[filter]` with
> `new Function` (gated by `allowEval`, emitting `htmx:evalDisallowedError` when
> blocked), and S2's CSP has no `'unsafe-eval'` — so the filter would be silently
> dropped and polling would continue. Instead added a CSP-safe `htmx:beforeRequest`
> guard (in `lio-tv.js`, a home-only script) that cancels the request when
> `document.hidden` and the element is `#home-activity`. htmx keeps ticking and
> reschedules, so polling resumes on tab focus; only unattended polls fire while
> hidden (a user can't click a hidden tab), so cancelling on hidden is safe. The
> `every 5s` trigger is unchanged.
> **Implications:** a backgrounded home tab makes zero `/home/activity` requests
> (browsers also throttle the timer, so this closes the remaining gap). Placed in
> a JS file (not inline) to avoid re-registering on each 5s outerHTML swap and to
> not add CSP-tightening debt.

*Original finding:*

**Where:** `view/home.templ:20-21` (`hx-trigger="every 5s"`)

Each poll runs the full middleware stack + fragment render, per visitor,
forever — including backgrounded tabs. htmx has no built-in visibility pause,
but `hx-trigger="every 5s [document.visibilityState === 'visible']"` (event
filter) is a one-line fix that stops hidden-tab traffic. Longer term this
belongs on the existing WS/TV push infrastructure, but the filter gets 80% of
the win free.

### P7. Eleven theme stylesheets as separate requests — **Low** — [DONE]

> **[DONE 2026-07-10]** Concatenated the 8 board + 3 piece theme stylesheets into
> a single generated `themes.css` at build time (11 requests → 1). `themeStyles()`
> (`view/scripts.templ`) now emits one `<link href={asset("themes.css")}>`. The
> per-theme source files under `res/themes/**/*.css` stay committed (still edited
> individually); the bundle is a `cat` of them in both `src/Dockerfile` (deploy)
> and `bin/build-assets.sh` (local dev), gitignored like `app.css`. Chose
> build-time concat over bundling into `app.css` — the latter risks Tailwind/
> Lightning CSS rewriting the `url()` piece-art paths and would ship theme CSS on
> non-board pages. **Verified** against a live server: the home page carries one
> content-hashed `themes.css` (200, 24KB, all 160 board + 36 piece rules), zero
> individual theme links, and piece art still resolves; theme switching is
> unaffected (all scoped `[data-board]`/`[data-piece]` rules are present in the
> bundle).
> **Implications:** the individual source files remain embedded-but-unreferenced
> (~24KB, negligible in a multi-MB binary); a dev editing a theme file must re-run
> `bin/build-assets.sh` to regenerate `themes.css` (same flow as `app.css`).

*Original finding:*

**Where:** `view/scripts.templ` `themeStyles()`

8 board + 3 piece CSS files on every board-bearing page. Each is tiny and
HTTP/2 multiplexing (via Cloudflare) makes the per-request cost small; the
design intentionally trades this for instant theme switching. Could be
concatenated into one `themes.css` at image build if request count ever shows
up in traces.

### P8. Compression is app-side gzip LevelBestSpeed — **Info**

**Where:** `middleware.go:30`

Fine as-is: fiber negotiates gzip/brotli/zstd per Accept-Encoding, and
Cloudflare re-compresses at the edge for its default-cached extensions
(js/css/woff2 are edge-cached by default — which, note, *also* means the P1
fix needs a CF cache purge or respects-origin-headers check on deploy days).
Precompressing static assets at image build would shave server CPU but is not
worth the pipeline complexity today.

---

## 3. Operational hygiene

### O1. `robots.txt` / `sitemap.xml` missing — **Low** — [DONE]

> **[DONE 2026-07-10]** Added `static/robots.txt` (allow all, disallow the
> content-less `/new/` POST endpoints and `/api/`, with a `Sitemap:` pointer) and
> a minimal `static/sitemap.xml` listing the stable public pages (`/`, `/about*`,
> `/news`, `/db`; ephemeral game rooms omitted). Both are embedded like
> `manifest.json` and served at root — no Dockerfile change. **Verified** both
> return 200 with the correct content types. Crawler probes for `/robots.txt` now
> get a real file instead of falling through to a full 404 render.

*Original finding:*

Unknown top-level paths (e.g. `/robots.txt`) fall through the static
middleware to the `/:id` room handler → a full templ 404 render for every
crawler probe. Add a real `static/robots.txt` (and optionally a sitemap for
`/`, `/about*`, `/news`, `/db`); it also slightly reduces junk render load.

### O2. Compose healthcheck mints an identity every 15s — **Low** — [DONE]

> **[DONE 2026-07-10]** Resolved as a side effect of the S6/O3 work: the
> healthcheck no longer hits `/` with `wget`. It now runs `/lio --health`, whose
> internal probe targets `GET /lio` — the status endpoint that mints no identity
> and doesn't render the home page. No more phantom users in the logs per probe.

*Original finding:*

**Where:** `deploy/docker-compose.yaml` healthcheck hits `/` with no cookies.

Every probe runs the anonymous-context mint (AES encrypt + cookie set) and
renders the home page, polluting request logs with phantom users. `GET /lio`
is the purpose-built status endpoint — point the healthcheck there (it also
sidesteps the compression/logger/static stack entirely, since it's registered
on the root router).

### O3. `--health` flag is a stub — **Low** — [DONE]

> **[DONE 2026-07-10]** Implemented `executeHealthCheck` in `cmd/lio/main.go`
> (previously a commented-out stub): a loopback `GET http://127.0.0.1:$PORT/lio`
> with a 3s timeout, exiting 0 on 200 and non-zero otherwise, never starting the
> server or its subsystems. Forced by the move to a scratch runtime image (S6),
> which has no `wget` for the compose healthcheck. Verified locally (exit 0 live,
> exit 1 down). Wired as both the Dockerfile `HEALTHCHECK` and the compose test.

*Original finding:*

The compose file's comment notes `/lio --health` is a no-op. Either implement
it (hit `http://localhost:$PORT/lio` and exit non-zero on failure) or delete
the flag to avoid the trap. O2's fix makes this non-urgent.

---

## 4. Things checked and found healthy

Recording these so the next audit doesn't re-tread them:

- **WS origin check** (`okOrigin`): exact-match against the allowlist, near-miss
  substring bug already fixed, absent-Origin policy documented and reasonable.
- **CORS**: prod locked to `https://octad.gg`, no wildcard, no credentials
  exposure beyond default.
- **Cookie flags**: `Secure` + `HttpOnly` on the enclave cookie, `SameSite=Lax`
  is a documented, deliberate iOS-WS tradeoff; `uid` being JS-readable is
  intentional and non-secret.
- **Cache-busting architecture** (`assets` package): content-hashed, stable
  across instances, hashed-URL→real-file mapping is strict; dev serves
  uncached. (P1 is about its *blind spot*, not the mechanism.)
- **Path traversal**: static middleware passes cleaned slash-relative paths;
  `strictFs` does no path math of its own; embedded FS in prod.
- **WS liveness/backpressure**: read deadlines + pong handler, single writer
  goroutine with write deadlines, per-connection IDs so stale teardown can't
  evict live sockets.
- **Spectator privilege**: decided at connect from seat membership, spectator
  frames dropped in game handlers, cancel requires creator + token.
- **Panic recovery** on both HTTP (`recover.New()`) and per-WS-handler.
- **SRI + pinned version** on the one external script.
- **Secrets**: file-mounted via compose secrets, not env vars; gitignored.
- **htmx 2.0.4**: current major, no known CVEs as of audit date.

---

## 5. Proposed prioritization (to discuss)

| Tier | Items | Rationale |
|------|-------|-----------|
| **1 — do first** ✅ **DONE** | S1 (AEAD cookie), S5 (WS read limit), P3 (defer htmx) | S1 is the only real vulnerability; S5 and P3 are one-liners. |
| **2 — same week** ✅ **DONE** | S2 (headers + CSP), P1 (cache split), P2 (self-host howler + sound prefetch) | Headers + caching are the core of the audit's ask; P2 unblocks strict CSP. |
| **3 — soon** ✅ **DONE** | S3 (POST + Sec-Fetch-Site), S4 (rate limits), S6 (runtime image) | Abuse-resistance; matters more as traffic grows / before accounts. |
| **4 — opportunistic** ✅ **DONE** | P5, P6, S7, S8, O1, O2, O3 | All done. Verifying these surfaced **S9** — the home page bypassed all app middleware (no CSP, no identity cookie); fixed. |
| **Deliberately skipped** | ~~P7~~ ✅, P8 | P7 now done (theme CSS bundled 11→1). P8 (compression) costs still justified. |

Sequencing notes:
- S1 logs out all existing anonymous sessions (cookie format change). Harmless
  today, but do it *before* accounts ever exist, and ideally not mid-tournament.
- S2's CSP should land after P2 (self-hosted howler) to start from
  `script-src 'self' 'unsafe-inline'` rather than allowlisting cdnjs.
- P1 and P4 are the same change; P5 depends lightly on P1's decision.

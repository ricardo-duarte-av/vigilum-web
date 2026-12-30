# Vigilum — design

Vigilum is a self-hosted RSS reader. `vigilum-web` is a single Go binary that
serves the web UI, exposes the REST API used by the Android app, fetches feeds,
sends push notifications and email, and runs the Matrix bot.

Status: draft, updated 2026-12-28.

## 1. Goals and non-goals

Goals

- Web UI is the entry point: registration (toggleable), local login, OIDC SSO.
- Feed reading in **list** and **card** layouts, with read/unread and starred
  state per user.
- REST API for `vigilum-android`.
- Push per user: FCM and UnifiedPush.
- Email for maintenance (verification, password reset) and admin alerts.
- Postgres and SQLite, chosen in config.
- Matrix bot (last milestone): posts a user's new items into a room.

Non-goals for now

- Email digests for users.
- Google Reader / Fever compatible APIs (possible later).
- Matrix appservice mode (start with a plain bot account; revisit if needed).

## 2. Architecture

```
                 ┌──────────────────────── vigilum-web ─────────────────────────┐
 browser ──────► │ web (server-rendered pages, htmx)  ─┐                         │
 android ──────► │ api (/api/v1, OAuth tokens)        ─┼─► service ─► store ─────┼─► Postgres / SQLite
                 │                                     │      ▲                   │
                 │ fetcher (scheduler + workers) ──────┘      │                   │
                 │        │ new items                         │                   │
                 │        ▼                                   │                   │
                 │ notify (per-user events, debounced) ───────┘                   │
                 │   ├─ fcm          ─────────────────────────────────────────────┼─► Firebase
                 │   ├─ unifiedpush  ─────────────────────────────────────────────┼─► UP distributor
                 │   ├─ email (admin alerts) ─────────────────────────────────────┼─► SMTP
                 │   └─ matrix bot (later) ───────────────────────────────────────┼─► homeserver
                 └────────────────────────────────────────────────────────────────┘
```

The `web` and `api` packages are thin layers over a shared `service` layer, so
both front doors have the same behaviour and checks.

### Repository layout

```
cmd/vigilum/          main: serve, migrate, admin subcommands
internal/config/      YAML config + env overrides
internal/store/       database access, migrations (Postgres + SQLite)
internal/service/     business logic used by web, api and matrix
internal/fetcher/     scheduler, HTTP fetch, parse, dedupe
internal/live/        in-memory hub telling open pages that something changed
internal/sanitize/    HTML cleaning for feed content
internal/auth/        passwords, sessions, OIDC client, OAuth server for Android
internal/web/         page handlers, templ templates, static assets (embedded)
internal/api/         /api/v1 handlers
internal/notify/      event fan-out, fcm, unifiedpush, email
internal/matrix/      Matrix bot (milestone 9)
docs/
```

## 3. Technology choices

| Concern | Choice | Notes |
|---|---|---|
| HTTP routing | `net/http` ServeMux (method + path patterns) | No framework needed. |
| Pages | `templ` + `htmx` | Type-checked templates, partial updates without a JS app. Assets embedded with `embed`. |
| Database | `go.mau.fi/util/dbutil` over `database/sql` | Same helper the Matrix crypto store uses, so one DB and one migration system for everything. Postgres via `pgx`; SQLite driver chosen at scaffolding (prefer pure Go if dbutil allows). |
| Logging | `zerolog` | Matches mautrix. |
| Feed parsing | `github.com/mmcdole/gofeed` | RSS, Atom, JSON Feed. |
| HTML cleaning | `bluemonday` with a custom policy | See §6. |
| Passwords | argon2id | |
| OIDC client | `coreos/go-oidc` + `x/oauth2` | Tested against Authentik. |
| Email | `wneessen/go-mail` | SMTP. |
| FCM | FCM HTTP v1 API with a service account | Server needs the service-account JSON of the **same Firebase project** as the Android app. |
| UnifiedPush | HTTP POST to the device's endpoint, Web Push encryption (RFC 8291) | |
| Matrix | `maunium.net/go/mautrix` + `cryptohelper` | E2EE, plain bot account first. |

## 4. Data model (first cut)

Items are stored **once per feed**; each subscriber gets a thin per-user row
holding their state.

- `users` — id, email, display name, password hash (nullable for SSO-only),
  is_admin, email_verified, created_at, disabled.
- `user_identities` — user_id, issuer, subject (OIDC links).
- `sessions` — web sessions (id hash, user_id, expires_at, user agent).
- `oauth_clients` — registered first-party clients (the Android app).
- `oauth_tokens` — access/refresh token hashes, client, user, expiry, rotation
  chain.
- `feeds` — url, site url, title, etag, last_modified, next_fetch_at,
  error_count, last_error, fetch interval.
- `items` — feed_id, guid, url, title, author, content (sanitized), summary,
  image url, enclosures, published_at, fetched_at, content hash.
- `folders` — user_id, name, position.
- `subscriptions` — user_id, feed_id, folder_id, custom title, push_enabled,
  created_at.
- `entries` — user_id, item_id, read_at, starred_at. Created for each
  subscriber when an item is stored ("fan-out on write"), which keeps unread
  counts and listing queries simple.
- `push_devices` — user_id, kind (`fcm` | `unifiedpush`), token or endpoint,
  keys (UnifiedPush), last_seen.
- `email_tokens` — verification / password reset, hashed, expiring.
- `matrix_link_codes` — one-time codes for linking a Matrix account (hashed,
  10 minutes, single use).
- `matrix_links` — Matrix user ↔ Vigilum user (several Matrix IDs per user).
- `matrix_rooms` — rooms that get a user's articles, with their owner (the
  linked Matrix ID that set them up) and settings. Unlinking a Matrix ID drops
  its rooms.
- `matrix_posts` — which item each posted article message is about (for
  reactions and buttons), its content (to edit it) and the read/starred
  state it shows; dropped with its room.
- `matrix_room_feeds`, `matrix_room_folders` — the feeds and folders a room
  is limited to (none: everything); `matrix_mutes` — feeds a room never
  gets. Room settings (`digest_over`, `quiet`, `reactions`, `paused`) are
  columns of `matrix_rooms`.
- `settings` — instance settings editable by admins (registration mode, …).

## 5. Fetching

- Scheduler picks feeds where `next_fetch_at <= now`, hands them to a bounded
  worker pool. Each feed is fetched once however many users follow it.
- Polite behaviour:
  - `If-None-Match` / `If-Modified-Since` from stored ETag / Last-Modified.
  - Honest `User-Agent: Vigilum/<version> (+https://<instance>)`.
  - Default interval 30 min; respect `Retry-After` on 429/503; exponential
    backoff on errors up to 24 h; per-host concurrency limit of 1–2.
  - Timeouts and a response size cap.
- Dedupe by GUID, then URL, then content hash.
- Feed discovery: if the user gives a web page, look for
  `<link rel="alternate">` feeds.
- Relative URLs in content are resolved against the item/feed URL.
- Requests to private, loopback, link-local and CGNAT addresses are refused
  after DNS resolution (covers redirects and DNS rebinding), unless
  `fetcher.allow_private` is set.
- The sample feed (`fetcher.sample_feed`, package `internal/sample`) is
  served by the server itself, with generated images and audio. Requests
  for it from the fetcher and image proxy are answered in-process by the
  guarded client (`safehttp.ServeLocally`), so it needs no network and
  no `allow_private`; any other address still goes through the checks.
- A new feed is fetched right away for its first subscriber; others get the
  latest 50 existing items as unread. Unsubscribing keeps starred entries.
- WebSub can be added later.

## 6. HTML sanitizing

Feed content is untrusted. Policy based on bluemonday's UGC policy, extended:

- Allowed: text formatting, links (forced `rel="noopener noreferrer nofollow"`,
  `target="_blank"`), lists, tables, code, blockquote, `figure`/`figcaption`,
  `img` (with `srcset`), `picture`/`source`, `video`, `audio`, `track`.
- `iframe` only from an allow-list (YouTube nocookie, Vimeo, PeerTube instances
  configurable), with `sandbox` set.
- No scripts, styles, event handlers, forms, or `javascript:` URLs.
- Images get `loading="lazy"`.
- Later: optional image proxy (privacy, mixed content).

The web pages also send a strict `Content-Security-Policy`. Reader and
article pages relax it only for `frame-src` (the embed allow-list); images
and media stay `'self'` because they go through the proxy, and scripts stay
same-origin (htmx 2 is vendored and served by Vigilum).

**Media proxy.** Audio and video (`<audio>`/`<video>` sources in content
and audio/video enclosures) are served from `/media/<sig>/<url>`: signed
like images (a different key context, so one cannot stand for the other),
streamed without caching, Range and conditional headers passed both ways
so players can seek, and only for audio, video or generic binary types.
The API gives enclosures as the proxied `url` plus `original_url`.

**Layouts.** The reader shows a list, cards, or a gallery (images at their
own proportions in columns). Each subscription can preset its layout,
separately for the web (`view_web`) and the apps (`view_app`); empty
follows the reader's last choice. On the web, picking a layout in a feed
that has one applies to that visit only.

### Image proxy

- `/img/<sig>/<base64url(url)>?w=<width>`; `sig` is a truncated HMAC-SHA256
  of the URL with a key generated on first start and kept in `settings`.
  No session is needed, so the Android app and notification images can use
  the same URLs (with FCM, the app loads them from Vigilum, never from the
  publishing site).
- Stored items keep the original URLs; rewriting happens when rendering
  (templates and article HTML), so the key or proxy can change freely.
- Fetches use the same private-address-blocking client as the fetcher,
  20 MB and 40 Mpx limits, failures remembered for an hour.
- Thumbnail widths: 64, 160, 320, 640, 960, 1280. JPEG/PNG/GIF/WebP are
  resized (JPEG output, PNG when transparent); SVG/AVIF/ICO are passed
  through. Every response carries a sandboxing CSP and `nosniff`.
- Disk cache keyed by URL hash; files unused for `images.cache_days`
  are removed hourly.
- Prefetching: when the fetcher stores new or changed items it queues
  their lead image (320/640/1280 px), up to 5 article images and the site
  icon (64/160 px). Two background workers, a bounded queue (full: skip,
  fetched on first view instead), failures remembered for an hour. This
  also means push notifications can carry an image the app loads from
  Vigilum immediately.

### Site icons

After a fetch (including 304), at most weekly per feed: the site's page is
read for `<link rel="…icon">` (apple-touch-icon, then larger raster, SVG
last for Android), then `/favicon.ico`, then the feed's own image.

## 7. Authentication

### Web

- **First run:** until an enabled local admin exists, every page redirects to
  `/setup`. Setup needs a token from the server log (or
  `VIGILUM_SETUP_TOKEN`), so a public, freshly deployed server cannot be
  claimed by a stranger.
- **Local admin invariant:** the server always keeps at least one enabled
  admin with a password. Demoting, disabling or deleting the last one is
  refused (checked in a transaction; rows locked on Postgres). Any other
  account, including SSO-only ones, can be made admin.
- Local accounts (email + password, argon2id) and OIDC (generic; Authentik
  for testing, PKCE + state + nonce).
- SSO sign-in with a verified email matching an existing local account links
  them only after that account's password is entered. Users can link, unlink
  (not their only sign-in method) and set a password from their account page.
- Registration mode: `open`, `invite` (single-use invite links, optionally
  bound to an email), `closed`. Config sets the default; an admin's choice in
  the UI is stored in the database and wins. SSO creates accounts on first
  sign-in unless `oidc.auto_register` is false, then it follows the mode.
- Email (when SMTP is configured): verification of new accounts, password
  reset (1 h links), alert to `admin.email` on new accounts. Without SMTP,
  accounts are active at once and admins can set a temporary password.
- Server-side sessions (30 days), `HttpOnly; SameSite=Lax` cookie, `Secure`
  when the public URL is https. Changing or resetting a password ends other
  sessions.
- CSRF: Go's `http.CrossOriginProtection` (Fetch metadata / Origin checks)
  instead of form tokens. Strict CSP without inline scripts.
- Rate limits (in memory, per IP and per email): 10 failed sign-ins / setup /
  link attempts per 15 min; 5 email-sending requests per hour.

### Android

The app is a public OAuth 2.0 client using **authorization code + PKCE**:

1. App asks for the server domain and reads `GET /.well-known/vigilum`.
2. App opens `/oauth/authorize` in a Custom Tab. The user signs in with the
   normal web login (password or SSO).
3. Redirect to `pt.aguiarvieira.vigilum:/oauth/callback` (or an App Link) with a
   code; app calls `POST /oauth/token`.
4. Server issues opaque tokens: access (1 h) and refresh (rotating, revoked on
   reuse).

This works the same for password and SSO users, and the app never sees a
password.

### Matrix (milestone 9)

`!login` in a direct chat with the bot → bot replies with a one-time link
`https://<instance>/link/matrix?code=…` (10 minutes, single use) → user signs
in on the web and confirms "link @user:server to this account" → the Matrix ID
is linked, the chat becomes their RSS room and the bot confirms there. No
credentials are ever sent in Matrix.

Links are only handed out in a room with just the user and the bot: in a
shared room, someone else could open the link first and tie the user's
Matrix ID to their own Vigilum account. Once linked, `!login` in any room
makes it an RSS room (with a warning when others are in it); `!logout`
unlinks the Matrix ID and drops its rooms.

## 8. REST API (v1)

The spec is [internal/web/openapi.yaml](../internal/web/openapi.yaml), served at
`/api/v1/openapi.yaml`; a test checks that every path in it is routed.

```
GET    /.well-known/vigilum            server info: version, OAuth endpoints,
                                       registration mode, push providers
GET    /oauth/authorize                consent page (web session; login first)
POST   /oauth/token                    authorization_code (PKCE S256) | refresh_token
POST   /oauth/revoke                   RFC 7009; signs the app out

GET    /api/v1/me
GET    /api/v1/counts                  unread/starred, per feed and folder
GET    /api/v1/folders                 POST, PATCH /{id}, DELETE /{id}
GET    /api/v1/subscriptions           POST (url, with discovery), PATCH /{id}, DELETE /{id},
                                       POST /{id}/refresh
GET    /api/v1/entries                 ?status=unread|all &starred &feed_id &folder_id
                                       &before=<next> &limit (keyset pages, no content)
GET    /api/v1/entries/{id}            with content; does not mark read
PATCH  /api/v1/entries                 bulk: ids + read and/or starred
POST   /api/v1/entries/mark-all-read   feed_id | folder_id | starred, up_to
GET    /api/v1/sync?cursor=&limit=&content=
GET    /api/v1/opml                    export; POST imports
PUT    /api/v1/push                    register this app's FCM token / UP endpoint + keys
DELETE /api/v1/push
POST   /api/v1/push/test
```

- Bearer tokens are opaque; only SHA-256 hashes are stored. Access 1 h,
  refresh 90 days, rotated on each use; presenting a used refresh token
  deletes the whole grant (the app must sign in again). One grant per app
  installation, listed on the account page under *Connected apps*, where it
  can be signed out. Password resets, disabling a user and an admin password
  reset sign out all apps.
- Errors: `{"error": "<code>", "message": "…"}` with a matching status.
- Times are Unix ms. Image fields and `src` in content are proxy paths
  (`/img/…`); `?w=` picks a thumbnail width.
- Entry lists, single entries and sync are gzip-compressed when the client
  accepts it.

### Sync

Every change bumps an `updated_at` (entries per user, subscriptions,
folders, feed metadata); deletions of folders and subscriptions are logged in
`deletions` for 90 days. The cursor holds a position (`updated_at`, id) and
is opaque to the app.

- No cursor, a bad one, or one older than the deletion log: **full** sync —
  all folders and subscriptions, and entries that are unread, starred or from
  the last 14 days. The app replaces its cache.
- Otherwise: everything changed after the position, oldest first, in pages
  (`more`). The app upserts, and removes deleted ids; a deleted subscription
  also removes its unstarred entries.
- When caught up, the cursor is set 30 s in the past, so writes still in
  flight are not missed; changes may therefore repeat and are idempotent.

## 9. Notifications

### Push modes

FCM only works when the server holds the service account of the **same
Firebase project** as the app. The official release app uses the project tied
to `vigilum.aguiarvieira.pt`, so other self-hosted servers cannot push to it
through FCM. The app therefore supports three modes, chosen per account:

| Mode | When | How |
|---|---|---|
| `fcm` | Server advertises FCM with the app's Firebase project id | Server sends an FCM data message. |
| `unifiedpush` | A UnifiedPush distributor is installed and the user picks it | Server POSTs to the device's endpoint (RFC 8030, VAPID). |
| `polling` | Neither of the above, or the user prefers it | App syncs with WorkManager periodic work (15 min minimum on Android; user picks 15 min / 30 min / 1 h / 6 h / off). |

`GET /.well-known/vigilum` advertises what the server supports:
`"push": {"fcm": {"project_id": "…"}, "unifiedpush": {"vapid_public_key": "…"}, "polling": {"min_interval_seconds": 900}}`.
The app compares the FCM project id with its own and falls back
automatically. The de-Googled APK has no FCM and offers only `unifiedpush`
and `polling`.

### Payload

The app registers with `PUT /api/v1/push`: its FCM token or UnifiedPush
endpoint, plus a P-256 public key and a 16-byte auth secret it generated.
**Every payload is encrypted to those keys** (RFC 8291, aes128gcm), for FCM
too, so Google and UnifiedPush distributors see only ciphertext. UnifiedPush
gets the encrypted body as is; FCM gets a data message
`{"v": "1", "p": "<base64url of the encrypted body>"}`.

Decrypted, the payload is enough to show a notification without an API call
(saves battery):

```json
{"type": "entries", "total": 5, "entries": [
  {"id": 123, "feed_id": 4, "feed": "Ars Technica", "title": "…",
   "url": "https://arstechnica.com/…", "image": "/img/<sig>/<url>?w=640",
   "icon": "/img/<sig>/<url>?w=160", "published": 1798460000000}]}
```

- At most 3 entries (newest first), titles cut at 200 characters, total
  under ~2.8 KB (FCM's limit is 4 KB); if needed URLs are dropped first,
  then entries.
- `image`/`icon` are **paths on the Vigilum server**, only set when the
  thumbnail is already cached (it was downloaded when the article was
  fetched), so the app downloads one small image from its own server. The
  signature covers the image URL, not the width: the app may change `w`.
- `url` is the article on its site; the app opens it only when the user taps
  through. The app never contacts the sites otherwise.
- `{"type": "dismiss", "ids": [12, 34]}`: those articles were read
  elsewhere; the app removes their notifications if still shown (and
  syncs). Sent at normal urgency, up to 200 IDs a payload.
- Other types: `{"type": "sync"}` (sync when convenient), `{"type": "test"}`.

### Delivery

- New items found on a feed's later fetches (not the backlog of its first
  fetch) are notified to subscribers with `push` on, for entries still
  unread.
- Events are batched per user for 5 s, so feeds fetched together send one
  push.
- The articles a push showed (`push_sent`, kept 7 days) are remembered.
  Whenever the user reads articles (web, apps, Matrix, mark all read), 5 s
  later the ones of those that are now read get a `dismiss` push to all the
  user's devices, and are forgotten.
- Endpoints that FCM or the distributor report gone (404/410, `UNREGISTERED`)
  are deleted, as are devices after 50 failures in a row. UnifiedPush
  endpoints on private addresses are refused unless
  `push.allow_private`.
- FCM credentials rejected (401/403) and an unusable FCM service account at
  start are emailed to the admin (at most once a day).

### Admin alerts

Sent to `admin.email` when SMTP is configured:

- daily, if the set changed: subscribed feeds failing for over a day (3+
  errors in a row), with their last error;
- push credential and configuration errors (at most once a day each);
- new registrations awaiting approval (milestone 2).

### Live updates on the web

Open reader and article pages follow changes made elsewhere — the app,
another tab, the fetcher — without a reload:

- `GET /events` (session cookie) is a Server-Sent Events stream. Events
  carry no data: `changed` (read/star, subscriptions, folders) and `new`
  (articles fetched). Heartbeats every 25 s keep proxies from closing it;
  the stream ends after 30 minutes and the browser reconnects. At most 32
  streams per user. With nginx, `X-Accel-Buffering: no` disables
  buffering; Caddy needs nothing.
- On an event (debounced), or when the tab becomes visible again, the page
  asks `GET /live/state?ids=…&scope=…&id=…&up_to=…` for its rows'
  read/starred flags, every unread count, and how many unread articles in
  its scope were fetched after it was rendered. It updates rows and counts
  in place and shows a "3 new articles" link instead of moving the list.
- Asking for state rather than sending it in events keeps pages right
  after a mark-all (no ids) or a missed event, and keeps the hub trivial.
- Apps use the same stream at `GET /api/v1/events` with their access
  token, and answer events with an incremental `/sync`.
- The hub is in memory: with several server instances, each only sees
  changes made through itself. These endpoints log at debug level.

## 10. Matrix bot (milestone 9)

A plain bot account (`internal/matrix`), with end-to-end encryption through
mautrix `cryptohelper`; its state and crypto stores live in Vigilum's own
database (mautrix's `mx_*` / `crypto_*` tables, their own migrations). It
runs inside the server and keeps retrying, so a homeserver outage never stops
the rest of Vigilum.

- **Login:** with the configured password at every start, keeping one device
  (its ID is in the crypto store). The sync position is kept in `settings`,
  so restarts resume instead of replaying rooms. Commands older than 10
  minutes (sent while the bot was down) are ignored.
- **Verification:** on first start the bot creates its cross-signing keys
  (with its password for the homeserver's confirmation) and keeps the
  recovery key in `settings`; later starts sign its device with it again.
- **Rooms:** it joins on invite and greets. Only Matrix users linked to a
  Vigilum account can use it (`!login`, §7); anyone else only gets the way
  to link.
- **The RSS room:** once linked, the room receives that user's new articles:
  new items still unread when the batch goes out (a feed's first fetch never
  posts); the feeds' "Notify" switch is for push only. They are batched per user for 5 seconds (as push),
  then each room that isn't paused gets one message per article, oldest
  first, or one digest when there are more than 15 (per room: `digest`; up
  to 30 titles grouped by feed, then "…and N more"). An article message is an `m.text` (so it
  notifies) with the title linked, feed, author and a short excerpt; with
  an image, it is an `m.image` with that text as its caption: the full-size
  image (the content's lead image, or the original a linked thumbnail points
  to; at 1280 px if over 20 MB), a 960 px thumbnail made from the feed's own
  thumbnail when it has one, and a blurhash of the thumbnail. All of it is
  fetched through the image proxy and uploaded encrypted in encrypted rooms. Messages
  never mention anyone. Articles that arrive while the bot is down are not
  posted later. Each room can be limited to some feeds and folders
  (`only`/`all`), mute feeds (`mute`/`unmute`), pause, and be quiet (articles
  as text-only `m.notice`, which clients don't notify for: the default
  `.m.rule.suppress_notices` push rule matches only that msgtype, so image
  posts would still notify, and a notice cannot carry an image).
- **Power level:** publishing commands (MSC4391) means sending state
  events, which needs the level the room asks for them (usually 50). When a
  room becomes someone's RSS room and the bot's level is too low, it says so
  loudly, mentioning the owner, and checks again whenever the power levels
  change. Typed commands work regardless.
- **Commands:** every command exists in both forms at once: typed
  (`!help`, `!login`, …) and, where clients support [MSC4391][msc4391],
  structured (`/`). The bot publishes a description of each command, with its
  parameters, as `org.matrix.msc4391.command_description` state in each RSS
  room where its power level allows (when a room becomes ready, and at every
  start, sending only what changed and emptying removed commands). Typed
  arguments are parsed with the same descriptions, so both forms take the
  same arguments. Hidden invocations
  (`org.matrix.msc4391.command_invocation`) run like visible ones. Room
  commands are only accepted from a Matrix account linked to the room's
  Vigilum user.
- **Article commands:** `read`, `unread`, `star`, `unstar` (and `mute`
  without a feed) act on one article, found from the message whose button
  was pressed (`m.button_press` / `com.beeper.msc4604.button_press`) or the
  message replied to, through `matrix_posts`. They take no parameters, so
  buttons don't make clients prompt.
- **Reactions:** ✅ ⭐ 🔕 under an article, from the room's owner, mark it
  read, star it or mute its feed in the room; other reactions are ignored.
  With `reactions on` the bot adds the three under each new article, to tap
  (off by default: with buttons they'd repeat them).
- **Buttons:** article messages carry [MSC4604][msc4604] buttons
  (`com.beeper.msc4604.buttons`, `target_users`: the room's owner): Mark
  read / Mark unread, Star / Unstar and Mute feed, which invoke the article
  commands as hidden invocations, and Open (a link). Clients without support
  ignore them. Every message has a plain-text body.
- **Posts follow the article:** whenever a user's articles change (read,
  starred, from anywhere), 5 s later the bot edits the posts that show
  another state: the same media, "✓ Read" / "⭐ Starred" on the feed line,
  and the buttons to match. Posts made before this kept no content and are
  left as they are.
- Appservice mode only if a need appears.

[msc4391]: https://github.com/Gnuxie/matrix-doc/blob/gnuxie/simplified-in-room-bot-commands/proposals/4391-simplified-in-room-bot-commands.md
[msc4604]: https://github.com/beeper/matrix-spec-proposals/blob/buttons-in-messages/proposals/4604-buttons-in-messages.md

Steps: M9.1 bot core (login, E2EE, cross-signing, join, `!help`); M9.2
linking; M9.3 delivery and digests; M9.4 all commands in both forms (MSC4391
descriptions, hidden invocations), sources, mutes, room settings, `add`,
article commands and reactions; M9.5 MSC4604 buttons and posts edited to the article's state; M9.6 web
settings (Account → Matrix: linked accounts, each room's settings, feeds
and mutes, removing a room) and admin status (Admin → Matrix: running,
device, last start error, counts, the recovery key). All done.

## 11. Configuration and deployment

- Production instance: `https://vigilum.aguiarvieira.pt`. Test OIDC provider:
  Authentik at `https://auth.aguiarvieira.pt`.
- Defaults, then an optional `config.yaml`, then `VIGILUM_*` environment
  variables (so Docker deployments can be configured from `.env` alone).
- Sections: `server` (listen, public URL), `database` (type, uri),
  `registration`, `oidc` (issuer, client id/secret, button label), `smtp`,
  `fcm` (service account file), `unifiedpush`, `fetcher` (interval, workers),
  `matrix` (homeserver, user ID, password), `logging`.
- Container image `ghcr.io/ricardo-duarte-av/vigilum-web`, built by GitHub
  Actions on **every push** (tags: branch name, short SHA, `latest` on `main`,
  semver on `v*` tags), **linux/amd64 only**. Sample `docker-compose.yaml` (SQLite, the default),
  `docker-compose.postgres.yaml` (Vigilum + Postgres) and `.env.sample` in the
  repo root.
- SQLite support uses `mattn/go-sqlite3` (via mautrix's `dbutil`), so builds
  need cgo; the Dockerfile handles it.
- Migrations run on start (and via `vigilum migrate`).
- `/healthz` (liveness) and `/readyz` (database reachable); Prometheus
  `/metrics` later.
- GitHub Actions CI: `go vet`, `go test` against SQLite and Postgres,
  `golangci-lint`.

## 12. Milestones

1. **Scaffold** *(done)* — config, logging, DB + migrations on both engines, healthz,
   CI, Dockerfile.
2. **Accounts** *(done)* — local registration/login, registration modes, admin
   bootstrap, sessions/CSRF, email verification and password reset, OIDC with
   Authentik.
3. **Feeds** *(done)* — subscribe with discovery, fetcher, sanitizing, list and card
   views, read/unread/star, folders, OPML import/export.
4. **API + push** *(done)* — OAuth server for Android, `/api/v1`, OpenAPI spec, sync,
   FCM and UnifiedPush, admin alert emails.
5. → `vigilum-android`.
6. **Matrix bot.**

## 13. Open questions

- Item retention: how long to keep read, unstarred items (proposal: 90 days,
  configurable).

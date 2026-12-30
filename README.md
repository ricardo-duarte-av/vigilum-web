# Vigilum (web)

Self-hosted RSS reader: web UI, REST API for the
[Android app](https://github.com/ricardo-duarte-av/vigilum-android), push
notifications and a Matrix bot. One Go binary; Postgres or SQLite.

Status: early development. See [docs/DESIGN.md](docs/DESIGN.md).

## Run with Docker

Vigilum supports **SQLite** (the default, nothing else to run) and
**Postgres**. Pick one of the two sample compose files.

> **Platform:** the published image is **linux/amd64 only** (x86-64). There is
> no arm64 image. On ARM machines, build from source
> (`docker build -t vigilum-web .`).

### SQLite (default)

```sh
mkdir vigilum && cd vigilum
curl -O https://raw.githubusercontent.com/ricardo-duarte-av/vigilum-web/main/docker-compose.yaml
curl -o .env https://raw.githubusercontent.com/ricardo-duarte-av/vigilum-web/main/.env.sample
$EDITOR .env                  # at least VIGILUM_PUBLIC_URL
mkdir -p data
sudo chown 1000:1000 data     # the container runs as UID/GID 1000
docker compose up -d
```

The database is `./data/vigilum.db`. To back it up while Vigilum runs, use
SQLite's online backup rather than copying the file:

```sh
sqlite3 data/vigilum.db ".backup 'vigilum-backup.db'"
```

### Postgres

```sh
mkdir vigilum && cd vigilum
curl -O https://raw.githubusercontent.com/ricardo-duarte-av/vigilum-web/main/docker-compose.postgres.yaml
curl -o .env https://raw.githubusercontent.com/ricardo-duarte-av/vigilum-web/main/.env.sample
$EDITOR .env                  # VIGILUM_PUBLIC_URL, and uncomment POSTGRES_PASSWORD
mkdir -p data && sudo chown 1000:1000 data
docker compose -f docker-compose.postgres.yaml up -d
```

This runs Postgres 19 next to Vigilum, with its data in `./postgres`. To use
a Postgres server you already have, start from the SQLite compose file and
set `VIGILUM_DB_TYPE=postgres` and `VIGILUM_DB_URI=postgres://…` in `.env`.

### Either way

Vigilum listens on `127.0.0.1:8080`; put a TLS reverse proxy in front of it.
Images: `ghcr.io/ricardo-duarte-av/vigilum-web` (`latest` follows `main`).
Database migrations run automatically on start.

## First start: the admin account

Every Vigilum server always has at least one **local admin**: an admin
account that signs in with a password, so you can get in even when SSO is
down. Until one exists, every page redirects to `/setup`.

The setup page asks for a **setup token**, so that nobody else can claim a
freshly deployed server. Find it in the log:

```sh
docker compose logs vigilum | grep setup_token
```

(or set your own with `VIGILUM_SETUP_TOKEN` before the first start). After
setup, any other account, including SSO accounts, can be made admin under
**Admin → Users**. The last enabled local admin cannot be demoted, disabled
or deleted.

## Accounts and sign-in

- **Registration mode** (`VIGILUM_REGISTRATION`, or Admin → Registration &
  invites): `open`, `invite` (admins create single-use invite links) or
  `closed`.
- **Email** (`VIGILUM_SMTP_*`): when configured, new accounts verify their
  email address, users can reset their password by email, and
  `VIGILUM_ADMIN_EMAIL` gets an alert for new accounts. Without SMTP,
  accounts are active right away and admins reset passwords from the Users
  page.
- **SSO**: any OpenID Connect provider (see below). An SSO sign-in whose
  verified email matches an existing account asks for that account's password
  once, then links them. Users can also link or unlink SSO, and set a
  password, on their Account page.

### SSO with Authentik

1. In Authentik, create an **OAuth2/OpenID Provider**: client type
   *Confidential*, redirect URI `https://<your vigilum>/auth/oidc/callback`
   (strict), scopes `openid`, `email`, `profile`. Set a **Signing Key**
   (e.g. the self-signed certificate) and leave **Encryption Key** empty:
   Vigilum needs signed (RS256/ES256), unencrypted ID tokens.
2. Create an **Application** using that provider, and bind the users or
   groups who may use Vigilum.
3. Set in `.env`:

   ```sh
   VIGILUM_OIDC_ISSUER=https://<your authentik>/application/o/<application-slug>/
   VIGILUM_OIDC_CLIENT_ID=<client id>
   VIGILUM_OIDC_CLIENT_SECRET=<client secret>
   VIGILUM_OIDC_BUTTON_LABEL=Sign in with Authentik
   ```

4. `docker compose up -d` to apply.

## Reading

- **Add feeds** under *Feeds*: paste a feed address or just a website address
  (Vigilum finds the site's feed), optionally into a folder. OPML import and
  export move subscriptions to and from other readers.
- **Reader**: all articles, starred, per folder or per feed; unread or all;
  **list** or **card** layout (remembered per browser). Opening an article
  marks it read; star, keep unread and *mark all as read* are one click.
- **Fetching** is shared: each feed is downloaded once however many users
  follow it, every 30 minutes by default (`VIGILUM_FETCH_INTERVAL`), with
  conditional requests, backoff on errors and `Retry-After` respected.
- **Content** is cleaned before display but keeps images, video, audio and
  YouTube/Vimeo embeds.
- **Images go through Vigilum.** Article images, thumbnails and site icons
  are downloaded by the server and served from `/img/…`, so readers never
  contact the publishing sites (no tracking, no mixed content). Thumbnails
  are resized on the server; everything is cached in `/data/cache/images`
  and removed after 30 days unused (`VIGILUM_IMAGE_CACHE_DAYS`). Proxy URLs
  are signed, so the server is not an open proxy. Images of new articles
  are downloaded and resized in the background as soon as they are
  fetched, so pages open with images ready. Audio and video stream through
  Vigilum too (`/media/…`, not cached, with seeking), so players never
  contact the publisher.
- **Site icons** are looked up from each site's page about once a week.
- Feeds on private network addresses are refused unless
  `VIGILUM_FETCH_ALLOW_PRIVATE=true`.
- **Sample feed** for testing: with `VIGILUM_SAMPLE_FEED=true`
  (`fetcher.sample_feed`), the server serves test articles at
  `<public URL>/sample/` covering everything the readers render
  (formatting, lists, quotes, code, images, tables, video and embeds, a
  podcast, unsafe markup, other scripts). Subscribe to that address. Every
  start makes a fresh unread set, and a new article appears every 15
  minutes (seen at the next fetch), to try live updates and notifications.

## Android app and push notifications

The Vigilum app signs in through the web: enter the server's address, sign
in (password or SSO) and approve the app. Signed-in apps are listed under
*Account → Connected apps*, where they can be signed out. The app talks to
the REST API at `/api/v1` ([OpenAPI spec](internal/web/openapi.yaml), also
served at `/api/v1/openapi.yaml`).

New articles can be pushed to the app, per feed (*Notify* in the feed's
settings). Push messages are end-to-end encrypted to the device (RFC 8291):
Google and UnifiedPush distributors cannot read them. They carry the title,
feed, link and a thumbnail served by Vigilum, so the app shows the
notification without contacting the article's site.

- **UnifiedPush** works out of the box. Endpoints on private addresses (an
  ntfy server on your LAN) need `VIGILUM_PUSH_ALLOW_PRIVATE=true`.
- **FCM** needs the service account JSON of the *same Firebase project as
  the app*; set `VIGILUM_FCM_SERVICE_ACCOUNT_FILE`. A build of the app from
  another Firebase project cannot receive this server's FCM pushes and uses
  UnifiedPush or polling instead.
- Without either, the app polls (every 15 minutes at most).

When an article that was pushed is read anywhere else (the web, another
device, Matrix), its notification is removed from the devices.

Admin alerts (failing feeds, push configuration errors) are emailed to
`VIGILUM_ADMIN_EMAIL` when SMTP is set up.

## Matrix bot

Vigilum can post your new articles to Matrix rooms, end-to-end encrypted.
It uses a plain Matrix account that you create on your homeserver; set
`VIGILUM_MATRIX_HOMESERVER`, `VIGILUM_MATRIX_USER_ID` and
`VIGILUM_MATRIX_PASSWORD` (see [.env.sample](.env.sample)). The bot logs in
at every start keeping one device, and verifies that device with
cross-signing; the recovery key is kept in the database and shown under
*Admin → Matrix*, with the bot's state.

Only people with a Vigilum account can use it:

1. Start a direct chat with the bot and send `!login`. It answers with a
   one-time link (10 minutes); open it, sign in to Vigilum and confirm. The
   chat now gets your articles.
2. `!login` in any other room makes that room get them too. Others in the
   room see your articles, and the bot says so.
3. Give the bot power level 50 (Moderator) in the room, so it can publish its
   commands for clients that support them; it complains until it has it.

New articles are batched for a few seconds, then posted one message each
(with the full-size image, a thumbnail and a blurhash), or as one digest
when more than 15 arrive at once. Articles you read, or star, anywhere are
updated in the room.

| Command | What it does |
|---|---|
| `!help` | Everything below |
| `!login`, `!logout`, `!status` | Link or unlink your Matrix account; what this room gets |
| `!feeds` | Your feeds and folders, numbered, with what this room gets |
| `!only <feeds or folders…>`, `!all` | Limit the room to some feeds and folders, or not |
| `!mute [feed]`, `!unmute <feed>`, `!mutes` | Never post a feed here (or the feed of the article you reply to) |
| `!add <url>` | Subscribe to a feed |
| `!pause`, `!resume` | Stop and restart posting here |
| `!digest [number\|always\|never\|default]` | When articles arrive as one digest |
| `!quiet [on\|off]` | Post as text-only notices (no images), which don't notify |
| `!reactions [on\|off]` | Add ✅ ⭐ 🔕 under each article, to tap |
| `!read`, `!unread`, `!star`, `!unstar` | Reply to an article to mark it |

Reacting to an article with ✅, ⭐ or 🔕 marks it read, stars it or mutes
its feed in the room. In clients that support them, the commands are also
offered as `/` commands
([MSC4391](https://github.com/Gnuxie/matrix-doc/blob/gnuxie/simplified-in-room-bot-commands/proposals/4391-simplified-in-room-bot-commands.md)),
and articles carry buttons
([MSC4604](https://github.com/beeper/matrix-spec-proposals/blob/buttons-in-messages/proposals/4604-buttons-in-messages.md)).
Each room's settings, and your linked accounts, are also on the web under
*Account → Matrix settings*.

## Configuration

Defaults, then an optional YAML file (`-config <file>` or
`VIGILUM_CONFIG`; otherwise `config.yaml` in the working directory if it
exists, which is `/data/config.yaml` in Docker; see
[config.example.yaml](config.example.yaml)), then `VIGILUM_*` environment
variables (see [.env.sample](.env.sample)). Any variable can be given as
`VIGILUM_X_FILE` to read the value from a file.

## Development

Requires Go 1.27+ and a C compiler (SQLite uses cgo). Pages are
[templ](https://templ.guide) templates; after editing a `.templ` file, run
`go tool templ generate` and commit the generated `_templ.go` files.

```sh
go test ./...
# Runs with SQLite in ./vigilum.db by default:
VIGILUM_LOG_FORMAT=pretty VIGILUM_REGISTRATION=open go run ./cmd/vigilum
```

To also test against Postgres, set `VIGILUM_TEST_POSTGRES_URI`.

## License

GPL-3.0, see [LICENSE](LICENSE).

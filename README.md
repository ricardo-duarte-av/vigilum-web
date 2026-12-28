# Vigilum (web)

Self-hosted RSS reader: web UI, REST API for the
[Android app](https://github.com/ricardo-duarte-av/vigilum-android), push
notifications and (later) a Matrix bot. One Go binary; Postgres or SQLite.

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

## Configuration

Defaults, then an optional YAML file (`-config`, see
[config.example.yaml](config.example.yaml)), then `VIGILUM_*` environment
variables (see [.env.sample](.env.sample)). Any variable can be given as
`VIGILUM_X_FILE` to read the value from a file.

## Development

Requires Go 1.27+ and a C compiler (SQLite uses cgo).

```sh
go test ./...
# Runs with SQLite in ./vigilum.db by default:
VIGILUM_LOG_FORMAT=pretty VIGILUM_REGISTRATION=open go run ./cmd/vigilum
```

To also test against Postgres, set `VIGILUM_TEST_POSTGRES_URI`.

## License

GPL-3.0, see [LICENSE](LICENSE).

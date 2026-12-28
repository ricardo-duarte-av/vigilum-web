# Vigilum (web)

Self-hosted RSS reader: web UI, REST API for the
[Android app](https://github.com/ricardo-duarte-av/vigilum-android), push
notifications and (later) a Matrix bot. One Go binary; Postgres or SQLite.

Status: early development. See [docs/DESIGN.md](docs/DESIGN.md).

## Run with Docker

```sh
curl -O https://raw.githubusercontent.com/ricardo-duarte-av/vigilum-web/main/docker-compose.yaml
curl -o .env https://raw.githubusercontent.com/ricardo-duarte-av/vigilum-web/main/.env.sample
$EDITOR .env
docker compose up -d
```

Vigilum listens on `127.0.0.1:8080`; put a TLS reverse proxy in front of it.
Images: `ghcr.io/ricardo-duarte-av/vigilum-web` (`latest` follows `main`).

> **Platform:** the published image is **linux/amd64 only** (x86-64). There is
> no arm64 image. On ARM machines, build from source
> (`docker build -t vigilum-web .`).

## Configuration

Defaults, then an optional YAML file (`-config`, see
[config.example.yaml](config.example.yaml)), then `VIGILUM_*` environment
variables (see [.env.sample](.env.sample)). Any variable can be given as
`VIGILUM_X_FILE` to read the value from a file.

## Development

Requires Go 1.27+ and a C compiler (SQLite uses cgo).

```sh
go test ./...
VIGILUM_LOG_FORMAT=pretty VIGILUM_REGISTRATION=open go run ./cmd/vigilum
```

To also test against Postgres, set `VIGILUM_TEST_POSTGRES_URI`.

## License

GPL-3.0, see [LICENSE](LICENSE).

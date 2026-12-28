# syntax=docker/dockerfile:1

FROM golang:1.27-alpine3.25 AS build
# SQLite support (mattn/go-sqlite3) needs cgo.
RUN apk add --no-cache build-base
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build -trimpath \
      -ldflags "-s -w -linkmode external -extldflags '-static' -X github.com/ricardo-duarte-av/vigilum-web/internal/version.Version=${VERSION}" \
      -o /out/vigilum ./cmd/vigilum

FROM alpine:3.25
RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -H -u 1000 vigilum \
 && mkdir /data && chown vigilum:vigilum /data
COPY --from=build /out/vigilum /usr/local/bin/vigilum
USER vigilum
WORKDIR /data
ENV VIGILUM_LISTEN=:8080 \
    VIGILUM_DB_TYPE=sqlite \
    VIGILUM_DB_URI=file:/data/vigilum.db?_txlock=immediate
VOLUME /data
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s \
  CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1
ENTRYPOINT ["vigilum"]
CMD ["serve"]

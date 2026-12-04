# syntax=docker/dockerfile:1
#
# gramDAV image. It runs the same static binary as a bare-Linux install
# (docs/deploy.md): the build command below is the one the docs give.
# deploy/docker/compose.yaml runs it with PostgreSQL.
#
#   docker build -t gramdav .
#   docker build --build-arg PG_MAJOR=16 -t gramdav .   # PostgreSQL 16 server
#   docker build --target binary --output type=local,dest=dist .   # just the binary
#
# PG_MAJOR is the major version of the PostgreSQL client in the image
# (pg_dump, pg_restore): set it to the database server's major version.
# pg_dump refuses servers newer than itself.

ARG GO_VERSION=1.26
ARG DEBIAN=trixie

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-${DEBIAN} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags='-s -w' -o /out/gramdav ./cmd/gramdav

# The binary alone, for installing it on bare Linux.
FROM scratch AS binary
COPY --from=build /out/gramdav /gramdav

FROM debian:${DEBIAN}-slim
ARG DEBIAN
ARG PG_MAJOR=17
# PostgreSQL's client from the PostgreSQL project's own apt repository
# (https://www.postgresql.org/download/linux/debian/), which has every
# supported major version. curl stays for the health check.
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl tzdata \
 && install -d /usr/share/postgresql-common/pgdg \
 && curl -fsSL -o /usr/share/postgresql-common/pgdg/apt.postgresql.org.asc https://www.postgresql.org/media/keys/ACCC4CF8.asc \
 && echo "deb [signed-by=/usr/share/postgresql-common/pgdg/apt.postgresql.org.asc] https://apt.postgresql.org/pub/repos/apt ${DEBIAN}-pgdg main" \
      > /etc/apt/sources.list.d/pgdg.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends postgresql-client-${PG_MAJOR} \
 && rm -rf /var/lib/apt/lists/*

# The same user and paths as the systemd unit: config in /etc/gramdav,
# master key and spool in /var/lib/gramdav (mount a volume there).
RUN groupadd --system --gid 10001 gramdav \
 && useradd --system --uid 10001 --gid gramdav --home-dir /var/lib/gramdav --no-create-home --shell /usr/sbin/nologin gramdav \
 && install -d -o gramdav -g gramdav -m 0700 /var/lib/gramdav \
 && install -d -m 0755 /etc/gramdav
COPY --from=build /out/gramdav /usr/local/bin/gramdav

USER gramdav
EXPOSE 8080
# /healthz answers 200 while the database is reachable (docs/metrics.md).
HEALTHCHECK --interval=30s --timeout=10s --start-period=1m --retries=3 \
  CMD ["curl", "-fsS", "-o", "/dev/null", "http://127.0.0.1:8080/healthz"]
ENTRYPOINT ["/usr/local/bin/gramdav"]
CMD ["serve"]

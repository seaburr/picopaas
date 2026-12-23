# Backup image (docs/design/backups.md): restic + s5cmd + DB clients, used by the platform's backup Jobs in ns picopaas-backup.
# Published as ghcr.io/seaburr/picopaas-backup (.github/workflows/backup-image.yml). Carries no secrets; all
# credentials arrive as env vars from a per-run Secret. Runs as a non-root UID with a read-only root filesystem.
ARG ALPINE_VERSION=3.22
ARG GO_VERSION=1.27.5

FROM golang:${GO_VERSION}-alpine3.25 AS restic
# restic 0.20.0's official binary is built with Go 1.27.4 and x/net 0.62.0, which carry fixed CVEs (K247), so build the
# release tag from source with the current Go and x/net 0.64.0. The tag is pinned by commit SHA (checked after the clone).
# The official release binary's sha256 (SHA256SUMS of v0.20.0, linux_amd64.bz2) is 0ccd9fa7...07f7 if you want the stock build back.
ARG RESTIC_VERSION=0.20.0
ARG RESTIC_COMMIT=9c88ff768f10c192dc6a87619a65a16374080e33
ARG XNET_VERSION=v0.64.0
RUN apk add --no-cache git \
 && git clone --quiet --depth 1 --branch "v${RESTIC_VERSION}" https://github.com/restic/restic /src \
 && [ "$(git -C /src rev-parse HEAD)" = "${RESTIC_COMMIT}" ] \
 && cd /src && GOTOOLCHAIN=local go get "golang.org/x/net@${XNET_VERSION}" \
 && CGO_ENABLED=0 GOTOOLCHAIN=local go build -trimpath -ldflags "-s -w -X main.version=${RESTIC_VERSION}" -o /restic ./cmd/restic \
 && chmod 0755 /restic

FROM golang:${GO_VERSION}-alpine3.25 AS s5cmd
# Blob storage backups/restores copy bucket objects with s5cmd (one static Go binary). The latest release (2.3.0) was built
# with an old Go whose stdlib carries fixed CVEs (K247), so build the release tag from source with the current Go. The tag
# is pinned by commit SHA (checked after the clone), so a moved tag fails the build.
ARG S5CMD_VERSION=2.3.0
ARG S5CMD_COMMIT=991c9fbc16709341b4bac04513232a1445941f63
RUN apk add --no-cache git \
 && git clone --quiet --depth 1 --branch "v${S5CMD_VERSION}" https://github.com/peak/s5cmd /src \
 && [ "$(git -C /src rev-parse HEAD)" = "${S5CMD_COMMIT}" ] \
 && cd /src && CGO_ENABLED=0 GOTOOLCHAIN=local go build -trimpath -ldflags "-s -w -X github.com/peak/s5cmd/v2/version.Version=v${S5CMD_VERSION}" -o /s5cmd . \
 && chmod 0755 /s5cmd

FROM alpine:${ALPINE_VERSION}
# mariadb-connector-c ships the caching_sha2_password client plugin (MySQL 8 on DO). postgresql17-client matches the
# managed PostgreSQL major (infra/variables.tf postgres_version); bump both together.
RUN apk upgrade --no-cache && apk add --no-cache mariadb-client mariadb-connector-c postgresql17-client jq ca-certificates \
 && adduser -D -u 10001 -h /tmp backup
COPY --from=restic /restic /usr/local/bin/restic
COPY --from=s5cmd /s5cmd /usr/local/bin/s5cmd
COPY picopaas-backup.sh /usr/local/bin/picopaas-backup
RUN chmod 0755 /usr/local/bin/picopaas-backup
USER 10001:10001
ENV HOME=/tmp RESTIC_CACHE_DIR=/tmp/restic-cache GOMAXPROCS=1 GOMEMLIMIT=256MiB
ENTRYPOINT ["/usr/local/bin/picopaas-backup"]

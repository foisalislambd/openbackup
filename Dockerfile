# OpenBackup server image.
#
# Three stages: build the dashboard with Node, build the binary with Go, ship
# neither toolchain. The result is a static binary plus CA certificates, so the
# runtime image has no shell, no package manager and nothing to patch.

# --- 1. Dashboard -----------------------------------------------------------
FROM node:22-alpine AS web

WORKDIR /web
# The dashboard build reads this file (vite.config.ts looks one directory up)
# so the version baked into the UI is the same one the binary reports.
COPY VERSION.md /VERSION.md
# Dependencies are copied on their own so a change to the app does not reinstall
# them on every build.
COPY web/package.json web/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci --no-audit --no-fund

COPY web/ ./
RUN npm run build

# --- 2. Server --------------------------------------------------------------
FROM golang:1.26-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

# Only what the server build reads. Copying the whole tree would put docs,
# the desktop app and any stray local file into the build stage and bust the
# layer cache on changes the binary does not depend on.
COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY scripts/read-version.sh scripts/go-ldflags.sh ./scripts/
COPY VERSION.md ./
# The export lands where //go:embed expects it, so the binary carries the UI.
COPY --from=web /web/dist/ ./internal/server/web/dist/

# Empty means "use VERSION.md". A non-empty VERSION must match that file so a
# caller cannot publish an image whose binary disagrees with the source of truth.
ARG VERSION=
ARG COMMIT=
ARG DATE=

# CGO stays off: the SQLite driver is pure Go, which is what lets this run on a
# scratch image and cross-compile without a C toolchain.
#
# This shell is /bin/sh inside the image. BuildKit does not rewrite "$$" the
# way Make does, so "$$(" is a syntax error there. Use ordinary shell "$".
ENV CGO_ENABLED=0
RUN --mount=type=cache,target=/root/.cache/go-build \
	--mount=type=cache,target=/go/pkg/mod \
	set -eu; \
	file_ver=v$(sh scripts/read-version.sh VERSION.md); \
	if [ -n "${VERSION-}" ] && [ "${VERSION-}" != "$file_ver" ]; then \
		echo "VERSION=${VERSION-} does not match VERSION.md ($file_ver)"; \
		exit 1; \
	fi; \
	export COMMIT DATE; \
	ldflags=$(sh scripts/go-ldflags.sh .); \
	mkdir -p /data; \
	go build -trimpath -ldflags "$ldflags" \
		-o /out/openbackup-server ./cmd/openbackup-server

# --- 3. Runtime -------------------------------------------------------------
FROM gcr.io/distroless/static-debian12:nonroot

LABEL org.opencontainers.image.title="OpenBackup" \
	org.opencontainers.image.description="Self-hosted backup server" \
	org.opencontainers.image.source="https://github.com/foisalislambd/openbackup" \
	org.opencontainers.image.licenses="MIT"

COPY --from=build /out/openbackup-server /usr/local/bin/openbackup-server

# Distroless has no shell, so ownership has to be set at COPY time. Without a
# writable /data the process exits on startup and the published port never
# answers — which is exactly what the CI smoke test caught.
COPY --from=build --chown=nonroot:nonroot /data/ /data/

# The data directory holds the SQLite database and every blob, so it must be a
# volume: losing it loses the backups. On first mount Docker copies the image
# directory (including ownership) into an empty volume.
VOLUME /data
ENV OPENBACKUP_DATA_DIR=/data \
	OPENBACKUP_ADDR=:18200 \
	OPENBACKUP_LOG_JSON=true

EXPOSE 18200
USER nonroot:nonroot

# The binary probes its own /api/v1/health endpoint (the image has no shell
# or curl), so "healthy" means the server is actually answering.
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
	CMD ["/usr/local/bin/openbackup-server", "health"]

# The server shuts down gracefully on SIGTERM (30s for in-flight uploads);
# compose files should allow at least that long before SIGKILL.
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/local/bin/openbackup-server"]
CMD ["serve"]

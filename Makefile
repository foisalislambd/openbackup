# OpenBackup build. Everything a contributor needs is one `make` away, and the
# same targets run in CI so a green pipeline means a working build locally too.

SHELL := /bin/sh

# VERSION.md is the release version. `make VERSION=v9.9.9` still overrides a
# local build; CI does not, so a published binary matches the file.
BARE_VERSION := $(shell sh scripts/read-version.sh)
VERSION ?= v$(BARE_VERSION)
COMMIT  ?= $(shell git rev-parse --short=7 HEAD 2>/dev/null || echo unknown)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

# Version metadata is injected at link time, so the binary can report exactly
# what it is without a generated source file in the tree.
LDFLAGS := -s -w \
	-X github.com/foisalislambd/openbackup/internal/version.Version=$(VERSION) \
	-X github.com/foisalislambd/openbackup/internal/version.Commit=$(COMMIT) \
	-X github.com/foisalislambd/openbackup/internal/version.Date=$(DATE)

BIN     := bin
WEB_OUT := web/dist
WEB_DIST := internal/server/web/dist

# PKGS is spelled out rather than ./... because the dashboard's node_modules can
# contain Go files (some npm packages ship them), and those are not ours to
# build, vet or test.
PKGS := ./cmd/... ./internal/...

.PHONY: all
all: web build

.PHONY: help
help:
	@echo "make build        Build the server and agent for this machine"
	@echo "make web          Build the dashboard and embed it in the server"
	@echo "make desktop      Build the desktop app for this machine (needs wails)"
	@echo "make desktop-dev  Live-reload desktop window"
	@echo "make desktop-linux-package  Linux release binary + .desktop + icon"
	@echo "make test         Run every test"
	@echo "make test-race    Run tests with the race detector"
	@echo "make cross        Cross-compile every release target"
	@echo "make desktop-check  Vet the desktop app and typecheck its frontend"
	@echo "make check        Format check, vet and test (the local subset of CI)"
	@echo "make run-server   Run the server against ./data"
	@echo "make dev          Run the server and the dashboard dev server together"
	@echo "make release      Cross-compile release binaries for all platforms"
	@echo "make docker       Build the container image"
	@echo "make version      Print the version from VERSION.md"
	@echo "make bench        Run the engine benchmark"
	@echo "make clean        Remove build output"

# ---------------------------------------------------------------------------
# Go
# ---------------------------------------------------------------------------

.PHONY: build
build:
	go build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN)/ ./cmd/...

.PHONY: test
test:
	go test $(PKGS)

.PHONY: test-race
test-race:
	go test -race $(PKGS)

.PHONY: vet
vet:
	go vet $(PKGS)

# gofmt over the tree, minus node_modules: npm packages can ship Go files,
# and reformatting them would dirty a directory that is not ours.
GOFMT_DIRS := cmd internal desktop
gofmt_list = { gofmt -l $(GOFMT_DIRS) | grep -v '^desktop/frontend/node_modules/' || true; }

.PHONY: fmt
fmt:
	@files="$$($(gofmt_list))"; \
	if [ -n "$$files" ]; then echo "$$files" | xargs gofmt -w; fi

.PHONY: check
check:
	@test -z "$$($(gofmt_list) | tee /dev/stderr)" || (echo "run 'make fmt'" && exit 1)
	go vet $(PKGS)
	go test $(PKGS)

.PHONY: tidy
tidy:
	go mod tidy

# Cross-compilation matters here: a user installs the agent on whatever they own,
# and every target must build from one machine with no cgo.
.PHONY: cross
cross:
	@for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do \
		echo "checking $$target"; \
		GOOS=$${target%/*} GOARCH=$${target#*/} CGO_ENABLED=0 go build -ldflags '$(LDFLAGS)' $(PKGS) || exit 1; \
	done

# ---------------------------------------------------------------------------
# Dashboard
# ---------------------------------------------------------------------------

# The dashboard is a Vite React SPA copied into the package that embeds it, so
# `go build` alone produces a server with a working UI.
.PHONY: web
web:
	cd web && npm ci --no-audit --no-fund
	cd web && npm run build
	rm -rf $(WEB_DIST)
	mkdir -p $(WEB_DIST)
	cp -r $(WEB_OUT)/. $(WEB_DIST)/
	@git checkout -- $(WEB_DIST)/.gitkeep 2>/dev/null || true
	@echo "dashboard embedded in $(WEB_DIST)"

.PHONY: web-check
web-check:
	cd web && npm run typecheck && npm run lint

# ---------------------------------------------------------------------------
# Desktop app
# ---------------------------------------------------------------------------

# The desktop app is a separate module because Wails needs native webview
# headers, and the server and agent must stay pure-Go cross-compiles. It also
# only builds for the machine it runs on: there is no cross-compiling a native
# webview. Windows installers are produced by the release workflow.
.PHONY: desktop
desktop:
	@command -v wails >/dev/null || \
		(echo "install the Wails CLI: go install github.com/wailsapp/wails/v2/cmd/wails@latest" && exit 1)
	go run ./internal/version/cmd stamp-wails desktop/wails.json
	@if [ "$$(uname -s)" = Linux ]; then \
		cd desktop && wails build -trimpath -ldflags '$(LDFLAGS)' -tags webkit2_41; \
	else \
		cd desktop && wails build -trimpath -ldflags '$(LDFLAGS)'; \
	fi
	@echo "desktop app in desktop/build/bin"

.PHONY: desktop-dev
desktop-dev:
	@command -v wails >/dev/null || \
		(echo "install the Wails CLI: go install github.com/wailsapp/wails/v2/cmd/wails@latest" && exit 1)
	@if [ "$$(uname -s)" = Linux ]; then \
		cd desktop && wails dev -tags webkit2_41; \
	else \
		cd desktop && wails dev; \
	fi

.PHONY: desktop-check
desktop-check:
	@if [ "$$(uname -s)" = Linux ]; then \
		cd desktop && go vet -tags webkit2_41 ./...; \
	else \
		cd desktop && go vet ./...; \
	fi
	cd desktop/frontend && npm run typecheck && npm run lint

# After `make desktop` on Linux: rename the binary for Releases and copy the
# .desktop template next to it for packaging.
.PHONY: desktop-linux-package
desktop-linux-package: desktop
	@test "$$(uname -s)" = Linux || (echo "desktop-linux-package only runs on Linux" && exit 1)
	@arch=$$(uname -m); \
	case "$$arch" in x86_64|amd64) goarch=amd64 ;; aarch64|arm64) goarch=arm64 ;; *) echo "unsupported arch $$arch"; exit 1 ;; esac; \
	src=desktop/build/bin/openbackup-desktop; \
	dst=desktop/build/bin/openbackup-desktop-linux-$$goarch; \
	cp "$$src" "$$dst"; \
	cp desktop/build/linux/openbackup-desktop.desktop desktop/build/bin/; \
	cp desktop/build/appicon.png desktop/build/bin/openbackup.png; \
	echo "packaged $$dst (+ .desktop + icon)"

.PHONY: dev
dev:
	@echo "server on :18200, dashboard on :5173 (proxying /api to the server)"
	@( trap 'kill %1 2>/dev/null' EXIT INT TERM; \
		go run -ldflags '$(LDFLAGS)' ./cmd/openbackup-server & \
		cd web && npm run dev )

.PHONY: run-server
run-server:
	OPENBACKUP_DATA_DIR=./data go run -ldflags '$(LDFLAGS)' ./cmd/openbackup-server

.PHONY: version
version:
	@echo $(VERSION)

.PHONY: bench
bench:
	go build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN)/openbackup ./cmd/openbackup
	go build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN)/openbackup-server ./cmd/openbackup-server
	python3 scripts/bench --agent $(BIN)/openbackup --server $(BIN)/openbackup-server

# ---------------------------------------------------------------------------
# Release
# ---------------------------------------------------------------------------

.PHONY: release
release: web
	@rm -rf dist
	@mkdir -p dist
	@for target in linux/amd64 linux/arm64 linux/arm darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do \
		os=$${target%/*}; arch=$${target#*/}; ext=""; \
		if [ "$$os" = "windows" ]; then ext=".exe"; fi; \
		echo "building openbackup-$$os-$$arch"; \
		GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' \
			-o dist/openbackup-$$os-$$arch$$ext ./cmd/openbackup || exit 1; \
		GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' \
			-o dist/openbackup-server-$$os-$$arch$$ext ./cmd/openbackup-server || exit 1; \
	done
	@cd dist && { sha256sum * > ../SHA256SUMS.tmp 2>/dev/null || shasum -a 256 * > ../SHA256SUMS.tmp; } && mv ../SHA256SUMS.tmp SHA256SUMS
	@echo "release binaries in ./dist"

.PHONY: docker
docker:
	docker build \
		--build-arg VERSION=$(VERSION) \
		--build-arg COMMIT=$(COMMIT) \
		--build-arg DATE=$(DATE) \
		-t foisalislambd/openbackup:$(VERSION) \
		-t foisalislambd/openbackup:$(BARE_VERSION) \
		-t foisalislambd/openbackup:latest .

.PHONY: clean
clean:
	rm -rf $(BIN) dist web/dist web/out web/.next
	rm -rf desktop/build/bin desktop/dist desktop/frontend/dist
	rm -rf $(WEB_DIST)
	mkdir -p $(WEB_DIST) desktop/frontend/dist
	@git checkout -- $(WEB_DIST)/.gitkeep desktop/frontend/dist/.gitkeep 2>/dev/null || { \
		printf '# Placeholder so //go:embed resolves in a fresh checkout.\n' > $(WEB_DIST)/.gitkeep; \
		printf '# Placeholder so //go:embed resolves in a fresh checkout.\n' > desktop/frontend/dist/.gitkeep; }

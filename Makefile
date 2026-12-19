VERSION ?= 0.5.0
MIN_CLIENT_VERSION ?= 0.4.0
RELEASE_NOTES ?= Per-slot isolation, mid-turn steering & queue, versioned updates
DEFAULT_SERVER_URL ?=

# Optional SSH deploy overrides (e.g. make release DEPLOY_HOST=user@your-server)
DEPLOY_HOST ?=
DEPLOY_DIR ?= /var/lib/agy-remote
DEPLOY_BIN ?= /usr/local/bin/agy-remote-server
SERVICE_NAME ?= agy-remote-server
LISTEN_ADDR ?= 127.0.0.1:8624

GO := $(shell command -v go 2>/dev/null || ([ -x "$$HOME/.local/go/bin/go" ] && echo "$$HOME/.local/go/bin/go") || echo go)

.PHONY: vet test build release deploy-server deploy-releases

vet:
	$(GO) vet ./...
	GOOS=linux GOARCH=amd64 $(GO) vet ./...
	GOOS=windows GOARCH=amd64 $(GO) vet ./cmd/agy-remote ./internal/client/... ./internal/proto/...

test:
	$(GO) test -v ./...

build:
	VERSION=$(VERSION) MIN_CLIENT_VERSION=$(MIN_CLIENT_VERSION) RELEASE_NOTES="$(RELEASE_NOTES)" DEFAULT_SERVER_URL="$(DEFAULT_SERVER_URL)" ./scripts/release.sh --no-deploy

release:
	VERSION=$(VERSION) MIN_CLIENT_VERSION=$(MIN_CLIENT_VERSION) RELEASE_NOTES="$(RELEASE_NOTES)" DEFAULT_SERVER_URL="$(DEFAULT_SERVER_URL)" DEPLOY_HOST="$(DEPLOY_HOST)" DEPLOY_DIR="$(DEPLOY_DIR)" DEPLOY_BIN="$(DEPLOY_BIN)" SERVICE_NAME="$(SERVICE_NAME)" LISTEN_ADDR="$(LISTEN_ADDR)" ./scripts/release.sh --deploy

deploy-server:
	@test -n "$(DEPLOY_HOST)" || (echo "Error: pass DEPLOY_HOST=user@your-server" >&2; exit 2)
	gzip -c dist/agy-remote-server-linux-amd64 | ssh "$(DEPLOY_HOST)" 'set -euo pipefail; gunzip > "$(DEPLOY_BIN).new" && chmod 755 "$(DEPLOY_BIN).new" && mv "$(DEPLOY_BIN).new" "$(DEPLOY_BIN)" && systemctl restart "$(SERVICE_NAME)" && sleep 1 && curl -sf "http://$(LISTEN_ADDR)/health"'

deploy-releases:
	@test -n "$(DEPLOY_HOST)" || (echo "Error: pass DEPLOY_HOST=user@your-server" >&2; exit 2)
	COPYFILE_DISABLE=1 tar -C dist -cJf - manifest.json agy-remote-windows-amd64.exe agy-remote-darwin-arm64 agy-remote-darwin-amd64 agy-remote-linux-amd64 | ssh "$(DEPLOY_HOST)" 'set -euo pipefail; mkdir -p "$(DEPLOY_DIR)/releases" && tar -xJf - -C "$(DEPLOY_DIR)/releases" && ls -lh "$(DEPLOY_DIR)/releases"'

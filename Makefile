GO ?= go
PNPM ?= pnpm
NPM ?= npm
BUF ?= buf
PROTO_PATH = PATH="$(CURDIR)/node_modules/.bin:$(shell $(GO) env GOPATH)/bin:$$PATH"
BOOT_AUDIT_PORT ?= 18222
BOOT_AUDIT_OUT ?= /tmp/aw-boot-audit
VENDOR_VERSION = $(shell node -p "require('./src/apps/client/vendor/dsh/VERSIONS.json').release")

.PHONY: help docker-up docker-down docker-prune docker-logs check fmt test test-race check-vendor check-vendor-replay check-boot e2e e2e-perf e2e-soak chaos audit drill-rollback v2-probe protocol protocol-check version-check build build-server build-connector build-client desktop-sidecar desktop-build dev dev-server dev-connector db-up db-down clean

help:
	@echo "make check           repo/Connect-PKCE checks + vendor integrity + budget gate + version + Go tests + TypeScript + protocol drift"
	@echo "make test            Go unit tests + TypeScript typecheck/tests"
	@echo "make test-race       Go tests with the race detector (WAYSTATION_TEST_DB_URL passes through)"
	@echo "make check-vendor    verify vendored DSH tree matches vendor/dsh/INTEGRITY.json (offline)"
	@echo "make check-vendor-replay  re-mirror DSH from npm into a temp dir, replay patches, verify (network; no repo writes)"
	@echo "make check-boot      production client build + Playwright boot audit (needs Chromium)"
	@echo "make e2e             Playwright integration suite (needs the isolated test stack)"
	@echo "make e2e-perf        seed a 10k-event session and measure first paint P50/P95"
	@echo "make e2e-soak        disconnect/reconnect soak (default 25 iterations)"
	@echo "make chaos           race/chaos regression (stop, reconnect, backfill, event audit)"
	@echo "make audit           read-only audit of the v2 event log invariants (test DB)"
	@echo "make drill-rollback  backup/restore drill against a scratch database"
	@echo "make protocol        regenerate the Protobuf Go/TS bindings"
	@echo "make build           build server, connector and web client"
	@echo "make desktop-sidecar build the Tauri Connector sidecar"
	@echo "make desktop-build   build the Tauri desktop app (needs Rust)"
	@echo "make dev-server      run the Go server locally (needs PG/Redis)"
	@echo "make dev-connector   run the Connector locally"
	@echo "make docker-up       one-command Docker Compose deployment (.env + build + health)"
	@echo "make docker-down     stop the Docker Compose deployment"
	@echo "make docker-prune    trim build cache and dangling images (keeps 3GB)"
	@echo "make db-up           start the development PostgreSQL/Redis"

docker-up:
	./deploy/quickstart.sh

docker-down:
	docker compose -f deploy/compose.yml --env-file .env down

# Redeploys grow the BuildKit cache fast; trim it to KEEP_BUILD_CACHE (default 3GB).
docker-prune:
	./deploy/prune-storage.sh

docker-logs:
	docker compose -f deploy/compose.yml --env-file .env logs -f waystation

check:
	python3 scripts/check_repo.py
	python3 scripts/test_artifact_manifest.py
	node scripts/check-connect-oauth.mjs
	@$(MAKE) check-vendor
	node scripts/test-build-budget.mjs
	@$(MAKE) version-check
	@$(MAKE) protocol-check
	@$(MAKE) test

test:
	$(GO) test ./src/services/server/...
	$(GO) test ./src/services/connector/...
	cd src/services/server && $(GO) vet ./...
	cd src/services/connector && $(GO) vet ./...
	$(PNPM) --filter @waystation/protocol-bindings check
	$(PNPM) --filter @waystation/client-core check
	$(PNPM) --filter @waystation/client check
	$(PNPM) --filter @waystation/client-core test
	$(PNPM) --filter @waystation/client test

# Go race detector tests. WAYSTATION_TEST_DB_URL (pointing at a disposable
# PostgreSQL database) and other test environment variables pass through from
# the caller's environment; the server tests isolate themselves in unique schemas.
test-race:
	$(GO) test -race ./src/services/server/...
	$(GO) test -race ./src/services/connector/...

# Offline final-tree check: recompute SHA-256 of every file under
# src/apps/client/vendor/dsh/{packages,web-shell} and compare with
# INTEGRITY.json. Fails on inline edits, missing files or extra files.
check-vendor:
	node scripts/check-vendor-integrity.mjs

# Network check: mirror the recorded DSH release from npm into a scratch
# directory, replay every patches/*.patch there, then verify the result against
# the committed INTEGRITY.json. Never writes into the repository.
check-vendor-replay:
	@set -eu; \
		tmp="$$(mktemp -d "$${TMPDIR:-/tmp}/aw-vendor-replay.XXXXXX")"; \
		trap 'rm -rf "$$tmp"' EXIT; \
		echo "[check-vendor-replay] mirroring DSH $(VENDOR_VERSION) into $$tmp"; \
		node scripts/vendor-dsh.mjs --version "$(VENDOR_VERSION)" --out "$$tmp"; \
		node scripts/check-vendor-integrity.mjs --dir "$$tmp" --manifest src/apps/client/vendor/dsh/INTEGRITY.json

# Production client build (budget gate enforced) followed by the Playwright
# boot audit against the script's own mock API. Needs Chromium:
#   pnpm exec playwright install chromium
check-boot:
	$(PNPM) --filter @waystation/client build
	node scripts/aw-boot-audit.mjs --dist src/apps/client/dist --port $(BOOT_AUDIT_PORT) --out $(BOOT_AUDIT_OUT) --timeout 20000

# V2 conversation-event Playwright suite (e2e/v2). Requires the isolated stack:
#   ./scripts/e2e-stack.sh reset
#   WAYSTATION_MOCK_HARNESS=1 ./scripts/e2e-stack.sh up
# global setup logs in, seeds the synthetic sessions and writes the storageState.
e2e:
	$(PNPM) exec playwright test

# Backup/restore drill against the isolated test stack: back up the QA database,
# restore it into a scratch database, boot a second Server against the restore
# and verify /readyz + v2 meta + login + catalog. Never touches production.
drill-rollback:
	./scripts/drill-rollback.sh

# Seed ~10 000 ConversationEvents (1667 complete turns) directly into the test
# database, then measure conversation first paint over 20 cold session opens.
# Writes e2e/artifacts/v2/long-history.json.
e2e-perf:
	node scripts/seed-v2-events.mjs
	$(PNPM) exec playwright test e2e/v2/long-history.spec.ts -g "first paint"
	@node -e 'const r=require("./e2e/artifacts/v2/long-history.json"); console.log("first-paint P50="+r.p50Ms+"ms P95="+r.p95Ms+"ms budget="+r.budgetMs+"ms n="+r.loads+" enforced="+r.nfr1BudgetEnforced)'

# Reconnect/resync soak: offline/online toggles against the running stack.
# SOAK_ITERATIONS=10 shortens a verification run (script default is 25).
e2e-soak:
	node scripts/soak-resync.mjs

# v2 chaos / race regression: stop-overtakes-send, reconnect mid-stream,
# back-to-back prompts; ends with the read-only event-log audit. Requires the
# isolated stack (scripts/e2e-stack.sh reset && up).
chaos:
	CHAOS_ITERATIONS=$${CHAOS_ITERATIONS:-5} node scripts/chaos-v2.mjs

# Read-only invariants audit of the v2 event log (test database by default).
# Production audit: E2E_ALLOW_DB=waystation make audit DB=waystation
audit:
	node scripts/audit-session-events.mjs --db $${DB:-waystation_v1}

# Developer probe for the v2 protocol (read path, or -write for send/approval/stop
# against a Connector running the deterministic mock harness).
v2-probe:
	$(GO) run ./src/services/server/cmd/v2probe $(ARGS)

fmt:
	gofmt -w src/services/server src/services/connector src/packages/protocol/gen/go
	cd src/packages/protocol && $(BUF) format -w

protocol:
	cd src/packages/protocol && $(PROTO_PATH) $(BUF) generate

version-check:
	python3 scripts/version.py --check
	python3 scripts/test_version.py

protocol-check:
	cd src/packages/protocol && $(PROTO_PATH) $(BUF) lint
	@cd src/packages/protocol && $(PROTO_PATH) $(BUF) generate >/dev/null
	@git diff --exit-code -- src/packages/protocol/gen >/dev/null || (echo "generated protocol code is stale; run make protocol" && exit 1)
	@echo "protocol bindings OK"

build: build-server build-connector build-client

build-server:
	mkdir -p bin
	$(GO) build -trimpath -o bin/waystation-server ./src/services/server/cmd/waystation-server

build-connector:
	mkdir -p bin
	$(GO) build -trimpath -o bin/waystation-connector ./src/services/connector/cmd/waystation-connector

build-client:
	$(PNPM) --filter @waystation/client build

desktop-sidecar:
	./scripts/build-sidecar.sh

desktop-build: desktop-sidecar build-client
	$(PNPM) --filter @waystation/desktop-shell build

dev-server:
	set -a; [ -f .env ] && . ./.env; set +a; $(GO) run ./src/services/server/cmd/waystation-server

dev-connector:
	set -a; [ -f .env ] && . ./.env; set +a; $(GO) run ./src/services/connector/cmd/waystation-connector

db-up:
	docker compose -f deploy/compose.dev.yml up -d postgres redis

db-down:
	docker compose -f deploy/compose.dev.yml down

clean:
	@echo "Nothing destructive here. Remove bin/, dist/, node_modules/ manually if needed."

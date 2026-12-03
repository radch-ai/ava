set shell := ["/bin/bash", "-euo", "pipefail", "-c"]

# Recipe arguments reach the shell as "$1", "$2", ... — never spliced into
# the script text, so an argument cannot inject commands.
set positional-arguments := true

allowed_services := "ava"
sqlc_services := "ava"

# Validate that a service name is in allowed_services. Used by service-arg recipes.
[private]
validate_service name:
    @test -n "$1" || { echo "Error: service name required. Allowed: {{ allowed_services }}"; exit 1; }
    @[[ " {{ allowed_services }} " == *" $1 "* ]] || { echo "Error: unknown service '$1'. Allowed: {{ allowed_services }}"; exit 1; }

# Fail with a friendly pointer to install-tools when a required CLI is missing.
[private]
require_tool tool:
    @command -v "{{ tool }}" >/dev/null 2>&1 || { echo "Error: '{{ tool }}' not found on PATH. Run 'just install-tools' first."; exit 1; }

# List available recipes
default:
    @just --list

## --- tools / codegen ---

# Install dev tools (sqlc, golang-migrate, goimports, tygo, golangci-lint) to ~/.local/bin.
install-tools:
    @mkdir -p ~/.local/bin
    GOBIN=~/.local/bin go install github.com/sqlc-dev/sqlc/cmd/sqlc@latest
    GOBIN=~/.local/bin go install -tags sqlite github.com/golang-migrate/migrate/v4/cmd/migrate@latest
    GOBIN=~/.local/bin go install golang.org/x/tools/cmd/goimports@latest
    GOBIN=~/.local/bin go install github.com/gzuidhof/tygo@latest
    @if ! command -v golangci-lint >/dev/null 2>&1; then \
        curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/master/install.sh | sh -s -- -b ~/.local/bin; \
    fi
    @echo "Tools installed. Ensure ~/.local/bin is in your PATH."

# Regenerate the sqlc db layer (backend/internal/queries + backend/internal/schema/migrations → backend/internal/db).
# Functional once queries land; sqlc rejects empty query paths.
# Gated into validate/build/test when they do.
sqlc-generate:
    @just require_tool sqlc
    @cd backend && sqlc generate

# Run sqlc-generate, but only for services that use it (see sqlc_services).
[private]
sqlc-generate-for service:
    @case " {{ sqlc_services }} " in *" $1 "*) just sqlc-generate ;; esac

# Regenerate the UI wire types from the Go contracts
# (backend/apitypes, gateway/wstypes → ui/web/src/lib/types/gen/,
# gitignored — regenerate, never edit).
typegen:
    @just require_tool tygo
    tygo generate

# Refresh the embedded models.dev snapshot (flat id -> context map).
vendor-model-catalog:
    @bin=$(command -v jq || command -v jaq) && test -n "$bin" && tmp=$(mktemp) && curl -fsSL https://models.dev/api.json | "$bin" -c 'reduce to_entries[] as $p ({}; reduce ($p.value.models // {} | to_entries[]) as $m (. ; if $m.value.limit.context and $m.value.limit.context > 0 and ((.[$m.key] // 10000000000) > $m.value.limit.context) then . + {($m.key): $m.value.limit.context} else . end))' > "$tmp" && mv "$tmp" backend/internal/modelcatalog/catalog.json
    @wc -c backend/internal/modelcatalog/catalog.json

# Regenerate the committed featured catalog snapshot from the curated
# manifest (backend/internal/api/catalog/featured.json →
# featured.snapshot.json) by resolving every reference against the
# official MCP Registry. Maintenance-only; ava embeds the result.
refresh-catalog:
    go build -o bin/catalog-refresh ./backend/cmd/catalog-refresh
    bin/catalog-refresh \
        -manifest backend/internal/api/catalog/featured.json \
        -output backend/internal/api/catalog/featured.snapshot.json

## --- build / run ---

# Build a service into ./bin. Usage: just build <service>
build service: (validate_service service) (sqlc-generate-for service)
    #!/usr/bin/env bash
    set -euo pipefail
    mkdir -p bin
    if [ "$1" != "ava" ]; then
        go build -o "bin/$1" "./cmd/$1"
        exit 0
    fi
    command -v bun >/dev/null || { echo "Error: bun not found on PATH"; exit 1; }
    [ -d ui/web/node_modules ] || { echo "Error: ui/web/node_modules missing - run 'bun install' in ui/web"; exit 1; }
    (cd ui/web && bun run build)
    go build -tags ava_webui -o "bin/$1" "./cmd/$1"

# Run a service in dev: `go run` (ava: `serve`, plus `bun run dev` in ui/web).
# Usage: just run-dev <service>. Uses :memory: unless AVA_DB is set.
run-dev service: (validate_service service) (sqlc-generate-for service)
    #!/usr/bin/env bash
    set -euo pipefail
    # Job control gives each job its own process group: go run and bun both
    # spawn children, so signals must reach the group, not just the leader.
    set -m
    args=()
    if [ "$1" = "ava" ]; then args=(serve); fi
    AVA_DB="${AVA_DB:-:memory:}" go run "./cmd/$1" "${args[@]}" &
    pid=$!
    ui_pid=""
    if [ "$1" = "ava" ]; then
        (cd ui/web && bun run dev) &
        ui_pid=$!
    fi
    cleanup() {
        kill -TERM -- "-$pid" 2>/dev/null || true
        [ -z "$ui_pid" ] || kill -TERM -- "-$ui_pid" 2>/dev/null || true
    }
    trap cleanup TERM INT
    code=0
    if [ -z "$ui_pid" ]; then
        wait "$pid" || code=$?
    else
        wait -n "$pid" "$ui_pid" || code=$?
    fi
    cleanup
    wait "$pid" 2>/dev/null || true
    [ -z "$ui_pid" ] || wait "$ui_pid" 2>/dev/null || true
    exit "$code"

# Build, then run a service: ava runs `web` with the packed UI, others plain.
# Usage: just run-preview <service>. Uses :memory: unless AVA_DB is set.
run-preview service: (build service)
    #!/usr/bin/env bash
    set -euo pipefail
    args=()
    if [ "$1" = "ava" ]; then args=(web); fi
    AVA_DB="${AVA_DB:-:memory:}" "./bin/$1" "${args[@]}" &
    pid=$!
    trap 'kill -TERM "$pid" 2>/dev/null || true' TERM INT
    code=0
    wait "$pid" || code=$?
    wait "$pid" 2>/dev/null || true
    exit "$code"

## --- test ---

# Run unit tests with race + coverage. Usage: just test <service> [test_path]
test service test_path="": (validate_service service) (sqlc-generate-for service)
    #!/usr/bin/env bash
    set -euo pipefail
    CGO_ENABLED=1 go test -race -coverprofile="coverage.$1.out" ${2:-./...}
    go tool cover -html="coverage.$1.out" -o "coverage.$1.html"
    echo "Coverage report: coverage.$1.html"

## --- migrate ---

# Run migrations via golang-migrate CLI (manual rollbacks; startup runs them
# embedded). Usage: just migrate-cli <up|down|version> [steps|all] — down
# needs a step count or 'all' (e.g. just migrate-cli down 1). Database:
# sqlite://$AVA_DB.
migrate-cli direction n="":
    @just require_tool migrate
    @test "$1" = "up" -o "$1" = "down" -o "$1" = "version" || { echo "Error: direction must be one of: up down version (got: $1)"; exit 1; }
    @test "$1" != "down" -o "${2:-}" != "" || { echo "Error: down needs a step count or 'all'. Usage: just migrate-cli down 1 | just migrate-cli down all"; exit 1; }
    @test -n "${AVA_DB:-}" || { echo "Error: AVA_DB is required"; exit 1; }
    @mkdir -p "$(dirname "$AVA_DB")"
    @step=""; if [ "${2:-}" = "all" ]; then step=-all; elif [ -n "${2:-}" ]; then step="${2:-}"; fi; migrate -database "sqlite://$AVA_DB" -path backend/internal/schema/migrations "$1" $step

## --- validate ---

# sqlc-generate → go mod tidy → golangci-lint --fix → go fmt → goimports.
validate:
    @just require_tool golangci-lint
    @just require_tool goimports
    @just sqlc-generate
    go mod tidy
    golangci-lint run --fix ./...
    go fmt ./...
    goimports -w -local github.com/radch-ai/ava .

## --- clean ---

# Remove root bin/ and coverage artifacts.
clean:
    @rm -rf bin
    @rm -f coverage.*

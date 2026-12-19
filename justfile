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

# Install dev tools (sqlc, goimports, tygo, golangci-lint) to ~/.local/bin.
install-tools:
    @mkdir -p ~/.local/bin
    GOBIN=~/.local/bin go install github.com/sqlc-dev/sqlc/cmd/sqlc@latest
    GOBIN=~/.local/bin go install golang.org/x/tools/cmd/goimports@latest
    GOBIN=~/.local/bin go install github.com/gzuidhof/tygo@latest
    @if ! command -v golangci-lint >/dev/null 2>&1; then \
        curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/master/install.sh | sh -s -- -b ~/.local/bin; \
    fi
    @echo "Tools installed. Ensure ~/.local/bin is in your PATH."

# Regenerate the sqlc db layer (gitignored) and the committed docs/schema.sql.
generate: sqlc-generate schema-generate

# Regenerate the sqlc db layer (backend/internal/queries + backend/internal/schema/migrations → backend/internal/db).
# Functional once queries land; sqlc rejects empty query paths.
# Gated into validate/build/test when they do.
[private]
sqlc-generate:
    @just require_tool sqlc
    @cd backend && sqlc generate

# Replay migrations into a scratch database and export its catalog.
[private]
schema-generate:
    go run ./backend/cmd/schema-snapshot -output docs/schema.sql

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

# Refresh the embedded models.dev snapshot (flat id -> {context, output} limits).
vendor-model-catalog:
    @bin=$(command -v jq || command -v jaq) && test -n "$bin" && tmp=$(mktemp) && curl -fsSL https://models.dev/api.json | "$bin" -c 'reduce to_entries[] as $p ({}; reduce ($p.value.models // {} | to_entries[]) as $m (. ; (.[$m.key] // {"context":0,"output":0}) as $prev | ($m.value.limit.context // 0) as $c | ($m.value.limit.output // 0) as $o | if ($c <= 0 and $o <= 0) then . else .[$m.key] = {"context": (if $c > 0 then (if $prev.context > 0 then ([$prev.context, $c] | min) else $c end) else $prev.context end), "output": (if $o > 0 then (if $prev.output > 0 then ([$prev.output, $o] | min) else $o end) else $prev.output end)} end))' > "$tmp" && mv "$tmp" backend/internal/modelcatalog/catalog.json
    @wc -c backend/internal/modelcatalog/catalog.json

# Regenerate the committed featured catalog snapshot from the curated
# manifest (backend/internal/api/catalog/featured.json →
# featured.snapshot.json) by resolving every reference against the
# official MCP Registry. Maintenance-only; ava embeds the result.
# A manifest entry's optional "title" fills the card's title when the registry publishes none; a published title always wins.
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
# ava starts with `-tags dev`, which adds the dev provider fixture.
# Usage: just run-dev <service>. Uses :memory: unless AVA_DB is set.
run-dev service: (validate_service service) (sqlc-generate-for service)
    #!/usr/bin/env bash
    set -euo pipefail
    # Job control gives each job its own process group: go run and bun both
    # spawn children, so signals must reach the group, not just the leader.
    set -m
    args=()
    if [ "$1" = "ava" ]; then args=(serve); fi
    AVA_DB="${AVA_DB:-:memory:}" go run -tags dev "./cmd/$1" "${args[@]}" &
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

# Opt-in real-runtime Memory acceptance (minutes long, several GB):
# builds the acceptance binary, drives a real browser through a
# private run root, and audits the vault. Never reuses dev state.
memory-acceptance:
    @exec bun ui/web/tests/e2e/memory/run.ts

## --- validate ---

# sqlc-generate → go mod tidy → golangci-lint --fix → go fmt → goimports.
validate:
    @just require_tool golangci-lint
    @just require_tool goimports
    @just sqlc-generate
    go mod tidy
    # The local memory runtime is Linux-only; its !linux stubs must still compile.
    GOOS=darwin go build ./backend/...
    GOOS=windows go build ./backend/...
    golangci-lint run --fix ./...
    go fmt ./...
    goimports -w -local github.com/radch-ai/ava .

## --- clean ---

# Remove root bin/ and coverage artifacts.
clean:
    @rm -rf bin
    @rm -f coverage.*

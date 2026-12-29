set shell := ["/bin/bash", "-euo", "pipefail", "-c"]

# Recipe arguments reach the shell as "$1", "$2", ... — never spliced into
# the script text, so an argument cannot inject commands.
set positional-arguments := true

# Fail with a friendly pointer to install-tools when a required CLI is missing.
[private]
require_tool tool:
    @command -v "{{ tool }}" >/dev/null 2>&1 || { echo "Error: '{{ tool }}' not found on PATH. Run 'just install-tools' first."; exit 1; }

# List available recipes
default:
    @just --list

## --- tools / codegen ---

# Install pinned, checksum-verified Process Compose into ~/.local/bin.
[private]
install-process-compose:
    #!/usr/bin/env bash
    set -euo pipefail
    version=1.130.0
    case "$(uname -m)" in
        x86_64) arch=amd64 ;;
        arm64|aarch64) arch=arm64 ;;
        *) echo "Error: Process Compose does not support architecture $(uname -m)." >&2; exit 1 ;;
    esac
    base="https://github.com/F1bonacc1/process-compose/releases/download/v${version}"
    file="process-compose_$(uname -s | tr '[:upper:]' '[:lower:]')_${arch}.tar.gz"
    tmp=$(mktemp -d)
    trap 'rm -rf -- "$tmp"' EXIT
    curl -fsSL --retry 2 -o "$tmp/$file" "$base/$file"
    curl -fsSL --retry 2 -o "$tmp/checksums.txt" "$base/process-compose_checksums.txt"
    (cd "$tmp" && grep " $file\$" checksums.txt | { if command -v sha256sum >/dev/null; then sha256sum -c -; else shasum -a 256 -c -; fi; })
    tar -xzf "$tmp/$file" -C "$tmp" process-compose
    mkdir -p "$HOME/.local/bin"
    install -m 0755 "$tmp/process-compose" "$HOME/.local/bin/process-compose"
    echo "Installed Process Compose v${version} to $HOME/.local/bin/process-compose"

# Install dev tools (sqlc, goimports, tygo, process-compose, golangci-lint) to ~/.local/bin.
install-tools: install-process-compose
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

# Regenerate the UI wire types from the Go contracts
# (backend/apitypes, gateway/wstypes → ui/web/src/lib/types/gen/,
# gitignored — regenerate, never edit).
typegen:
    @just require_tool tygo
    tygo generate

# Refresh the embedded models.dev snapshot (id -> {context, output} limits, provider -> api + model ids).
vendor-model-catalog:
    @bin=$(command -v jq || command -v jaq) && test -n "$bin" && tmp=$(mktemp) && curl -fsSL https://models.dev/api.json | "$bin" -c '{limits: (reduce to_entries[] as $p ({}; reduce ($p.value.models // {} | to_entries[]) as $m (. ; (.[$m.key] // {"context":0,"output":0}) as $prev | ($m.value.limit.context // 0) as $c | ($m.value.limit.output // 0) as $o | if ($c <= 0 and $o <= 0) then . else .[$m.key] = {"context": (if $c > 0 then (if $prev.context > 0 then ([$prev.context, $c] | min) else $c end) else $prev.context end), "output": (if $o > 0 then (if $prev.output > 0 then ([$prev.output, $o] | min) else $o end) else $prev.output end)} end))), providers: (reduce to_entries[] as $p ({}; ($p.value.api // "") as $a | ($p.value.models // {} | keys) as $ids | if ($a != "" and ($ids | length) > 0) then .[$p.key] = {api: $a, models: $ids} else . end))}' > "$tmp" && mv "$tmp" backend/internal/modelcatalog/catalog.json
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

# Build a Go command into ./bin, or build just the frontend with web-ui.
build target:
    #!/usr/bin/env bash
    set -euo pipefail
    if [[ "$1" != "web-ui" ]]; then
        if [[ -z "$1" || "$1" == . || "$1" == .. || "$1" == */* || ! -d "./cmd/$1" ]]; then
            echo "Error: unknown build target '$1'. Expected web-ui or a command in ./cmd." >&2
            exit 1
        fi
    fi
    if [[ "$1" == "web-ui" ]]; then
        command -v bun >/dev/null || { echo "Error: bun not found on PATH"; exit 1; }
        [ -d ui/web/node_modules ] || { echo "Error: ui/web/node_modules missing - run 'bun install' in ui/web"; exit 1; }
        cd ui/web
        exec bun run build
    fi
    mkdir -p bin
    if [[ "$1" == "ava" ]]; then
        just sqlc-generate
        just build web-ui
        exec go build -tags ava_webui -o bin/ava ./cmd/ava
    fi
    exec go build -o "bin/$1" "./cmd/$1"

# Run the dev stack under Process Compose: ava (`go run -tags dev`, plus
# Vite in ui/web). Process Compose loads repo .env, supplies the :memory:
# default unless AVA_DB is set in the shell or .env, and generates a fresh
# master key and UI token per run when unset.
run-dev: sqlc-generate
    @just require_tool process-compose
    exec process-compose up -f process-compose.yaml --tui=false --no-server

# Build, then run ava's web mode with the packed UI. Uses :memory: unless AVA_DB is set.
run-preview: (build "ava")
    AVA_DB="${AVA_DB:-:memory:}" exec ./bin/ava web

# Run the native client with the shared web frontend.
tauri-dev:
    cd ui/web && exec bun run --bun tauri dev

# Package the native client with the shared web frontend.
tauri-build:
    cd ui/web && exec bun run --bun tauri build --bundles app

## --- test ---

# Run unit tests with race + coverage. Usage: just test [test_path]
test test_path="./...": sqlc-generate
    CGO_ENABLED=1 go test -race -coverprofile="coverage.out" "$1"
    go tool cover -html="coverage.out" -o "coverage.html"
    @echo "Coverage report: coverage.html"

# Run UI unit tests, then the owned real e2e stack.
test-ui:
    @just test-ui-unit
    @just test-ui-e2e

# Run backend-free UI unit tests only.
test-ui-unit:
    cd ui/web && bun --no-env-file run test:unit

# Run Playwright only against the owned real e2e stack.
test-ui-e2e: sqlc-generate
    @just require_tool process-compose
    exec process-compose up -f ui/web/tests/e2e/fixtures/process-compose.yaml --tui=false --no-server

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

# Check formatting, compilation, and lints for the native client.
tauri-check:
    cd ui/tauri && cargo fmt --check
    cd ui/tauri && cargo check
    cd ui/tauri && cargo clippy --all-targets

## --- clean ---

# Remove root bin/ and coverage artifacts.
clean:
    @rm -rf bin
    @rm -f coverage.*

#!/bin/sh
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
OUT_DIR="${OUT_DIR:-$ROOT/dist}"
VERSION="${VERSION:-1.0.0}"
GO_BIN="${GO_BIN:-go}"
mkdir -p "$OUT_DIR"

if ! command -v "$GO_BIN" >/dev/null 2>&1; then
    echo "Go is required to build the service binary (Go 1.22+)." >&2
    exit 1
fi

python3 "$ROOT/scripts/generate-icons.py" "$ROOT/deploy/fnos"

for target in "amd64:x86_64" "arm64:arm64"; do
    goarch=${target%%:*}
    pkgarch=${target#*:}
    stage=$(mktemp -d "${TMPDIR:-/tmp}/wan-failover-${goarch}.XXXXXX")
    trap 'rm -rf "$stage"' EXIT HUP INT TERM
    mkdir -p "$stage/bin"
    cp -R "$ROOT/deploy/fnos/." "$stage/"
    sed "s/^arch = .*/arch = ${pkgarch}/; s/^version = .*/version = ${VERSION}/" "$ROOT/deploy/fnos/manifest" >"$stage/manifest"
    chmod 0755 "$stage/cmd/main"
    (cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH="$goarch" "$GO_BIN" build -trimpath -ldflags="-s -w" -o "$stage/bin/wan-failover" .)
    chmod 0755 "$stage/bin/wan-failover"
    output="$OUT_DIR/wan-failover-${goarch}.fpk"
    rm -f "$output"
    tar -czf "$output" -C "$stage" manifest config cmd app bin ICON.PNG ICON_256.PNG
    echo "Created $output"
    rm -rf "$stage"
    trap - EXIT HUP INT TERM
done

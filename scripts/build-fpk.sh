#!/bin/sh
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
OUT_DIR="${OUT_DIR:-$ROOT/dist}"
VERSION="${VERSION:-1.0.0}"
GO_BIN="${GO_BIN:-go}"
FNPACK_VERSION=1.3.3
STAGE=""
umask 077
TOOL_DIR=$(mktemp -d "${TMPDIR:-/tmp}/wan-failover-fnpack.XXXXXX")

cleanup() {
    if [ -n "$STAGE" ]; then
        rm -rf "$STAGE"
    fi
    rm -rf "$TOOL_DIR"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

mkdir -p "$OUT_DIR"
OUT_DIR=$(CDPATH= cd -- "$OUT_DIR" && pwd)

if ! command -v "$GO_BIN" >/dev/null 2>&1; then
    echo "Go is required to build the service binary (Go 1.22+)." >&2
    exit 1
fi

sha256_file() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$1" | awk '{print $1}'
    else
        echo "sha256sum or shasum is required to verify fnpack." >&2
        return 1
    fi
}

FNPACK="${FNPACK_BIN:-}"
if [ -z "$FNPACK" ]; then
    FNPACK=$(command -v fnpack || true)
fi
if [ -z "$FNPACK" ]; then
    case "$(uname -s):$(uname -m)" in
        Linux:x86_64)
            FNPACK_ASSET=linux-amd64
            FNPACK_SHA256=1464d6aa9b995ebecb263c5ec60f0f4a7cbf45e0ce887836755fd65abd647d1e
            ;;
        Linux:aarch64|Linux:arm64)
            FNPACK_ASSET=linux-arm
            FNPACK_SHA256=213c05a3df07ff881110d9f227926cd2d19601fc4f621815e673bd9ec0ff9373
            ;;
        Darwin:arm64)
            FNPACK_ASSET=darwin-arm64
            FNPACK_SHA256=2f933c55ec1bdd1f18aa175ce916cb571ae021f18a6d137edfdd7e8333877648
            ;;
        *)
            echo "fnpack is not installed for this host. Install fnpack $FNPACK_VERSION or set FNPACK_BIN." >&2
            exit 1
            ;;
    esac
    FNPACK="$TOOL_DIR/fnpack"
    curl -fsSL --retry 3 "https://static2.fnnas.com/fnpack/fnpack-${FNPACK_VERSION}-${FNPACK_ASSET}" -o "$FNPACK"
    actual_sha256=$(sha256_file "$FNPACK")
    if [ "$actual_sha256" != "$FNPACK_SHA256" ]; then
        echo "fnpack checksum verification failed: $actual_sha256" >&2
        exit 1
    fi
    chmod 0755 "$FNPACK"
fi
if [ ! -x "$FNPACK" ]; then
    echo "fnpack is not executable: $FNPACK" >&2
    exit 1
fi
"$FNPACK" --help >/dev/null

FNOS_DEV_KEY="${FNOS_DEV_KEY:-}"
FNOS_DEV_CERT="${FNOS_DEV_CERT:-}"
SIGNED=false
if [ -n "$FNOS_DEV_KEY" ] && [ -n "$FNOS_DEV_CERT" ]; then
    SIGNED=true
    KEY_FILE="$TOOL_DIR/developer.key"
    CERT_FILE="$TOOL_DIR/developer.crt"
    printf '%s\n' "$FNOS_DEV_KEY" >"$KEY_FILE"
    printf '%s\n' "$FNOS_DEV_CERT" >"$CERT_FILE"
    chmod 0600 "$KEY_FILE" "$CERT_FILE"
elif [ -n "$FNOS_DEV_KEY" ] || [ -n "$FNOS_DEV_CERT" ]; then
    echo "Both FNOS_DEV_KEY and FNOS_DEV_CERT must be provided to sign packages." >&2
    exit 1
fi

case "$VERSION" in
    v*) VERSION=${VERSION#v} ;;
esac
case "$VERSION" in
    ""|*[!0-9A-Za-z.+-]*)
        echo "Invalid package version: $VERSION" >&2
        exit 1
        ;;
esac

python3 "$ROOT/scripts/generate-icons.py" "$ROOT/deploy/fnos"
rm -f \
    "$OUT_DIR/wan-failover-amd64.fpk" \
    "$OUT_DIR/wan-failover-arm64.fpk" \
    "$OUT_DIR/wan-failover-amd64-unsigned.fpk" \
    "$OUT_DIR/wan-failover-arm64-unsigned.fpk"

for target in "amd64:x86" "arm64:arm"; do
    goarch=${target%%:*}
    platform=${target#*:}
    STAGE=$(mktemp -d "${TMPDIR:-/tmp}/wan-failover-${goarch}.XXXXXX")
    cp -R "$ROOT/deploy/fnos/." "$STAGE/"
    mkdir -p "$STAGE/app/bin" "$STAGE/wizard"
    sed "s/^version=.*/version=${VERSION}/; s/^platform=.*/platform=${platform}/" \
        "$ROOT/deploy/fnos/manifest" >"$STAGE/manifest"
    for script in "$STAGE"/cmd/*; do
        chmod 0755 "$script"
    done
    (
        cd "$ROOT"
        CGO_ENABLED=0 GOOS=linux GOARCH="$goarch" "$GO_BIN" build -trimpath -ldflags="-s -w" \
            -o "$STAGE/app/bin/wan-failover" .
    )
    chmod 0755 "$STAGE/app/bin/wan-failover"

    rm -f "$OUT_DIR/wan-failover.fpk"
    (cd "$OUT_DIR" && "$FNPACK" build --nosign --directory "$STAGE")
    if [ ! -f "$OUT_DIR/wan-failover.fpk" ]; then
        echo "fnpack did not create the expected unsigned package." >&2
        exit 1
    fi
    unsigned_output="$OUT_DIR/wan-failover-${goarch}-unsigned.fpk"
    mv "$OUT_DIR/wan-failover.fpk" "$unsigned_output"
    echo "Created $unsigned_output (version $VERSION, platform $platform)"

    if [ "$SIGNED" = "true" ]; then
        (cd "$OUT_DIR" && "$FNPACK" build --directory "$STAGE" --key "$KEY_FILE" --cert "$CERT_FILE")
        if [ ! -f "$OUT_DIR/wan-failover.fpk" ]; then
            echo "fnpack did not create the expected signed package." >&2
            exit 1
        fi
        output="$OUT_DIR/wan-failover-${goarch}.fpk"
        mv "$OUT_DIR/wan-failover.fpk" "$output"
        echo "Created $output (version $VERSION, platform $platform)"
    fi

    rm -rf "$STAGE"
    STAGE=""
done

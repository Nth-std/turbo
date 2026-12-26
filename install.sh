#!/bin/sh
# turbo — terminal download accelerator. One-line installer:
#   curl -fsSL https://raw.githubusercontent.com/Nth-std/turbo/main/install.sh | sh
set -eu

REPO="${TURBO_REPO:-Nth-std/turbo}"
OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"

case "$OS" in
	darwin|linux) ;;
	*) echo "turbo installer: unsupported OS '$OS'" >&2; exit 1 ;;
esac
case "$ARCH" in
	arm64|aarch64) ARCH=arm64 ;;
	x86_64|amd64)  ARCH=amd64 ;;
	*) echo "turbo installer: unsupported arch '$ARCH'" >&2; exit 1 ;;
esac

ASSET="turbo-$OS-$ARCH.tar.gz"
URL="https://github.com/$REPO/releases/latest/download/$ASSET"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

echo "==> downloading $URL"
curl -fsSL "$URL" -o "$TMP/turbo.tar.gz"
tar -xzf "$TMP/turbo.tar.gz" -C "$TMP"

DEST="${TURBO_PREFIX:-/usr/local/bin}"
if [ ! -d "$DEST" ]; then
	mkdir -p "$DEST" 2>/dev/null || DEST="$HOME/.local/bin"
fi
if [ ! -w "$DEST" ]; then
	DEST="$HOME/.local/bin"
	mkdir -p "$DEST"
fi

install -m 0755 "$TMP/turbo" "$DEST/turbo"
echo "==> installed to $DEST/turbo"
"$DEST/turbo" version

case ":$PATH:" in
	*":$DEST:"*) ;;
	*) echo "" && echo "add to your shell rc:  export PATH=\"$DEST:\$PATH\"" ;;
esac

echo ""
echo "optional next steps:"
echo "  turbo install-shims   # accelerate curl/wget for your shell and agents"
echo "  turbo serve           # daemon: cache (instant repeats) + download queue"

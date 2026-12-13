#!/bin/sh
# Download and verify the official GoReleaser binary (works in CI and locally).
#
# Uses only the prebuilt binary from the official release, not go install: go install recompiles
# every time, which is slow and depends on a network module proxy.
#
# Environment variables:
#   GORELEASER_VERSION      version, default v2.5.1
#   GORELEASER_SHA256       sha256 of the matching package (required; see official checksums.txt)
#   GORELEASER_SHA256_ARM64 sha256 on arm64 machines (optional; defaults to the x86_64 value)
#   GORELEASER_INSTALL_DIR  install directory, default /usr/local/bin
#
# Usage:
#   GORELEASER_SHA256=<sha256> ./scripts/install-goreleaser.sh
#
# The sha256 for v2.5.1 comes from the official checksums.txt:
#   https://github.com/goreleaser/goreleaser/releases/download/v2.5.1/checksums.txt

set -eu

VERSION="${GORELEASER_VERSION:-v2.5.1}"
SHA256="${GORELEASER_SHA256:-}"
SHA256_ARM64="${GORELEASER_SHA256_ARM64:-}"
INSTALL_DIR="${GORELEASER_INSTALL_DIR:-/usr/local/bin}"

if [ -z "$SHA256" ]; then
	echo "install-goreleaser: GORELEASER_SHA256 is required (value from the official checksums.txt)" >&2
	exit 1
fi

if ! command -v curl >/dev/null 2>&1; then
	echo "install-goreleaser: curl not found; please install it first" >&2
	exit 1
fi

ARCH="$(uname -m)"
case "$ARCH" in
x86_64 | amd64)
	PKG="goreleaser_Linux_x86_64.tar.gz"
	;;
aarch64 | arm64)
	PKG="goreleaser_Linux_arm64.tar.gz"
	SHA256="${SHA256_ARM64:-$SHA256}"
	;;
*)
	echo "install-goreleaser: unsupported architecture $ARCH" >&2
	exit 1
	;;
esac

URL="https://github.com/goreleaser/goreleaser/releases/download/${VERSION}/${PKG}"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

echo "Downloading goreleaser ${VERSION} (${ARCH}): ${URL}"
curl -fsSL -o "${TMP}/${PKG}" "${URL}"

# Verify sha256: the official checksums.txt is in the same release directory.
echo "${SHA256}  ${TMP}/${PKG}" | sha256sum -c -

tar -xzf "${TMP}/${PKG}" -C "${TMP}" goreleaser
mkdir -p "$INSTALL_DIR"
install -m 0755 "${TMP}/goreleaser" "${INSTALL_DIR}/goreleaser"

"${INSTALL_DIR}/goreleaser" --version

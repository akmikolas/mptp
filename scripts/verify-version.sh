#!/bin/sh
# Verify the version in the build artifact was really injected by ldflags -X.
#
# Called by GoReleaser builds[].hooks.post (see .goreleaser.yaml):
#   verify-version.sh <absolute path to binary>
#
# Environment variables (injected by templates in .goreleaser.yaml):
#   MPTP_EXPECTED_VERSION  version expected in the artifact
#   MPTP_TARGET_OS         target platform OS (e.g. linux)
#   MPTP_TARGET_ARCH       target platform architecture (e.g. amd64)
#
# Non-zero exit means verification failed -- GoReleaser aborts the whole release pipeline,
# preventing binaries with a wrong version from reaching a GitHub Release.

set -eu

BIN="${1:-}"
EXPECTED="${MPTP_EXPECTED_VERSION:-}"
TARGET_OS="${MPTP_TARGET_OS:-}"
TARGET_ARCH="${MPTP_TARGET_ARCH:-}"

if [ -z "$BIN" ]; then
	echo "verify-version: missing binary path argument" >&2
	exit 1
fi

if [ ! -x "$BIN" ]; then
	echo "verify-version: artifact missing or not executable: $BIN" >&2
	exit 1
fi

# Cross-compiled artifacts cannot run here, so only verify the native-target one.
if [ -n "$TARGET_OS" ] && [ -n "$TARGET_ARCH" ]; then
	HOST_OS="$(go env GOOS)"
	HOST_ARCH="$(go env GOARCH)"
	if [ "$TARGET_OS" != "$HOST_OS" ] || [ "$TARGET_ARCH" != "$HOST_ARCH" ]; then
		echo "verify-version: skipping $TARGET_OS/$TARGET_ARCH (cross-compiled artifact, cannot execute here)"
		exit 0
	fi
fi

OUT="$("$BIN" version)"
echo "verify-version: $OUT"

if [ -z "$EXPECTED" ]; then
	echo "verify-version: MPTP_EXPECTED_VERSION not set; basic check only (artifact is executable)" >&2
	exit 0
fi

case "$OUT" in
*"$EXPECTED"*)
	echo "verify-version: version injection verified (expected $EXPECTED)"
	;;
*)
	echo "verify-version: version injection check failed; expected to contain '$EXPECTED', got '$OUT'" >&2
	exit 1
	;;
esac

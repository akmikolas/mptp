#!/bin/sh
# 下载并校验官方 GoReleaser 二进制（CI 和本地都能用）。
#
# 只用官方 release 的预编译二进制，不走 go install：go install 每次都会重新
# 编译，慢而且依赖网络上的 module proxy。
#
# 环境变量：
#   GORELEASER_VERSION      版本号，默认 v2.5.1
#   GORELEASER_SHA256       对应安装包的 sha256（必填，见官方 checksums.txt）
#   GORELEASER_SHA256_ARM64 arm64 机器上的 sha64（可选，缺省用 x86_64 的值）
#   GORELEASER_INSTALL_DIR  安装目录，默认 /usr/local/bin
#
# 用法：
#   GORELEASER_SHA256=<sha256> ./scripts/install-goreleaser.sh
#
# v2.5.1 的 sha256 取自官方 checksums.txt：
#   https://github.com/goreleaser/goreleaser/releases/download/v2.5.1/checksums.txt

set -eu

VERSION="${GORELEASER_VERSION:-v2.5.1}"
SHA256="${GORELEASER_SHA256:-}"
SHA256_ARM64="${GORELEASER_SHA256_ARM64:-}"
INSTALL_DIR="${GORELEASER_INSTALL_DIR:-/usr/local/bin}"

if [ -z "$SHA256" ]; then
	echo "install-goreleaser: 必须提供 GORELEASER_SHA256（官方 checksums.txt 里的值）" >&2
	exit 1
fi

if ! command -v curl >/dev/null 2>&1; then
	echo "install-goreleaser: 找不到 curl，请先安装" >&2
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
	echo "install-goreleaser: 不支持的架构 $ARCH" >&2
	exit 1
	;;
esac

URL="https://github.com/goreleaser/goreleaser/releases/download/${VERSION}/${PKG}"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

echo "下载 goreleaser ${VERSION} (${ARCH}): ${URL}"
curl -fsSL -o "${TMP}/${PKG}" "${URL}"

# 校验 sha256：官方 checksums.txt 在同一个 release 目录下。
echo "${SHA256}  ${TMP}/${PKG}" | sha256sum -c -

tar -xzf "${TMP}/${PKG}" -C "${TMP}" goreleaser
mkdir -p "$INSTALL_DIR"
install -m 0755 "${TMP}/goreleaser" "${INSTALL_DIR}/goreleaser"

"${INSTALL_DIR}/goreleaser" --version

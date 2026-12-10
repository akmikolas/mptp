#!/bin/sh
# 校验构建产物里的版本号确实被 ldflags 的 -X 注入过。
#
# 由 GoReleaser 的 builds[].hooks.post 调用（见 .goreleaser.yaml）：
#   verify-version.sh <二进制绝对路径>
#
# 环境变量（由 .goreleaser.yaml 的模板注入）：
#   MPTP_EXPECTED_VERSION  期望出现在产物里的版本号
#   MPTP_TARGET_OS         目标平台 OS（如 linux）
#   MPTP_TARGET_ARCH       目标平台架构（如 amd64）
#
# 退出码非 0 表示校验失败 —— GoReleaser 会因此中止整个发布流水线，
# 避免把版本号错误的二进制发到 GitLab Release 上。

set -eu

BIN="${1:-}"
EXPECTED="${MPTP_EXPECTED_VERSION:-}"
TARGET_OS="${MPTP_TARGET_OS:-}"
TARGET_ARCH="${MPTP_TARGET_ARCH:-}"

if [ -z "$BIN" ]; then
	echo "verify-version: 缺少二进制路径参数" >&2
	exit 1
fi

if [ ! -x "$BIN" ]; then
	echo "verify-version: 产物不存在或不可执行: $BIN" >&2
	exit 1
fi

# 交叉编译的产物在本机跑不起来，只校验“本机目标”那一份产物。
if [ -n "$TARGET_OS" ] && [ -n "$TARGET_ARCH" ]; then
	HOST_OS="$(go env GOOS)"
	HOST_ARCH="$(go env GOARCH)"
	if [ "$TARGET_OS" != "$HOST_OS" ] || [ "$TARGET_ARCH" != "$HOST_ARCH" ]; then
		echo "verify-version: 跳过 $TARGET_OS/$TARGET_ARCH（交叉编译产物，本机无法执行）"
		exit 0
	fi
fi

OUT="$("$BIN" version)"
echo "verify-version: $OUT"

if [ -z "$EXPECTED" ]; then
	echo "verify-version: 未提供 MPTP_EXPECTED_VERSION，只做基本检查（产物可执行）" >&2
	exit 0
fi

case "$OUT" in
*"$EXPECTED"*)
	echo "verify-version: 版本注入校验通过（期望 $EXPECTED）"
	;;
*)
	echo "verify-version: 版本注入校验失败，期望包含 '$EXPECTED'，实际输出 '$OUT'" >&2
	exit 1
	;;
esac

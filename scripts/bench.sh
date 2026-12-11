#!/usr/bin/env bash
# 实测脚本：测一条已经跑起来的隧道的吞吐与时延。
#
# 在**中继**上执行（业务监听端口在本机）。脚本只做测量，不改任何配置。
#
# 用法:
#   scripts/bench.sh <要下载的 URL> [中继 metrics 地址] [并发数]
#
# 例:
#   scripts/bench.sh http://127.0.0.1:19200/big.bin
#   scripts/bench.sh http://127.0.0.1:19200/big.bin http://127.0.0.1:9911 8
#
# 并发数大于 1 时会同时开多条连接：每条连接摊到不同通道上，所以吞吐是通道池
# 的总和；并发数为 1 时看的是单条连接能跑多快。
#
# 吞吐按**实际下载的字节数**算，所以 URL 指向多大就下多大，不用事先知道大小。

set -euo pipefail

URL="${1:-}"
METRICS="${2:-http://127.0.0.1:9911}"
CONCURRENCY="${3:-1}"

if [[ -z "$URL" ]]; then
	echo "用法: scripts/bench.sh <要下载的 URL> [metrics 地址] [并发数]" >&2
	exit 2
fi
if [[ ! "$URL" =~ ^https?:// ]]; then
	URL="http://$URL"
fi
if [[ ! "$METRICS" =~ ^https?:// ]]; then
	METRICS="http://$METRICS"
fi

command -v curl >/dev/null || { echo "需要 curl" >&2; exit 1; }

# 从 metrics 里取一个指标的总和（每通道一个样本时用来算总量）。
metric_sum() {
	local name="$1"
	curl -s --max-time 10 "$METRICS/metrics" 2>/dev/null \
		| grep -E "^${name}(\{| )" \
		| awk '{s+=$NF} END {if (NR==0) print "-"; else printf "%d", s}'
}

# 从 metrics 里取一个指标的中位数（多通道时比单值更有代表性）。
metric() {
	local name="$1"
	local fmt="${2:-%.2f}"
	curl -s --max-time 10 "$METRICS/metrics" 2>/dev/null \
		| grep -E "^${name}(\{| )" \
		| awk '{print $NF}' \
		| sort -g \
		| awk -v fmt="$fmt" '{v[NR]=$1} END {if (NR==0) print "-"; else printf fmt, v[int((NR+1)/2)]}'
}

echo "目标      : $URL"
echo "metrics   : $METRICS"
echo "并发连接  : $CONCURRENCY"
echo

# 热身一次：确认隧道是通的，也把 TCP 慢启动过去。用 HEAD：不下载正文，
# 否则在慢链路上光热身就要几十秒。
if ! curl -s -I -o /dev/null --max-time 60 "$URL"; then
	echo "热身请求失败：隧道可能没通。先看 mptp client 的日志。" >&2
	exit 1
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# 下载期间持续采样指标：等下载结束再采，通道上的流早就结束了，看不出分布。
( for _ in $(seq 1 400); do
	curl -s --max-time 5 "$METRICS/metrics" 2>/dev/null | grep -E '^mptp_(channel_streams|channels_healthy)' >>"$tmp/samples" || true
	sleep 0.25
done ) &
sampler=$!

start=$(date +%s.%N)
curl_pids=()
for i in $(seq 1 "$CONCURRENCY"); do
	curl -s -o "$tmp/body.$i" --max-time 900 "$URL" &
	curl_pids+=($!)
done
# 只等这几个 curl：不带参数的 wait 会把采样器也算进去，白等它跑完。
for p in "${curl_pids[@]}"; do
	wait "$p"
done
end=$(date +%s.%N)
kill "$sampler" 2>/dev/null || true

bytes=$(cat "$tmp"/body.* 2>/dev/null | wc -c)
elapsed=$(echo "$end - $start" | bc)
mbps=$(echo "scale=1; $bytes * 8 / 1000000 / $elapsed" | bc)

echo "── 实测 ──────────────────────────────────────────"
printf "下载      : %.1f MiB\n" "$(echo "scale=1; $bytes / 1048576" | bc)"
printf "耗时      : %.2f s\n" "$elapsed"
printf "总吞吐    : %.1f Mbps\n" "$mbps"
if [[ "$CONCURRENCY" -gt 1 ]]; then
	printf "单条连接  : %.1f Mbps\n" "$(echo "scale=1; $mbps / $CONCURRENCY" | bc)"
fi
echo
echo "── 通道状态（中继侧）───────────────────────────────"
printf "健康通道  : %s\n" "$(metric 'mptp_channels_healthy' '%d')"
printf "已接通道  : %s\n" "$(metric 'mptp_channel_accepted_total' '%d')"
printf "通道 RTT  : %s ms\n" "$(metric 'mptp_channel_rtt_ms')"
printf "通道速率  : %s Mbps\n" "$(metric 'mptp_channel_rate_mbps')"
printf "条带宽度  : %s\n" "$(metric 'mptp_stripe_width' '%d')"
printf "丢弃慢通道: %s\n" "$(metric 'mptp_channel_slow_dropped_total' '%d')"
printf "在跑的流  : %s（每通道 %s）\n" "$(metric_sum 'mptp_channel_streams')" "$(metric 'mptp_channel_streams' '%d')"
printf "业务连接数: %s\n" "$(metric 'mptp_user_conns_total' '%d')"
if [[ -s "$tmp/samples" ]]; then
	# 每通道流数的分布：这是判断「连接有没有摊到不同通道」的直接证据。
	# 一次采样是一组（每通道一行），以 healthy 行结尾，所以按 healthy 分组。
	printf "下载期间  : %s\n" "$(awk '
		/^mptp_channel_streams/ {
			match($0, /id="[0-9]+"/)
			id = substr($0, RSTART + 4, RLENGTH - 5)
			s[id] = $NF + 0
			next
		}
		/^mptp_channels_healthy/ {
			sum = 0
			busy = 0
			for (k in s) {
				sum += s[k]
				if (s[k] > 0) busy++
			}
			if (sum > maxSum) maxSum = sum
			if (busy > maxBusy) maxBusy = busy
			delete s
			next
		}
		END { printf "通道上的流最多 %d 条，摊在最多 %d 条通道上", maxSum + 0, maxBusy + 0 }
	' "$tmp/samples")"
	printf "原始样本  : %s\n" "$(head -3 "$tmp/samples" | tr '\n' ' ')"
fi
echo
echo "对照：frp 在同样线路上实测 2.5-3 Mbps；mptp 单流 60 Mbps、4 并发 76 Mbps。"

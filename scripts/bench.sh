#!/usr/bin/env bash
# Measurement script: measures throughput and latency of an already running tunnel.
#
# Run it on the **relay** (the service listener port is local). It only measures and changes no config.
#
# Usage:
#   scripts/bench.sh <URL to download> [relay metrics address] [concurrency]
#
# Example:
#   scripts/bench.sh http://127.0.0.1:19200/big.bin
#   scripts/bench.sh http://127.0.0.1:19200/big.bin http://127.0.0.1:9911 8
#
# With concurrency > 1 several connections run at once; each is spread over different channels, so
# throughput is the sum of the channel pool; with concurrency 1 you see a single connection's speed.
#
# Throughput uses the **actual bytes downloaded**, so it fetches whatever the URL points to; no size needed upfront.

set -euo pipefail

URL="${1:-}"
METRICS="${2:-http://127.0.0.1:9911}"
CONCURRENCY="${3:-1}"

if [[ -z "$URL" ]]; then
	echo "Usage: scripts/bench.sh <URL to download> [metrics address] [concurrency]" >&2
	exit 2
fi
if [[ ! "$URL" =~ ^https?:// ]]; then
	URL="http://$URL"
fi
if [[ ! "$METRICS" =~ ^https?:// ]]; then
	METRICS="http://$METRICS"
fi

command -v curl >/dev/null || { echo "curl is required" >&2; exit 1; }

# Sum a metric from the metrics endpoint (for totals when there is one sample per channel).
metric_sum() {
	local name="$1"
	curl -s --max-time 10 "$METRICS/metrics" 2>/dev/null \
		| grep -E "^${name}(\{| )" \
		| awk '{s+=$NF} END {if (NR==0) print "-"; else printf "%d", s}'
}

# Median of a metric from the metrics endpoint (more representative than one value with many channels).
metric() {
	local name="$1"
	local fmt="${2:-%.2f}"
	curl -s --max-time 10 "$METRICS/metrics" 2>/dev/null \
		| grep -E "^${name}(\{| )" \
		| awk '{print $NF}' \
		| sort -g \
		| awk -v fmt="$fmt" '{v[NR]=$1} END {if (NR==0) print "-"; else printf fmt, v[int((NR+1)/2)]}'
}

echo "Target    : $URL"
echo "metrics   : $METRICS"
echo "Conns     : $CONCURRENCY"
echo

# Warm up once: confirm the tunnel works and get past TCP slow start. HEAD avoids downloading
# the body; otherwise the warm-up alone takes tens of seconds on a slow link.
if ! curl -s -I -o /dev/null --max-time 60 "$URL"; then
	echo "Warm-up request failed: the tunnel may be down. Check the mptp client log first." >&2
	exit 1
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# Keep sampling metrics during the download: afterwards the channel streams are long gone and the distribution is invisible.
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
# Wait only for these curls: a bare wait would also wait for the sampler and stall until it finishes.
for p in "${curl_pids[@]}"; do
	wait "$p"
done
end=$(date +%s.%N)
kill "$sampler" 2>/dev/null || true

bytes=$(cat "$tmp"/body.* 2>/dev/null | wc -c)
elapsed=$(echo "$end - $start" | bc)
mbps=$(echo "scale=1; $bytes * 8 / 1000000 / $elapsed" | bc)

echo "── Measured ──────────────────────────────────────────"
printf "Download  : %.1f MiB\n" "$(echo "scale=1; $bytes / 1048576" | bc)"
printf "Elapsed   : %.2f s\n" "$elapsed"
printf "Throughput: %.1f Mbps\n" "$mbps"
if [[ "$CONCURRENCY" -gt 1 ]]; then
	printf "Per conn  : %.1f Mbps\n" "$(echo "scale=1; $mbps / $CONCURRENCY" | bc)"
fi
echo
echo "── Channel status (relay side) ───────────────────────────────"
printf "Healthy   : %s\n" "$(metric 'mptp_channels_healthy' '%d')"
printf "Accepted  : %s\n" "$(metric 'mptp_channel_accepted_total' '%d')"
printf "Chan RTT  : %s ms\n" "$(metric 'mptp_channel_rtt_ms')"
printf "Chan rate : %s Mbps\n" "$(metric 'mptp_channel_rate_mbps')"
printf "Stripe    : %s\n" "$(metric 'mptp_stripe_width' '%d')"
printf "Slow drop : %s\n" "$(metric 'mptp_channel_slow_dropped_total' '%d')"
printf "Streams   : %s (per channel %s)\n" "$(metric_sum 'mptp_channel_streams')" "$(metric 'mptp_channel_streams' '%d')"
printf "User conns: %s\n" "$(metric 'mptp_user_conns_total' '%d')"
if [[ -s "$tmp/samples" ]]; then
	# Streams-per-channel distribution: direct evidence of whether connections are spread across channels.
	# One sample is a group (one line per channel) ending with a healthy line, so group by healthy.
	printf "During dl : %s\n" "$(awk '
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
		END { printf "at most %d streams on channels, spread over at most %d channels", maxSum + 0, maxBusy + 0 }
	' "$tmp/samples")"
	printf "Raw sample: %s\n" "$(head -3 "$tmp/samples" | tr '\n' ' ')"
fi
echo
echo "Reference: frp measured 2.5-3 Mbps on the same link; mptp does 60 Mbps single-flow and 76 Mbps with 4 concurrent."

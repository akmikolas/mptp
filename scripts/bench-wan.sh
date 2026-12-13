#!/usr/bin/env bash
# Fake-WAN benchmark: on this host build a link that resembles a residential-ISP <-> relay path,
# then run scripts/bench.sh against the **real binary**.
#
# The link looks like:
#   - a pair of veth interfaces as the WAN, 15ms delay on each side (= 30ms RTT)
#   - 100 Mbps link capacity, 0.2% packet loss
#   - per-connection rate limit of 3 Mbps (what a residential ISP does to encrypted long-lived connections)
#
# Topology:
#
#   bench.sh ──(this host)──▶ relay service listener 127.0.0.1:19201
#                            ▲
#                            │  channel (over the shaped veth + per-connection rate limit)
#                            ▼
#                          bridge-side mptp client ──▶ local target service
#
# Usage:
#   scripts/bench-wan.sh [MB] [concurrency]
#
# Dependencies: iproute2 (ip/tc), openssl, python3.

set -euo pipefail

MB="${1:-16}"
CONCURRENCY="${2:-1}"

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WORK="$(mktemp -d)"
BIN="$WORK/mptp"

HOME_IP=10.90.0.1
RELAY_IP=10.90.0.2
PREFIX=24
LINK_MBPS=100
DELAY_MS=15
LOSS=0.2
FLOW_MBPS=3

# Pick free ports at runtime: the script may collide with other tests and then measure someone else's service.
free_port() {
	python3 - <<'PY'
import socket
s = socket.socket()
s.bind(("0.0.0.0", 0))
print(s.getsockname()[1])
s.close()
PY
}
CHANNEL_PORT=$(free_port)
TRANSPORT_PORT=$(free_port)
LISTENER_PORT=$(free_port)
METRICS_PORT=$(free_port)
TARGET_PORT=$(free_port)
DEST_PORT=$(free_port)

PIDS=()

cleanup() {
	for p in "${PIDS[@]:-}"; do
		kill "$p" 2>/dev/null || true
	done
	sleep 0.3
	ip link del mptp-home 2>/dev/null || true
	rm -rf "$WORK"
}
trap cleanup EXIT

for cmd in ip tc openssl python3 curl; do
	command -v "$cmd" >/dev/null || { echo "missing $cmd" >&2; exit 1; }
done

echo "▸ Building binary"
(cd "$ROOT" && go build -o "$BIN" ./cmd/mptp)

echo "▸ Creating WAN: ${LINK_MBPS}Mbps / ${DELAY_MS}ms×2 (RTT $((DELAY_MS * 2))ms) / loss ${LOSS}%"
ip link add mptp-home type veth peer name mptp-relay
ip addr add "$HOME_IP/$PREFIX" dev mptp-home
ip addr add "$RELAY_IP/$PREFIX" dev mptp-relay
ip link set mptp-home up
ip link set mptp-relay up
tc qdisc add dev mptp-home root netem delay "${DELAY_MS}ms" rate "${LINK_MBPS}mbit" loss "${LOSS}%"
tc qdisc add dev mptp-relay root netem delay "${DELAY_MS}ms" rate "${LINK_MBPS}mbit" loss "${LOSS}%"

echo "▸ Target service ($MB MiB) and a local TLS site for REALITY certificate borrowing"
mkdir -p "$WORK/www"
head -c $((MB * 1024 * 1024)) /dev/urandom > "$WORK/www/big.bin"
(cd "$WORK/www" && python3 -m http.server "$TARGET_PORT" --bind 127.0.0.1 >/dev/null 2>&1) &
PIDS+=($!)
openssl req -x509 -newkey rsa:2048 -keyout "$WORK/key.pem" -out "$WORK/cert.pem" \
	-days 2 -nodes -subj "/CN=example.com" -addext "subjectAltName=DNS:example.com" 2>/dev/null
# The site must be multithreaded: REALITY forwards handshakes there, and with many channels a
# single-threaded s_server stalls and probes never get an answer.
cat >"$WORK/tlsdest.py" <<'PYEOF'
import http.server
import socketserver
import ssl
import sys

port = int(sys.argv[1])
cert, key = sys.argv[2], sys.argv[3]


class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        body = b"ok"
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(cert, key)
ctx.minimum_version = ssl.TLSVersion.TLSv1_3


class Server(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True

    def get_request(self):
        sock, addr = self.socket.accept()
        # Defer the handshake to worker threads: if it happens inside accept() on the listening socket
        # (serial), many channels queue up and REALITY probes never get an answer.
        return ctx.wrap_socket(sock, server_side=True, do_handshake_on_connect=False), addr


srv = Server(("127.0.0.1", port), Handler)
srv.serve_forever()
PYEOF
python3 "$WORK/tlsdest.py" "$DEST_PORT" "$WORK/cert.pem" "$WORK/key.pem" >/dev/null 2>&1 &
PIDS+=($!)
sleep 1

PRIV=""
PUB=""
SID=""
if [[ "${1:-}" != "--no-transport" ]]; then
	read -r PRIV PUB SID < <("$BIN" keygen | awk -F'"' '
		/private_key/{p=$2} /public_key/{u=$2} /short_id/{s=$2}
		END{print p, u, s}')
fi

# Run one scenario. Args: name channels stripe-width use-builtin-transport concurrency
run_scenario() {
	local name="$1" pool="$2" stripe="$3" use_transport="$4" concurrency="$5"
	local proxy_addr="" relay_endpoint

	echo
	echo "▸ Scenario: $name (channels $pool, stripe $stripe, builtin transport $use_transport, concurrency $concurrency)"

	if [[ "$use_transport" == "1" ]]; then
		relay_endpoint="$RELAY_IP:$TRANSPORT_PORT"
	else
		relay_endpoint="$RELAY_IP:$CHANNEL_PORT"
	fi
	echo "  throttling proxy -> $relay_endpoint"

	# Per-connection throttling proxy on the bridge side that sends traffic over the shaped veth.
	local proxy_log="$WORK/throttle.log"
	(cd "$ROOT" && go run ./test/bench/throttle \
		-listen "$HOME_IP:0" -target "$relay_endpoint" -mbps "$FLOW_MBPS") >"$proxy_log" 2>&1 &
	local throttle_pid=$!
	PIDS+=("$throttle_pid")
	for _ in $(seq 1 100); do
		proxy_addr="$(grep -m1 '^ADDR ' "$proxy_log" 2>/dev/null | cut -d' ' -f2 || true)"
		[[ -n "$proxy_addr" ]] && break
		sleep 0.2
	done
	[[ -n "$proxy_addr" ]] || { echo "throttling proxy failed to start" >&2; exit 1; }

	{
		if [[ "$use_transport" == "1" ]]; then
			# With the builtin transport in use the channel listener is only reached locally, so bind loopback.
			echo "channel_listen = \"127.0.0.1:$CHANNEL_PORT\""
		else
			# Without a transport the bridge connects to this port directly, so it must be on the WAN side.
			echo "channel_listen = \"$RELAY_IP:$CHANNEL_PORT\""
		fi
		echo "token = \"wan-token\""
		echo "pool_size = $pool"
		echo "stripe_width = $stripe"
		echo "probe_bytes = 1048576"
		echo "probe_threshold_mbps = 0.5"
		echo "quick_reject_ms = 5000"
		echo "probe_timeout_seconds = 30"
		echo "queue_timeout_seconds = 60"
		echo "reprobe_interval_seconds = 0"
		echo "metrics_listen = \"127.0.0.1:$METRICS_PORT\""
		if [[ "$use_transport" == "1" ]]; then
			echo ""
			echo "[transport]"
			echo "type = \"reality\""
			echo "listen = \"$RELAY_IP:$TRANSPORT_PORT\""
			echo "server_name = \"example.com\""
			echo "dest = \"127.0.0.1:$DEST_PORT\""
			echo "private_key = \"$PRIV\""
			echo "short_id = \"$SID\""
		fi
		echo ""
		echo "[[listeners]]"
		echo "name = \"big\""
		echo "listen = \"127.0.0.1:$LISTENER_PORT\""
	} >"$WORK/server.toml"

	{
		echo "server_addr = \"$proxy_addr\""
		echo "token = \"wan-token\""
		echo "pool_size = $pool"
		echo "dial_timeout_seconds = 15"
		echo "reconnect_backoff_ms = 500"
		if [[ "$use_transport" == "1" ]]; then
			echo ""
			echo "[transport]"
			echo "type = \"reality\""
			echo "server_name = \"example.com\""
			echo "public_key = \"$PUB\""
			echo "short_id = \"$SID\""
			echo "target = \"127.0.0.1:$CHANNEL_PORT\""
		fi
		echo ""
		echo "[[proxies]]"
		echo "name = \"big\""
		echo "local = \"127.0.0.1:$TARGET_PORT\""
	} >"$WORK/client.toml"

	"$BIN" server -c "$WORK/server.toml" >"$WORK/server.log" 2>&1 &
	local relay_pid=$!
	PIDS+=("$relay_pid")
	"$BIN" client -c "$WORK/client.toml" >"$WORK/client.log" 2>&1 &
	local bridge_pid=$!
	PIDS+=("$bridge_pid")

	# Wait for the **entire** channel pool to be built before measuring.
	#
	# The relay does not use channels whose rate has not been probed (without a rate it cannot tell
	# whether a channel is slow), so while the pool is not full, incoming connections all pile onto
	# the already-probed one; measure only after it is full to see how the pool really behaves.
	local ready=0
	for _ in $(seq 1 240); do
		local healthy
		healthy="$(curl -s --max-time 5 "http://127.0.0.1:$METRICS_PORT/metrics" 2>/dev/null \
			| awk '/^mptp_channels_healthy /{print $2}' || true)"
		if [[ -n "$healthy" ]] && awk "BEGIN{exit !($healthy >= $pool)}"; then
			ready=1
			break
		fi
		sleep 0.5
	done
	if [[ "$ready" != "1" ]]; then
		echo "tunnel is down:" >&2
		echo "--- client ---" >&2
		tail -8 "$WORK/client.log" >&2
		echo "--- server ---" >&2
		tail -8 "$WORK/server.log" >&2
		return 1
	fi

	bash "$ROOT/scripts/bench.sh" "http://127.0.0.1:$LISTENER_PORT/big.bin" \
		"http://127.0.0.1:$METRICS_PORT" "$concurrency" | sed -n '/── Measured/,$p'

	# Bytes moved by each channel connection: direct evidence of how many channels the data spreads over.
	#
	# Direction matters: on this link **data is pushed from the bridge back to the relay** -- the bridge
	# connects to the local service and pushes the response back to the relay, which hands it to the
	# user. The bulk data therefore flows upstream (bridge -> relay); downstream only carries requests
	# and a few commands. Peaks are counted upstream too, the direction carrying user data.
	echo "── Bytes moved per channel connection (throttler stats) ────────────"
	echo "   direction: up = bridge -> relay (user data), down = relay -> bridge (requests)"
	grep '^SNAP ' "$proxy_log" 2>/dev/null | awk '
		{ n = $2; sub("conns=", "", n)
		  upTotal = $5; sub("up_total=", "", upTotal)
		  upMax = $6; sub("up_max=", "", upMax)
		  downTotal = $3; sub("down_total=", "", downTotal)
		  if (upTotal + 0 > bestUp) { bestUp = upTotal + 0; bestN = n + 0; bestMax = upMax + 0; bestDown = downTotal + 0 } }
		END {
			if (bestUp == 0) { print "(no stats collected)"; exit }
			printf "peak: %s connections at once, total upstream %.1f MiB (downstream %.1f MiB), max single-conn upstream %.1f MiB\n",
				bestN, bestUp / 1048576, bestDown / 1048576, bestMax / 1048576
		}'

	kill "$relay_pid" "$bridge_pid" "$throttle_pid" 2>/dev/null || true
	wait "$relay_pid" "$bridge_pid" "$throttle_pid" 2>/dev/null || true
	sleep 0.5
}

echo
echo "═══════════════════════════════════════════════════════"
echo " Fake WAN: ${LINK_MBPS}Mbps / RTT $((DELAY_MS * 2))ms / loss ${LOSS}% / per-conn limit ${FLOW_MBPS}Mbps"
echo "═══════════════════════════════════════════════════════"

ONLY="${3:-}"
maybe_run() {
	local name="$1"
	if [[ -n "$ONLY" && "$name" != *"$ONLY"* ]]; then
		return
	fi
	shift
	run_scenario "$@"
}

maybe_run "single channel (frp-style, no transport)" "single channel (frp-style, no transport)" 1 1 0 "$CONCURRENCY"
maybe_run "single channel + builtin REALITY transport" "single channel + builtin REALITY transport" 1 1 1 "$CONCURRENCY"
maybe_run "8 channels + builtin transport (no striping)" "8 channels + builtin transport (no striping)" 8 1 1 "$CONCURRENCY"
maybe_run "8 channels + builtin transport (striping)" "8 channels + builtin transport (striping)" 8 8 1 "$CONCURRENCY"
maybe_run "8 channels + builtin transport (8 concurrent user connections)" "8 channels + builtin transport (8 concurrent user connections)" 8 1 1 8
maybe_run "8 channels + no transport (8 concurrent user connections)" "8 channels + no transport (8 concurrent user connections)" 8 1 0 8

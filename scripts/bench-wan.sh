#!/usr/bin/env bash
# 假 WAN 实测：在本机造一条像家宽↔中继的链路，用**真实二进制**和
# scripts/bench.sh 跑一遍。
#
# 链路的样子：
#   - 一对 veth 当广域网，两端各加 15ms 延迟（= 30ms RTT）
#   - 100 Mbps 的链路容量、0.2% 丢包
#   - 每条连接单独限速到 3 Mbps（家宽对加密长连接做的事）
#
# 拓扑：
#
#   bench.sh ──(本机)──▶ 中继业务监听 127.0.0.1:19201
#                            ▲
#                            │  通道（穿过整形过的 veth + 每连接限速）
#                            ▼
#                          家里侧 mptp client ──▶ 本地目标服务
#
# 用法:
#   scripts/bench-wan.sh [MB] [并发数]
#
# 依赖: iproute2 (ip/tc)、openssl、python3。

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

# 端口都现场挑空闲的：脚本可能和别的测试撞端口，撞了就会测到别人的服务。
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
	command -v "$cmd" >/dev/null || { echo "缺少 $cmd" >&2; exit 1; }
done

echo "▸ 构建二进制"
(cd "$ROOT" && go build -o "$BIN" ./cmd/mptp)

echo "▸ 造广域网：${LINK_MBPS}Mbps / ${DELAY_MS}ms×2 (RTT $((DELAY_MS * 2))ms) / 丢包 ${LOSS}%"
ip link add mptp-home type veth peer name mptp-relay
ip addr add "$HOME_IP/$PREFIX" dev mptp-home
ip addr add "$RELAY_IP/$PREFIX" dev mptp-relay
ip link set mptp-home up
ip link set mptp-relay up
tc qdisc add dev mptp-home root netem delay "${DELAY_MS}ms" rate "${LINK_MBPS}mbit" loss "${LOSS}%"
tc qdisc add dev mptp-relay root netem delay "${DELAY_MS}ms" rate "${LINK_MBPS}mbit" loss "${LOSS}%"

echo "▸ 目标服务（$MB MiB）与 REALITY 借证书用的本地 TLS 站点"
mkdir -p "$WORK/www"
head -c $((MB * 1024 * 1024)) /dev/urandom > "$WORK/www/big.bin"
(cd "$WORK/www" && python3 -m http.server "$TARGET_PORT" --bind 127.0.0.1 >/dev/null 2>&1) &
PIDS+=($!)
openssl req -x509 -newkey rsa:2048 -keyout "$WORK/key.pem" -out "$WORK/cert.pem" \
	-days 2 -nodes -subj "/CN=example.com" -addext "subjectAltName=DNS:example.com" 2>/dev/null
# 站点要多线程：REALITY 会把握手转发过去，通道一多，单线程的 s_server 会
# 被拖住，探测就等不到答案了。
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
        # 握手推迟到工作线程里做：包在监听套接字上时握手发生在 accept()
        # 里（串行），通道一多就排队，REALITY 的探测会等不到答案。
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

# 跑一个场景。参数：名字 通道数 条带宽度 是否用内置传输 并发数
run_scenario() {
	local name="$1" pool="$2" stripe="$3" use_transport="$4" concurrency="$5"
	local proxy_addr="" relay_endpoint

	echo
	echo "▸ 场景：$name（通道 $pool，条带 $stripe，内置传输 $use_transport，并发 $concurrency）"

	if [[ "$use_transport" == "1" ]]; then
		relay_endpoint="$RELAY_IP:$TRANSPORT_PORT"
	else
		relay_endpoint="$RELAY_IP:$CHANNEL_PORT"
	fi
	echo "  限速代理 → $relay_endpoint"

	# 每连接限速的代理，站在家里侧，把流量送过整形过的 veth。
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
	[[ -n "$proxy_addr" ]] || { echo "限速代理起不来" >&2; exit 1; }

	{
		if [[ "$use_transport" == "1" ]]; then
			# 内置传输在用时，通道监听只被本机的传输访问，必须绑回环。
			echo "channel_listen = \"127.0.0.1:$CHANNEL_PORT\""
		else
			# 没有传输时，桥侧直接连这个端口，所以它得在广域网这一侧。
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

	# 等**整个**通道池建好再测。
	#
	# 中继不会用还没测过速率的通道（没有速率就无法判断它是不是慢通道），所以
	# 池子还没填满的时候，到来的连接只会全挤到已测好的那一条上。等满了再测，
	# 才是池子该有的样子。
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
		echo "隧道没通：" >&2
		echo "--- client ---" >&2
		tail -8 "$WORK/client.log" >&2
		echo "--- server ---" >&2
		tail -8 "$WORK/server.log" >&2
		return 1
	fi

	bash "$ROOT/scripts/bench.sh" "http://127.0.0.1:$LISTENER_PORT/big.bin" \
		"http://127.0.0.1:$METRICS_PORT" "$concurrency" | sed -n '/── 实测/,$p'

	# 每条通道连接搬了多少字节：这是「数据到底摊到了几条通道上」的直接证据。
	#
	# 方向要说清楚：这条链路上**数据是家里侧推回中继的**——桥侧去连本地服务，
	# 把响应推回中继，中继再交给用户。所以大块的数据在「上行」（桥→中继），
	# 下行只有请求和几个命令。峰值也按上行算，那才是承载业务数据的那个方向。
	echo "── 通道连接各自搬的字节（限速代理统计）────────────"
	echo "   方向：up = 桥侧→中继（业务数据走这边），down = 中继→桥侧（请求）"
	grep '^SNAP ' "$proxy_log" 2>/dev/null | awk '
		{ n = $2; sub("conns=", "", n)
		  upTotal = $5; sub("up_total=", "", upTotal)
		  upMax = $6; sub("up_max=", "", upMax)
		  downTotal = $3; sub("down_total=", "", downTotal)
		  if (upTotal + 0 > bestUp) { bestUp = upTotal + 0; bestN = n + 0; bestMax = upMax + 0; bestDown = downTotal + 0 } }
		END {
			if (bestUp == 0) { print "（没有统计到）"; exit }
			printf "峰值：%s 条连接同时在跑，合计上行 %.1f MiB（下行 %.1f MiB），单条最多上行 %.1f MiB\n",
				bestN, bestUp / 1048576, bestDown / 1048576, bestMax / 1048576
		}'

	kill "$relay_pid" "$bridge_pid" "$throttle_pid" 2>/dev/null || true
	wait "$relay_pid" "$bridge_pid" "$throttle_pid" 2>/dev/null || true
	sleep 0.5
}

echo
echo "═══════════════════════════════════════════════════════"
echo " 假 WAN：${LINK_MBPS}Mbps / RTT $((DELAY_MS * 2))ms / 丢包 ${LOSS}% / 每连接限速 ${FLOW_MBPS}Mbps"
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

maybe_run "单通道（frp 式，无传输）" "单通道（frp 式，无传输）" 1 1 0 "$CONCURRENCY"
maybe_run "单通道 + 内置 REALITY 传输" "单通道 + 内置 REALITY 传输" 1 1 1 "$CONCURRENCY"
maybe_run "8 通道 + 内置传输（不条带）" "8 通道 + 内置传输（不条带）" 8 1 1 "$CONCURRENCY"
maybe_run "8 通道 + 内置传输（条带化）" "8 通道 + 内置传输（条带化）" 8 8 1 "$CONCURRENCY"
maybe_run "8 通道 + 内置传输（8 条并发业务连接）" "8 通道 + 内置传输（8 条并发业务连接）" 8 1 1 8
maybe_run "8 通道 + 无传输（8 条并发业务连接）" "8 通道 + 无传输（8 条并发业务连接）" 8 1 0 8

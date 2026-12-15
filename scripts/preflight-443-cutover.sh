#!/usr/bin/env bash
# Pre-cutover self-check for 443: before the nginx stream layer takes over 443,
# confirm what must be confirmed.
#
# The most important rule: **the SNI routing table must not miss any site**.
# Domains absent from the table are not rejected; they silently fall through to
# the default, which looks like "that website does not open" rather than an
# error. There is no error to watch at cutover, so the lists can only be
# reconciled before the switch.
#
# Layout this script checks (see docs/nginx-stream-443.conf):
#
#   TLS ClientHello on :443 → stream map by SNI
#     mptp.<domain>   → nginx http vhost (4450)  → mptp ws transport (7003)
#     <site>.<domain> → that site's nginx http (44xx)
#     default         → the sink (TLS handshake rejected, no site served)
#
#   plain SSH :22222    → mptp ssh listener (22022), for clients that cannot
#                         wrap SSH in TLS or use a jump host (e.g. DSH Go)
#                         (there is no SSH-over-TLS SNI mapping on 443 any more)
#
# Usage:
#   scripts/preflight-443-cutover.sh
#
# Environment variables (all have defaults; override for the actual environment):
#   NGINX_CONF_DIR   /usr/local/nginx/conf
#   STREAM_CONF      <conf dir>/stream/stream.conf   routing table currently running
#                                                    (optional; skipped if unreadable)
#   PROPOSED_CONF    <conf dir>/stream/stream.conf   routing table to install after cutover
#   MTPT_SNI         mptp.example.com                SNI of the tunnel
#   MTPT_WS_LISTEN   127.0.0.1:7003                  mptp ws transport listener
#   MTPT_SSH_LISTEN  127.0.0.1:22022                 mptp ssh listener (target of the plain SSH port)
#   PLAIN_SSH_PORT   22222                            plain SSH port for clients without
#                                                    TLS/jump support (empty disables the check)
#   MTPT_CERT        <certificate path>              certificate for the tunnel/SSH SNIs
#   MTPT_KEY         <private key path>              matching private key
#
# Exit code 0 = all pass; 1 = issues that must be fixed first.

set -uo pipefail

NGINX_CONF_DIR=${NGINX_CONF_DIR:-/usr/local/nginx/conf}
STREAM_CONF=${STREAM_CONF:-$NGINX_CONF_DIR/stream/stream.conf}
PROPOSED_CONF=${PROPOSED_CONF:-$NGINX_CONF_DIR/stream/stream.conf}
MTPT_SNI=${MTPT_SNI:-mptp.example.com}
MTPT_WS_LISTEN=${MTPT_WS_LISTEN:-127.0.0.1:7003}
MTPT_SSH_LISTEN=${MTPT_SSH_LISTEN:-127.0.0.1:22022}
PLAIN_SSH_PORT=${PLAIN_SSH_PORT-22222}
MTPT_CERT=${MTPT_CERT:-/usr/local/nginx/certs/example.com.crt}
MTPT_KEY=${MTPT_KEY:-/usr/local/nginx/certs/example.com.key}

fail=0
ok()   { printf '  ✓ %s\n' "$*"; }
bad()  { printf '  ✗ %s\n' "$*" >&2; fail=1; }
warn() { printf '  ! %s\n' "$*" >&2; }
head2() { printf '\n== %s ==\n' "$*"; }

# Count how many non-empty lines the list has (empty counts as 0).
count_lines() {
    local n
    n=$(printf '%s\n' "$@" 2>/dev/null | grep -c . 2>/dev/null) || n=0
    printf '%s' "${n:-0}"
}

# Print the map $ssl_preread_server_name block verbatim.
map_block() {
    local file=$1
    [ -r "$file" ] || return 0
    sed -n '/^[[:space:]]*map[[:space:]]\+\$ssl_preread_server_name/,/^[[:space:]]*}/p' "$file"
}

# SNIs in the routing table (map keys).
map_keys() {
    map_block "$1" \
        | grep -vE '^[[:space:]]*(map|default|})' \
        | awk '{ sub(/#.*$/, ""); gsub(/^[ \t]+|[ \t]+$/, ""); if (NF >= 1 && $1 != "") print tolower($1) }' \
        | tr -d ';' \
        | sort -u
}

# Upstream the map default points to.
map_default() {
    map_block "$1" \
        | awk '{ sub(/#.*$/, ""); gsub(/^[ \t]+|[ \t]+$/, ""); if ($1 == "default") { print $2; exit } }' \
        | tr -d ';'
}

# Upstream a given map key points to.
map_upstream_of() {
    map_block "$1" \
        | awk -v k="$2" '{ sub(/#.*$/, ""); gsub(/^[ \t]+|[ \t]+$/, ""); if (tolower($1) == k) { print $2; exit } }' \
        | tr -d ';'
}

# Upstream names defined in the config.
defined_upstreams() {
    [ -r "$1" ] || return 0
    grep -oE '^[[:space:]]*upstream[[:space:]]+[A-Za-z0-9_-]+' "$1" 2>/dev/null \
        | awk '{ print $2 }' | sort -u
}

# Upstream names used by the routing table (excluding default).
used_upstreams() {
    map_block "$1" \
        | grep -vE '^[[:space:]]*(map|default|})' \
        | awk '{ sub(/#.*$/, ""); gsub(/^[ \t]+|[ \t]+$/, ""); if (NF >= 2) print $2 }' \
        | tr -d ';' | sort -u
}

is_listening() {
    local port=${1##*:}
    command -v ss >/dev/null 2>&1 || return 2
    ss -ltn 2>/dev/null | awk '{print $4}' | grep -qE "[:.]${port}\$"
}

# Is a TCP port reserved from ephemeral allocation (net.ipv4.ip_local_reserved_ports)?
port_is_reserved() {
    local p=$1 item a b
    local f=/proc/sys/net/ipv4/ip_local_reserved_ports
    [ -r "$f" ] || return 1
    for item in $(tr ',' ' ' <"$f" 2>/dev/null); do
        case $item in
            *-*)
                a=${item%-*}
                b=${item#*-}
                if [ "$p" -ge "$a" ] 2>/dev/null && [ "$p" -le "$b" ] 2>/dev/null; then
                    return 0
                fi
                ;;
            *)
                [ "$p" = "$item" ] && return 0
                ;;
        esac
    done
    return 1
}

# ---------------------------------------------------------------------------
head2 "0. Input files"

if [ -r "$PROPOSED_CONF" ]; then
    ok "$PROPOSED_CONF"
else
    bad "$PROPOSED_CONF is unreadable (set the real path via an environment variable)"
fi
if [ -r "$STREAM_CONF" ]; then
    ok "$STREAM_CONF"
else
    warn "$STREAM_CONF is unreadable (optional: the routing table currently running)"
    STREAM_CONF=""
fi
if [ "$fail" != 0 ]; then
    printf '\nThe proposed config is missing; later checks are meaningless. Fix the paths first.\n' >&2
    exit 1
fi

# ---------------------------------------------------------------------------
head2 "1. SNI routing table completeness"

# Authoritative source of site domains: server_name in each nginx vhost.
nginx_sni=""
if [ -d "$NGINX_CONF_DIR" ]; then
    nginx_files=$(find "$NGINX_CONF_DIR" -type f -name '*.conf' 2>/dev/null)
    if [ -n "$nginx_files" ]; then
        # shellcheck disable=SC2086
        nginx_sni=$(cat $nginx_files 2>/dev/null \
            | grep -oE '^[[:space:]]*server_name[^;]*;' \
            | sed 's/^[[:space:]]*server_name//; s/;$//' \
            | tr ' ' '\n' | grep -v '^$' | tr 'A-Z' 'a-z' | sort -u)
    else
        warn "no *.conf found under $NGINX_CONF_DIR; the site domain list may be incomplete"
    fi
else
    warn "$NGINX_CONF_DIR does not exist; the site domain list may be incomplete"
fi

current_keys=""
current_default=""
if [ -n "$STREAM_CONF" ]; then
    current_keys=$(map_keys "$STREAM_CONF")
    current_default=$(map_default "$STREAM_CONF" | tr -d ' ')
fi
proposed_keys=$(map_keys "$PROPOSED_CONF")

printf '  current routing table: %s SNIs\n' "$(count_lines $current_keys)"
printf '  proposed routing table: %s SNIs\n' "$(count_lines $proposed_keys)"
printf '  nginx server_name: %s domains\n' "$(count_lines $nginx_sni)"

# Domains that must appear in the routing table = current table + nginx vhosts.
required=$(printf '%s\n%s\n' "$current_keys" "$nginx_sni" \
    | grep -v '^$' | sort -u)

missing=$(comm -23 <(printf '%s\n' "$required") <(printf '%s\n' "$proposed_keys" | grep -v '^$' | sort -u))
if [ -n "$missing" ]; then
    bad "routing table is missing these domains:"
    printf '%s\n' "$missing" | sed 's/^/      /' >&2
    warn "they silently fall through to default and the site becomes unreachable"
else
    ok "routing table covers every site vhost (and every domain of the current table)"
fi

# ---------------------------------------------------------------------------
head2 "2. ssl_preread and the 443 entry"

if grep -qE '^[[:space:]]*ssl_preread[[:space:]]+on' "$PROPOSED_CONF"; then
    ok "ssl_preread is on"
else
    bad "ssl_preread is not enabled: the SNI map would never be read"
fi

if grep -qE '^[[:space:]]*listen[[:space:]]+(\[::\]:)?(0\.0\.0\.0:)?443([[:space:]]|$)' "$PROPOSED_CONF"; then
    ok "a server block listens on 443"
else
    bad "no server block listening on 443"
fi

# ---------------------------------------------------------------------------
head2 "3. default target and upstreams"

default_target=$(map_default "$PROPOSED_CONF" | tr -d ' ')
defined=$(defined_upstreams "$PROPOSED_CONF")

if [ -z "$default_target" ]; then
    bad "the SNI map has no default line"
else
    ok "SNI map default -> $default_target"
    if [ -n "$current_default" ] && [ "$current_default" != "$default_target" ]; then
        bad "default changed from $current_default to $default_target"
        warn "unknown / no-SNI TLS traffic is rerouted; this must be intentional"
    else
        ok "default matches the current one"
    fi
    if printf '%s\n' "$defined" | grep -qx "$default_target"; then
        ok "the upstream pointed to by default is defined"
    else
        bad "upstream $default_target pointed to by default is not defined"
    fi
    if [ "$default_target" = "sink" ]; then
        # The sink must reject the handshake, or unknown SNI still reaches a site.
        if grep -rqE '^[[:space:]]*ssl_reject_handshake[[:space:]]+on' "$NGINX_CONF_DIR" --include='*.conf' 2>/dev/null; then
            ok "default -> sink and ssl_reject_handshake is on"
        else
            bad "default -> sink but no ssl_reject_handshake on found under $NGINX_CONF_DIR (the sink would fail the handshake with an error instead of cleanly rejecting it)"
        fi
    fi
fi

used=$(used_upstreams "$PROPOSED_CONF")
missing_upstreams=""
for u in $used; do
    if ! printf '%s\n' "$defined" | grep -qx "$u"; then
        missing_upstreams="$missing_upstreams $u"
    fi
done
if [ -n "$missing_upstreams" ]; then
    bad "routing table uses upstream(s) not defined in the config:$missing_upstreams (nginx -t will fail)"
else
    ok "every upstream used by the routing table is defined"
fi

# ---------------------------------------------------------------------------
head2 "4. mptp SNIs"

check_sni() {
    local sni lc want upstream
    sni=$1
    want=$2
    lc=$(printf '%s' "$sni" | tr 'A-Z' 'a-z')
    if printf '%s\n' "$proposed_keys" | grep -qx "$lc"; then
        upstream=$(map_upstream_of "$PROPOSED_CONF" "$lc")
        if [ -n "$want" ] && [ -n "$upstream" ] && [ "$upstream" != "$want" ]; then
            # The upstream name is a convention, not a protocol requirement:
            # warn when it differs but do not fail.
            warn "$sni -> $upstream (conventionally $want); confirm this is intended"
        else
            ok "$sni -> $upstream"
        fi
    else
        bad "$sni is not in the routing table"
    fi
}

check_sni "$MTPT_SNI" "mptp_ws"

# ---------------------------------------------------------------------------
head2 "5. Listening sockets"

for addr in "$MTPT_WS_LISTEN" "$MTPT_SSH_LISTEN"; do
    is_listening "$addr"
    case $? in
        0) ok "$addr is listening" ;;
        1) bad "$addr is not listening (mptp not running? wrong listen address?)" ;;
        *) warn "ss is not available; skipping the check for $addr" ;;
    esac
done

# The tunnel vhost (4450) is the local listener the 443 stream map forwards to
# for the tunnel SNI. (SSH is no longer routed through 443; it has its own
# plain port, checked below.)
for port in 4450; do
    if command -v ss >/dev/null 2>&1; then
        if ss -ltn 2>/dev/null | awk '{print $4}' | grep -qE "[:.]${port}\$"; then
            ok "127.0.0.1:$port is listening"
        else
            warn "127.0.0.1:$port is not listening (mptp ws vhost / ssh stream vhost); confirm"
        fi
    fi
done

# ---------------------------------------------------------------------------
head2 "5b. Plain SSH port (clients without TLS/jump support)"

if [ -n "$PLAIN_SSH_PORT" ]; then
    if grep -qE "^[[:space:]]*listen[[:space:]]+(\[::\]:)?(0\.0\.0\.0:)?${PLAIN_SSH_PORT}([[:space:]]|$)" "$PROPOSED_CONF" 2>/dev/null; then
        ok "a server block listens on $PLAIN_SSH_PORT (plain SSH)"
    else
        warn "no server block listens on $PLAIN_SSH_PORT (plain SSH for clients that cannot wrap SSH in TLS)"
    fi
    if command -v ss >/dev/null 2>&1; then
        if is_listening "0.0.0.0:$PLAIN_SSH_PORT"; then
            ok "port $PLAIN_SSH_PORT is listening (remember ufw allow $PLAIN_SSH_PORT/tcp)"
        else
            warn "port $PLAIN_SSH_PORT is not listening (reload nginx; ufw must allow it too)"
        fi
    fi
    if [ -r /proc/sys/net/ipv4/ip_local_port_range ]; then
        read -r eph_lo eph_hi </proc/sys/net/ipv4/ip_local_port_range 2>/dev/null || { eph_lo=0; eph_hi=0; }
        if [ "${eph_lo:-0}" -le "$PLAIN_SSH_PORT" ] 2>/dev/null && [ "$PLAIN_SSH_PORT" -le "${eph_hi:-0}" ] 2>/dev/null; then
            if port_is_reserved "$PLAIN_SSH_PORT"; then
                ok "port $PLAIN_SSH_PORT is reserved from the ephemeral range ($eph_lo-$eph_hi)"
            else
                warn "port $PLAIN_SSH_PORT lies inside the ephemeral range ($eph_lo-$eph_hi) but is not reserved; an outgoing connection can steal it on nginx reload. Set: sysctl -w net.ipv4.ip_local_reserved_ports=$PLAIN_SSH_PORT"
            fi
        fi
    fi
else
    warn "PLAIN_SSH_PORT is empty; skipping the plain SSH port check"
fi

# ---------------------------------------------------------------------------
head2 "6. Current owner of 443"

if command -v ss >/dev/null 2>&1; then
    owner=$(ss -ltnp 2>/dev/null | awk '$4 ~ /:443$/ {print $6}' | head -1)
    if [ -n "$owner" ]; then
        printf '  443 is currently held by %s\n' "$owner"
        case "$owner" in
            *haproxy*) warn "443 belongs to haproxy; retire it before nginx can bind 443 (see docs/nginx-stream-443.conf)" ;;
            *nginx*)   ok   "443 already belongs to nginx" ;;
            *)         warn "443 is owned by neither haproxy nor nginx; confirm before cutover" ;;
        esac
    else
        warn "could not determine who listens on 443 (root is required to see process names)"
    fi
else
    warn "ss is not available; skipping the 443 ownership check"
fi

# ---------------------------------------------------------------------------
head2 "7. mptp certificate"

if [ -r "$MTPT_CERT" ]; then
    ok "$MTPT_CERT exists"
    if [ -n "${MTPT_KEY:-}" ] && [ ! -r "$MTPT_KEY" ]; then
        bad "$MTPT_KEY is unreadable ([transport].key_file points to it)"
    fi
    if command -v openssl >/dev/null 2>&1; then
        if openssl x509 -in "$MTPT_CERT" -noout -checkend 604800 >/dev/null 2>&1; then
            ok "certificate is valid for at least 7 more days"
        else
            bad "certificate expires within 7 days, or the chain is broken"
            openssl x509 -in "$MTPT_CERT" -noout -dates 2>/dev/null | sed 's/^/      /' >&2
        fi
        # -checkhost handles wildcard SANs correctly (*.example.com on the relay);
        # comparing strings manually gives false positives.
        for sni in "$MTPT_SNI"; do
            if openssl x509 -in "$MTPT_CERT" -noout -checkhost "$sni" >/dev/null 2>&1; then
                ok "certificate covers $sni"
            else
                bad "certificate does not cover $sni; clients will reject it"
                openssl x509 -in "$MTPT_CERT" -noout -ext subjectAltName 2>/dev/null \
                    | sed 's/^/      /' >&2
                warn "if the certificate fails validation, some residential ISPs throttle the link"
            fi
        done
    else
        warn "openssl is not available; skipping certificate checks"
    fi
else
    bad "$MTPT_CERT is unreadable (mptp references it via [transport].certificate_file)"
fi

# ---------------------------------------------------------------------------
printf '\n'
if [ "$fail" = 0 ]; then
    printf 'Self-check passed; proceed with the cutover.\n'
    exit 0
fi
printf 'Self-check failed: fix everything marked ✗ above before cutting over.\n' >&2
exit 1

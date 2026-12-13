#!/usr/bin/env bash
# Pre-cutover self-check for 443: before nginx stream takes over 443, confirm what must be confirmed.
#
# The most important rule: **the SNI routing table must not miss any site**.
# Domains absent from the table are not rejected; they silently fall through to default,
# which looks like "that website does not open" rather than an error. There is no error to watch at cutover,
# so the lists can only be reconciled before the switch.
#
# Usage:
#   scripts/preflight-443-cutover.sh
#
# Environment variables (all have defaults; override for the actual environment):
#   HAPROXY_CFG     /etc/haproxy/haproxy.cfg
#   NGINX_CONF_DIR  /usr/local/nginx/conf
#   STREAM_CONF     <conf dir>/stream/stream.conf       the routing table currently running
#   PROPOSED_CONF   <conf dir>/stream/stream-443.conf   the routing table to use after cutover
#   MTPT_LISTEN     127.0.0.1:7003                     mptp transport listener
#   MTPT_SNI        mptp.example.com           SNI used by mptp
#   MTPT_CERT       <certificate path>                          certificate for the mptp transport
#   MTPT_KEY        <private key path>                          private key for the mptp transport
#
# Exit code 0 = all pass; 1 = issues that must be fixed first.

set -uo pipefail

HAPROXY_CFG=${HAPROXY_CFG:-/etc/haproxy/haproxy.cfg}
NGINX_CONF_DIR=${NGINX_CONF_DIR:-/usr/local/nginx/conf}
STREAM_CONF=${STREAM_CONF:-$NGINX_CONF_DIR/stream/stream.conf}
PROPOSED_CONF=${PROPOSED_CONF:-$NGINX_CONF_DIR/stream/stream-443.conf}
MTPT_LISTEN=${MTPT_LISTEN:-127.0.0.1:7003}
MTPT_SNI=${MTPT_SNI:-mptp.example.com}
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

# ---------------------------------------------------------------------------
head2 "0. Input files"

for f in "$HAPROXY_CFG" "$STREAM_CONF" "$PROPOSED_CONF"; do
    if [ -r "$f" ]; then
        ok "$f"
    else
        bad "$f is unreadable (set the real path via an environment variable)"
    fi
done
if [ "$fail" != 0 ]; then
    printf '\nConfig files are incomplete; later checks are meaningless. Fix the paths first.\n' >&2
    exit 1
fi

# ---------------------------------------------------------------------------
head2 "1. SNI routing table completeness"

# The authoritative source of site domains is server_name in each site nginx vhost.
nginx_files=$(find "$NGINX_CONF_DIR" -type f -name '*.conf' 2>/dev/null)
if [ -n "$nginx_files" ]; then
    # shellcheck disable=SC2086
    nginx_sni=$(cat $nginx_files 2>/dev/null \
        | grep -oE '^[[:space:]]*server_name[^;]*;' \
        | sed 's/^[[:space:]]*server_name//; s/;$//' \
        | tr ' ' '\n' | grep -v '^$' | tr 'A-Z' 'a-z' | sort -u)
else
    nginx_sni=""
    warn "no *.conf found under $NGINX_CONF_DIR; the site domain list may be incomplete"
fi

# Domains explicitly routed by SNI in haproxy must be included too.
haproxy_sni=$(grep -oE 'req\.ssl_hello_sni[^;]*' "$HAPROXY_CFG" 2>/dev/null \
    | grep -oE '\-i[[:space:]]+[A-Za-z0-9_.-]+' | awk '{ print tolower($2) }' | sort -u)

# haproxy sometimes keeps SNI mappings in separate map files (map_dom / map_beg);
# domains in those files must likewise appear in the nginx routing table.
map_files=$(grep -oE 'map_(dom|beg|str)\([^)]*\)' "$HAPROXY_CFG" 2>/dev/null \
    | sed -E 's/^map_[a-z]+\(([^)]*)\).*/\1/' | tr ',' ' ' | awk '{print $1}')
for mf in $map_files; do
    if [ -r "$mf" ]; then
        haproxy_sni=$(printf '%s\n%s\n' "$haproxy_sni" \
            | cat - <(awk '{ print tolower($1) }' "$mf") \
            | grep -E '^[a-z0-9.-]+\.[a-z]{2,}$' | sort -u)
    else
        warn "mapping file $mf referenced by haproxy is unreadable; SNIs in it may be missed"
    fi
done

current_keys=$(map_keys "$STREAM_CONF")
proposed_keys=$(map_keys "$PROPOSED_CONF")

printf '  current routing table (%s): %s SNIs\n' "$STREAM_CONF" "$(count_lines "$current_keys")"
printf '  proposed routing table (%s): %s SNIs\n' "$PROPOSED_CONF" "$(count_lines "$proposed_keys")"
printf '  nginx server_name: %s domains\n' "$(count_lines "$nginx_sni")"
printf '  haproxy SNI routing: %s domains\n' "$(count_lines "$haproxy_sni")"

# Domains that must appear in the routing table = current table + nginx vhosts + haproxy.
required=$(printf '%s\n%s\n%s\n' "$current_keys" "$nginx_sni" "$haproxy_sni" \
    | grep -v '^$' | sort -u)

missing=$(comm -23 <(printf '%s\n' "$required") <(printf '%s\n' "$proposed_keys" | grep -v '^$' | sort -u))
if [ -n "$missing" ]; then
    # Domains already missing from the current routing table are **pre-existing** asymmetries, not introduced by this migration.
    # For example, on the relay the map says newapi.example.com,
    # while the 4440 vhost says mewapi.example.com (and mewapi has no DNS).
    # These are warnings, not failures -- keep them as-is during migration.
    newly_missing=$(comm -23 \
        <(printf '%s\n' "$missing") \
        <(printf '%s\n' "$current_keys" | grep -v '^$' | sort -u))
    real_missing=$(comm -23 \
        <(printf '%s\n' "$missing") \
        <(printf '%s\n' "$newly_missing" | grep -v '^$' | sort -u))

    if [ -n "$real_missing" ]; then
        bad "routing table is missing these domains (present in the current table, absent from the proposed one):"
        printf '%s\n' "$real_missing" | sed 's/^/      /' >&2
        warn "they silently fall through to default and the site becomes unreachable"
    else
        ok "the proposed routing table retains every domain from the current table"
    fi

    if [ -n "$newly_missing" ]; then
        warn "these domains were already absent from the current routing table (pre-existing asymmetry, not introduced here):"
        printf '%s\n' "$newly_missing" | sed 's/^/      /' >&2
        warn "keep them as-is during migration; changing them could break working sites"
    fi
else
    ok "routing table covers every domain from the current table, site vhosts and haproxy"
fi

# ---------------------------------------------------------------------------
head2 "2. Two-layer map (plaintext vs TLS)"

# The current haproxy routes by req.ssl_hello_type, not by SNI.
# After moving to nginx these two layers must be reproduced, otherwise "TLS but no SNI match" traffic
# falls through to SSH (it currently lands on the cpp site).
if grep -q 'ssl_preread_protocol' "$PROPOSED_CONF"; then
    ok "\$ssl_preread_protocol distinguishes plaintext from TLS"
else
    bad "\$ssl_preread_protocol is not in the config"
    warn "routing by SNI alone sends plaintext and TLS-with-no-SNI-match to the same default"
    warn "haproxy currently routes by req.ssl_hello_type; that semantics must be reproduced"
fi

if grep -qE '^[[:space:]]*"\^?~?\^?TLS' "$PROPOSED_CONF" \
   || grep -qE '"~?\^?TLS' "$PROPOSED_CONF"; then
    ok "the map classifies TLSv1/TLSv1.1/TLSv1.2/TLSv1.3 on the TLS side"
else
    bad "no map entry classifying TLSv* found"
fi

# ---------------------------------------------------------------------------
head2 "3. default target"

default_target=$(map_default "$PROPOSED_CONF" | tr -d ' ')
if [ -z "$default_target" ]; then
    bad "the map in the proposed config has no default line"
else
    ok "SNI map default -> $default_target"
    warn "this default only applies to TLS (plaintext goes to frps_ssh)"
    warn "it should match the default in the current routing table, otherwise TLS-with-no-SNI-match behavior changes"
fi

current_default=$(map_default "$STREAM_CONF" | tr -d ' ')
if [ -n "$current_default" ] && [ -n "$default_target" ] \
   && [ "$current_default" != "$default_target" ]; then
    bad "default changed from $current_default to $default_target"
    warn "TLS-with-no-SNI-match traffic is rerouted; this is a behavior change and must be intentional"
else
    ok "default matches the current one"
fi

defined=$(defined_upstreams "$PROPOSED_CONF")
if [ -n "$default_target" ] && ! printf '%s\n' "$defined" | grep -qx "$default_target"; then
    bad "upstream $default_target pointed to by default is not defined in the config"
else
    ok "the upstream pointed to by default is defined"
fi

used=$(used_upstreams "$PROPOSED_CONF")
for u in $used; do
    if ! printf '%s\n' "$defined" | grep -qx "$u"; then
        bad "routing table uses upstream $u but the config does not define it (nginx -t will fail)"
    fi
done
[ "$fail" = 0 ] && ok "every upstream used by the routing table is defined"

# frps_ssh is needed by the plaintext branch.
if grep -qE '^[[:space:]]*upstream[[:space:]]+frps_ssh' "$PROPOSED_CONF"; then
    ok "upstream frps_ssh is defined (plaintext -> frps)"
    if grep -A3 '^[[:space:]]*upstream[[:space:]]\+frps_ssh' "$PROPOSED_CONF" \
       | grep -q '127.0.0.1:18006'; then
        ok "frps_ssh points to 127.0.0.1:18006 (frps dsh-go SSH tunnel)"
    else
        warn "frps_ssh backend is not 127.0.0.1:18006; please confirm"
    fi
else
    bad "no upstream frps_ssh in the config; plaintext SSH would have nowhere to go"
fi

# ---------------------------------------------------------------------------
head2 "4. mptp SNI"

mptp_sni_lc=$(printf '%s' "$MTPT_SNI" | tr 'A-Z' 'a-z')
if printf '%s\n' "$proposed_keys" | grep -qx "$mptp_sni_lc"; then
    ok "$MTPT_SNI is in the routing table"
else
    bad "$MTPT_SNI is not in the routing table; the bridge cannot connect"
fi

# ---------------------------------------------------------------------------
head2 "5. Current owner of 443"

if command -v ss >/dev/null 2>&1; then
    owner=$(ss -ltnp 2>/dev/null | awk '$4 ~ /:443$/ {print $6}' | head -1)
    if [ -n "$owner" ]; then
        printf '  443 is currently held by %s\n' "$owner"
        case "$owner" in
            *haproxy*) warn "before cutover 443 belongs to haproxy; nginx cannot bind 443 yet" ;;
            *nginx*)  ok  "443 already belongs to nginx" ;;
            *)        warn "443 is owned by neither haproxy nor nginx; confirm before cutover" ;;
        esac
    else
        warn "could not determine who listens on 443 (root is required to see process names)"
    fi
else
    warn "ss is not available; skipping the 443 ownership check"
fi

# ---------------------------------------------------------------------------
head2 "6. mptp transport listener"

port=${MTPT_LISTEN##*:}
if command -v ss >/dev/null 2>&1 && ss -ltn 2>/dev/null | awk '{print $4}' | grep -qE "[:.]${port}\$"; then
    ok "$MTPT_LISTEN is listening"
else
    bad "$MTPT_LISTEN is not listening (mptp not running? wrong [transport].listen?)"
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
        # -checkhost handles wildcard SANs correctly (*.example.com on the relay),
        # comparing strings manually gives false positives.
        if openssl x509 -in "$MTPT_CERT" -noout -checkhost "$MTPT_SNI" >/dev/null 2>&1; then
            ok "certificate covers $MTPT_SNI"
        else
            bad "certificate does not cover $MTPT_SNI; the bridge will reject it"
            openssl x509 -in "$MTPT_CERT" -noout -ext subjectAltName 2>/dev/null \
                | sed 's/^/      /' >&2
            warn "if the certificate fails validation, residential-ISP DPI throttles it to 3 Mbps"
        fi
    else
        warn "openssl is not available; skipping certificate checks"
    fi
else
    bad "$MTPT_CERT is unreadable (mptp references it via [transport].certificate_file)"
fi

# ---------------------------------------------------------------------------
printf '\n'
if [ "$fail" = 0 ]; then
    printf 'Self-check passed; proceed with the cutover (see docs/DEPLOY-HAPROXY.md).\n'
    exit 0
fi
printf 'Self-check failed: fix everything marked ✗ above before cutting over.\n' >&2
exit 1

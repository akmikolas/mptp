#!/usr/bin/env bash
# 443 切换前自检：nginx stream 接管 443 之前，先确认该确认的东西。
#
# 最要紧的一条：**SNI 分流表不能漏站点**。
# 表里没有的域名不会被拒绝，而是静默落到 default，
# 表现是"那个网站打不开了"，而不是一条报错。切换时没有报错可看，
# 所以只能在切换之前把清单对齐。
#
# 用法：
#   scripts/preflight-443-cutover.sh
#
# 环境变量（都有默认值，按实际环境覆盖）：
#   HAPROXY_CFG     /etc/haproxy/haproxy.cfg
#   NGINX_CONF_DIR  /usr/local/nginx/conf
#   STREAM_CONF     <conf dir>/stream/stream.conf       现在跑着的分流表
#   PROPOSED_CONF   <conf dir>/stream/stream-443.conf   切换后要用的分流表
#   MTPT_LISTEN     127.0.0.1:7003                     mptp 传输监听
#   MTPT_SNI        mptp.example.com           mptp 用的 SNI
#   MTPT_CERT       <证书路径>                          mptp 传输的证书
#   MTPT_KEY        <私钥路径>                          mptp 传输的私钥
#
# 退出码 0 = 全过；1 = 有必须先修的问题。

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

# 数一数列表里有多少行（空的算 0 行）。
count_lines() {
    local n
    n=$(printf '%s\n' "$@" 2>/dev/null | grep -c . 2>/dev/null) || n=0
    printf '%s' "${n:-0}"
}

# 把 map $ssl_preread_server_name 那个块原样吐出来。
map_block() {
    local file=$1
    [ -r "$file" ] || return 0
    sed -n '/^[[:space:]]*map[[:space:]]\+\$ssl_preread_server_name/,/^[[:space:]]*}/p' "$file"
}

# 分流表里的 SNI（map 的 key）。
map_keys() {
    map_block "$1" \
        | grep -vE '^[[:space:]]*(map|default|})' \
        | awk '{ sub(/#.*$/, ""); gsub(/^[ \t]+|[ \t]+$/, ""); if (NF >= 1 && $1 != "") print tolower($1) }' \
        | tr -d ';' \
        | sort -u
}

# 分流表里 default 指向的 upstream。
map_default() {
    map_block "$1" \
        | awk '{ sub(/#.*$/, ""); gsub(/^[ \t]+|[ \t]+$/, ""); if ($1 == "default") { print $2; exit } }' \
        | tr -d ';'
}

# 配置里定义过的 upstream 名字。
defined_upstreams() {
    [ -r "$1" ] || return 0
    grep -oE '^[[:space:]]*upstream[[:space:]]+[A-Za-z0-9_-]+' "$1" 2>/dev/null \
        | awk '{ print $2 }' | sort -u
}

# 分流表里用到的 upstream 名字（不含 default）。
used_upstreams() {
    map_block "$1" \
        | grep -vE '^[[:space:]]*(map|default|})' \
        | awk '{ sub(/#.*$/, ""); gsub(/^[ \t]+|[ \t]+$/, ""); if (NF >= 2) print $2 }' \
        | tr -d ';' | sort -u
}

# ---------------------------------------------------------------------------
head2 "0. 输入文件"

for f in "$HAPROXY_CFG" "$STREAM_CONF" "$PROPOSED_CONF"; do
    if [ -r "$f" ]; then
        ok "$f"
    else
        bad "$f 读不到（用环境变量指定实际路径）"
    fi
done
if [ "$fail" != 0 ]; then
    printf '\n配置文件不全，后面的检查没有意义，先把路径对上。\n' >&2
    exit 1
fi

# ---------------------------------------------------------------------------
head2 "1. SNI 分流表完整性"

# 站点域名的权威来源是各站点 nginx vhost 的 server_name。
nginx_files=$(find "$NGINX_CONF_DIR" -type f -name '*.conf' 2>/dev/null)
if [ -n "$nginx_files" ]; then
    # shellcheck disable=SC2086
    nginx_sni=$(cat $nginx_files 2>/dev/null \
        | grep -oE '^[[:space:]]*server_name[^;]*;' \
        | sed 's/^[[:space:]]*server_name//; s/;$//' \
        | tr ' ' '\n' | grep -v '^$' | tr 'A-Z' 'a-z' | sort -u)
else
    nginx_sni=""
    warn "在 $NGINX_CONF_DIR 下没找到 *.conf，站点域名清单可能不完整"
fi

# haproxy 里显式按 SNI 分流的域名也要算进来。
haproxy_sni=$(grep -oE 'req\.ssl_hello_sni[^;]*' "$HAPROXY_CFG" 2>/dev/null \
    | grep -oE '\-i[[:space:]]+[A-Za-z0-9_.-]+' | awk '{ print tolower($2) }' | sort -u)

# haproxy 有时把 SNI 映射放在单独的 map 文件里（map_dom / map_beg），
# 那些文件里的域名同样必须出现在 nginx 的分流表里。
map_files=$(grep -oE 'map_(dom|beg|str)\([^)]*\)' "$HAPROXY_CFG" 2>/dev/null \
    | sed -E 's/^map_[a-z]+\(([^)]*)\).*/\1/' | tr ',' ' ' | awk '{print $1}')
for mf in $map_files; do
    if [ -r "$mf" ]; then
        haproxy_sni=$(printf '%s\n%s\n' "$haproxy_sni" \
            | cat - <(awk '{ print tolower($1) }' "$mf") \
            | grep -E '^[a-z0-9.-]+\.[a-z]{2,}$' | sort -u)
    else
        warn "haproxy 引用的映射文件 $mf 读不到，里面的 SNI 可能漏查"
    fi
done

current_keys=$(map_keys "$STREAM_CONF")
proposed_keys=$(map_keys "$PROPOSED_CONF")

printf '  现状分流表（%s）：%s 个 SNI\n' "$STREAM_CONF" "$(count_lines "$current_keys")"
printf '  拟用分流表（%s）：%s 个 SNI\n' "$PROPOSED_CONF" "$(count_lines "$proposed_keys")"
printf '  nginx server_name：%s 个域名\n' "$(count_lines "$nginx_sni")"
printf '  haproxy SNI 分流：%s 个域名\n' "$(count_lines "$haproxy_sni")"

# 需要在分流表里出现的域名 = 现状表里的 + nginx vhost 里的 + haproxy 里的。
required=$(printf '%s\n%s\n%s\n' "$current_keys" "$nginx_sni" "$haproxy_sni" \
    | grep -v '^$' | sort -u)

missing=$(comm -23 <(printf '%s\n' "$required") <(printf '%s\n' "$proposed_keys" | grep -v '^$' | sort -u))
if [ -n "$missing" ]; then
    # 现状分流表里就没有的域名，是**既有的**不对称，不是这次迁移引入的。
    # 例如 HK 上 map 写的是 newapi.example.com，
    # 而 4440 的 vhost 写的是 mewapi.example.com（且 mewapi 没有 DNS）。
    # 这类要提示但不算失败 —— 迁移时保持原样。
    newly_missing=$(comm -23 \
        <(printf '%s\n' "$missing") \
        <(printf '%s\n' "$current_keys" | grep -v '^$' | sort -u))
    real_missing=$(comm -23 \
        <(printf '%s\n' "$missing") \
        <(printf '%s\n' "$newly_missing" | grep -v '^$' | sort -u))

    if [ -n "$real_missing" ]; then
        bad "分流表漏了这些域名（现状表里有，拟用表里没有）："
        printf '%s\n' "$real_missing" | sed 's/^/      /' >&2
        warn "它们会静默落到 default，表现为该站点打不开"
    else
        ok "拟用分流表保留了现状分流表的全部域名"
    fi

    if [ -n "$newly_missing" ]; then
        warn "这些域名在现状分流表里本来就没有（既有的不对称，不是本次引入）："
        printf '%s\n' "$newly_missing" | sed 's/^/      /' >&2
        warn "迁移时保持原样，别顺手改 —— 一改可能把能用的站点弄坏"
    fi
else
    ok "分流表覆盖了现状表、各站点 vhost 与 haproxy 的全部域名"
fi

# ---------------------------------------------------------------------------
head2 "2. 两层 map（明文 vs TLS）"

# 现在的 haproxy 按 req.ssl_hello_type 分流，不是按 SNI。
# 换到 nginx 之后必须复刻这两层，否则「TLS 但 SNI 没命中」的流量
# 会掉到 SSH 去（现在到的是 cpp 站点）。
if grep -q 'ssl_preread_protocol' "$PROPOSED_CONF"; then
    ok "用了 \$ssl_preread_protocol 区分明文与 TLS"
else
    bad "配置里没有 \$ssl_preread_protocol"
    warn "只按 SNI 分流的话，明文连接与「TLS 但 SNI 未命中」都会落到同一个 default"
    warn "haproxy 现在是按 req.ssl_hello_type 分流的，必须复刻这层语义"
fi

if grep -qE '^[[:space:]]*"\^?~?\^?TLS' "$PROPOSED_CONF" \
   || grep -qE '"~?\^?TLS' "$PROPOSED_CONF"; then
    ok "map 里把 TLSv1/TLSv1.1/TLSv1.2/TLSv1.3 都归到 TLS 一侧"
else
    bad "找不到把 TLSv* 归类的 map 条目"
fi

# ---------------------------------------------------------------------------
head2 "3. default 指向"

default_target=$(map_default "$PROPOSED_CONF" | tr -d ' ')
if [ -z "$default_target" ]; then
    bad "拟用配置里 map 没有 default 行"
else
    ok "SNI map 的 default → $default_target"
    warn "这个 default 只对 TLS 生效（明文走 frps_ssh）"
    warn "它应当与现状分流表的 default 一致，否则「TLS 但 SNI 没命中」的行为会变"
fi

current_default=$(map_default "$STREAM_CONF" | tr -d ' ')
if [ -n "$current_default" ] && [ -n "$default_target" ] \
   && [ "$current_default" != "$default_target" ]; then
    bad "default 从 $current_default 变成了 $default_target"
    warn "TLS 但 SNI 没命中的流量会改道，属于行为变更，需要确认是有意的"
else
    ok "default 与现状一致"
fi

defined=$(defined_upstreams "$PROPOSED_CONF")
if [ -n "$default_target" ] && ! printf '%s\n' "$defined" | grep -qx "$default_target"; then
    bad "default 指向的 upstream $default_target 在配置里没有定义"
else
    ok "default 指向的 upstream 有定义"
fi

used=$(used_upstreams "$PROPOSED_CONF")
for u in $used; do
    if ! printf '%s\n' "$defined" | grep -qx "$u"; then
        bad "分流表用到 upstream $u，但配置里没有定义它（nginx -t 会报错）"
    fi
done
[ "$fail" = 0 ] && ok "分流表里用到的 upstream 都有定义"

# frps_ssh 是明文分支要用的。
if grep -qE '^[[:space:]]*upstream[[:space:]]+frps_ssh' "$PROPOSED_CONF"; then
    ok "定义了 upstream frps_ssh（明文 → frps）"
    if grep -A3 '^[[:space:]]*upstream[[:space:]]\+frps_ssh' "$PROPOSED_CONF" \
       | grep -q '127.0.0.1:18006'; then
        ok "frps_ssh 指向 127.0.0.1:18006（frps 的 dsh-go SSH 隧道）"
    else
        warn "frps_ssh 的后端不是 127.0.0.1:18006，确认一下"
    fi
else
    bad "配置里没有 upstream frps_ssh，明文 SSH 会没有去处"
fi

# ---------------------------------------------------------------------------
head2 "4. mptp 的 SNI"

mptp_sni_lc=$(printf '%s' "$MTPT_SNI" | tr 'A-Z' 'a-z')
if printf '%s\n' "$proposed_keys" | grep -qx "$mptp_sni_lc"; then
    ok "$MTPT_SNI 在分流表里"
else
    bad "$MTPT_SNI 不在分流表里，桥侧会连不上"
fi

# ---------------------------------------------------------------------------
head2 "5. 443 现在的归属"

if command -v ss >/dev/null 2>&1; then
    owner=$(ss -ltnp 2>/dev/null | awk '$4 ~ /:443$/ {print $6}' | head -1)
    if [ -n "$owner" ]; then
        printf '  443 现在由 %s 持有\n' "$owner"
        case "$owner" in
            *haproxy*) warn "切换前 443 归 haproxy，nginx 现在还不能绑 443" ;;
            *nginx*)  ok  "443 已经归 nginx" ;;
            *)        warn "443 的持有者不是 haproxy 也不是 nginx，切换前先确认清楚" ;;
        esac
    else
        warn "没查到谁在 listen 443（需要 root 才能看到进程名）"
    fi
else
    warn "没有 ss 命令，跳过 443 归属检查"
fi

# ---------------------------------------------------------------------------
head2 "6. mptp 传输监听"

port=${MTPT_LISTEN##*:}
if command -v ss >/dev/null 2>&1 && ss -ltn 2>/dev/null | awk '{print $4}' | grep -qE "[:.]${port}\$"; then
    ok "$MTPT_LISTEN 在监听"
else
    bad "$MTPT_LISTEN 没有在监听（mptp 没起来？[transport].listen 写错了？）"
fi

# ---------------------------------------------------------------------------
head2 "7. mptp 证书"

if [ -r "$MTPT_CERT" ]; then
    ok "$MTPT_CERT 存在"
    if [ -n "${MTPT_KEY:-}" ] && [ ! -r "$MTPT_KEY" ]; then
        bad "$MTPT_KEY 读不到（[transport].key_file 指向它）"
    fi
    if command -v openssl >/dev/null 2>&1; then
        if openssl x509 -in "$MTPT_CERT" -noout -checkend 604800 >/dev/null 2>&1; then
            ok "证书至少还有 7 天有效期"
        else
            bad "证书 7 天内到期，或证书链有问题"
            openssl x509 -in "$MTPT_CERT" -noout -dates 2>/dev/null | sed 's/^/      /' >&2
        fi
        # -checkhost 会正确处理通配符 SAN（HK 上是 *.example.com），
        # 自己比对字符串会误报。
        if openssl x509 -in "$MTPT_CERT" -noout -checkhost "$MTPT_SNI" >/dev/null 2>&1; then
            ok "证书覆盖 $MTPT_SNI"
        else
            bad "证书不覆盖 $MTPT_SNI，桥侧会验不过"
            openssl x509 -in "$MTPT_CERT" -noout -ext subjectAltName 2>/dev/null \
                | sed 's/^/      /' >&2
            warn "证书验不过就会被家宽的 DPI 限到 3 Mbps"
        fi
    else
        warn "没有 openssl，跳过证书检查"
    fi
else
    bad "$MTPT_CERT 读不到（mptp 用 [transport].certificate_file 指向它）"
fi

# ---------------------------------------------------------------------------
printf '\n'
if [ "$fail" = 0 ]; then
    printf '自检通过，可以进入切换步骤（见 docs/DEPLOY-HAPROXY.md）。\n'
    exit 0
fi
printf '自检未通过：上面标 ✗ 的必须先修好再切换。\n' >&2
exit 1

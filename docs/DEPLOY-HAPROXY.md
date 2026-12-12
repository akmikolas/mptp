# 把 haproxy 拿掉：443 的入口交给 nginx stream

本文记一件事：**香港那台服务器（`203.0.113.10`）上的 443 现在由 haproxy 占着，
它可以被 nginx stream 完整替代。**

这份文档是**方案与步骤**。迁移本身还没做。

> **2026-12-12 更新**：本文原先写的是「haproxy 让隧道往返多了 61 毫秒」。
> 在 HK 上实测之后，这个结论**不成立** —— 见第 2 节。
> 换成 nginx 之后隧道时延**基本不变**。真正的收益在别处（第 2.3 节）。

---

## 1. 现在是什么样子

```
                      ┌──────────────── 香港（203.0.113.10）────────────────┐
  外部 ──443 TLS──────►│ haproxy (fe_main)                                 │
                      │   ├─ TLS ──► nginx:8443 ──► nginx stream 按 SNI 分流 │
  外部 ──443 明文──────►│   │            └─► 各站点的 nginx http (44xx)      │
                      │   │                                                 │
                      │   └─ 明文 ──► frps:18006 ──► frp 隧道 ──► 家宽的 SSH │
  家宽 ──443 TLS───────►│                （SSH 从外面回家宽）                 │
                      └──────────────────────────────────────────────────┘
```

haproxy 的两个前端分支都是**纯 TCP 转发**：

```haproxy
frontend fe_main
    bind 0.0.0.0:443
    tcp-request inspect-delay 5s
    tcp-request content accept if { req.ssl_hello_type 1 }   # ← 按「是不是 TLS」分
    use_backend be_tls if { req.ssl_hello_type 1 }
    default_backend be_ssh
backend be_tls
    server nginx 127.0.0.1:8443
backend be_ssh
    server frps 127.0.0.1:18006
```

关键：**haproxy 按 `req.ssl_hello_type`（是不是 TLS）分流，不按 SNI。**
SNI 分流是后面 nginx stream 做的（`map $ssl_preread_server_name`）。

nginx stream 在 8443 上按 SNI 分流，各站点自己的 nginx http 在 44xx 上终结 TLS。
**每一层都已经是 nginx**，haproxy 只在最前面多跳了一次。

---

## 2. 实测：haproxy 到底值多少

### 2.1 隧道时延：换掉 haproxy 没有变化

在 HK 上做的 A/B，两轮都用**全新的通道**（先把旧通道全部回收，确认
`mptp_channels_healthy` 归零，再重启桥侧），只统计新建立的通道：

| 路径 | 隧道内 RTT（`mptp_channel_rtt_ms`） |
|---|---|
| 桥侧 → HK:443（经 haproxy → nginx stream） | **115.2 ms**（8 条新通道，id 127–134） |
| 桥侧 → HK:8443（直接 nginx stream，无 haproxy） | **111.8 ms**（6 条新通道，id 176–181） |

差 3.4 ms，在这条链路的抖动范围（单通道 RTT 本身就在 97–130 ms 之间摆动）之内。

**所以「haproxy 让每趟往返多 61 毫秒」这个结论是错的。**
隧道内的 RTT 由**家宽到 HK 的物理路径**决定，不由 443 前面的那一跳决定。

> 为什么会算错：早先那组对比是「裸 TCP 39 ms / 直连中继 41 ms / 经 haproxy 102 ms」。
> 问题出在**测的不是同一条路径** —— 「直连中继」那条根本没经过 443，
> 也根本没经过 nginx，两端点的位置和连接方式都不同。
> 拿它跟「经 haproxy 的 443」比，差值里混进了路径本身的差异。

### 2.2 TLS 握手：同样没有差别

| 路径 | TLS 握手耗时（15 次，最小 / 中位） |
|---|---|
| 443（经 haproxy） | 267.9 ms / 547.9 ms |
| 8443（nginx 直连） | 265.6 ms / 488.5 ms |

同样没有差别。**`tcp-request inspect-delay 5s` 没有拖慢 TLS 握手** ——
因为 TLS 客户端在一上来就发 ClientHello，haproxy 立刻就能判断「这是 TLS」，
不用等满 5 秒。

### 2.3 真正的收益：明文 SSH 快 5.7 秒

这是唯一一处 haproxy 确实在花钱的地方：

| 路径 | 拿到 SSH banner 耗时（10 次，最小 / 中位） |
|---|---|
| 443（经 haproxy） | **5823 ms / 6000 ms** |
| 18007（nginx stream 直连 frps） | **125 ms / 140 ms** |

原因就是 `tcp-request inspect-delay 5s`：

- **明文 SSH 是一端先发话的协议** —— 客户端连上以后先等服务器发 banner，
  自己什么都不发。
- haproxy 于是必须**等满 5 秒**才能确定「这不是 TLS」，才把连接交给
  `default_backend be_ssh`。
- 于是每个 SSH 连接都白白多等 5 秒。

TLS 不会触发这个延迟（客户端先发 ClientHello），所以只有明文这条腿受影响。

> 这条 SSH 通道是**从外面控制家宽**用的（dsh-go），也就是
> `ssh -p 443 root@203.0.113.10`。交互式登录时多等 5 秒是很明显的。
> nginx stream 的 `ssl_preread` 没有这个「先等 5 秒」的问题 ——
> 它读到第一个字节就知道是不是 TLS，明文立刻就能走 default。

**结论：换掉 haproxy 值 5.7 秒的 SSH 首包时间，不值隧道时延。**

---

## 3. 方案：nginx stream 直接 listen 443

### 3.1 必须复刻 haproxy 的两层语义

这是最容易踩的坑。haproxy 是**两层**判断：

```
第一层：是不是 TLS？   是 → 交给 nginx stream（再按 SNI 分流）
                      不是 → frps（SSH）
第二层（nginx 里）：按 SNI 分流，命中不了 → 现在的 default（cpp）
```

如果 nginx stream 只写一层 `map $ssl_preread_server_name`，那么
**「TLS 但 SNI 没命中」的流量会掉到 default**。而在 haproxy 架构下，
这类流量到的是 nginx 的 `default`（`cpp` 站点），不是 SSH。

用一个二层 map 就能精确复刻：

```nginx
# 第一层：按协议判断是不是 TLS
map $ssl_preread_protocol $is_tls {
    default      0;      # 明文
    "~^TLS"      1;      # TLSv1 / TLSv1.1 / TLSv1.2 / TLSv1.3
}

# 第二层：按 SNI 分流（与现在的 map 完全一样，含 default → cpp）
map $ssl_preread_server_name $sni_upstream {
    default               cpp;
    panel.example.com   panel;
    ...
    mptp.example.com     mptp_ws;
}

# 合并
map $is_tls $upstream_name {
    default     frps_ssh;      # 明文 → SSH
    "1"         $sni_upstream;  # TLS → 按 SNI 分流
}
```

> `$ssl_preread_protocol` 是 nginx 1.19.4 引入的（HK 上是 1.30.6）。
> 它在明文连接上取值为空，在 TLS 连接上是 `TLSv1.3` 之类。
> 这正是 haproxy `req.ssl_hello_type` 的等价物。

**这三段 map 已在 HK 上实测验证过**，四种情况的落点都正确：

| 连接 | `$ssl_preread_protocol` | `$ssl_preread_server_name` | 落到哪 |
|---|---|---|---|
| 明文 | `-` | `-` | `frps_ssh` → 18006 ✅ |
| TLS + SNI 命中 | `TLSv1.3` | 实际域名 | 对应站点 ✅ |
| TLS + SNI 未命中 | `TLSv1.3` | 实际域名 | `cpp`（与现在一致）✅ |
| TLS 无 SNI | `TLSv1.3` | `-` | `cpp`（与现在一致）✅ |

### 3.2 改动清单

在现有的 `/usr/local/nginx/conf/stream/stream.conf` 上：

1. **加一段两层 map**（3.1 节的三个 map 块）；
2. **443 的 server 块**：`listen 8443` → `listen 443`，
   `proxy_pass $upstream_name`（用合并后的变量）；
3. **现有的 8443 server 块**：先留着不动（验证期间当备用入口），验收通过再删；
4. **新增 `upstream frps_ssh`**：`server 127.0.0.1:18006;`（给明文用）。

完整模板见 [`nginx-stream-443.conf`](nginx-stream-443.conf)。

---

## 4. 动手之前：先把域名清单对齐

**这是整件事最大的风险点。** 分流表里漏掉一个站点域名，那个站点的流量
**不会被拒绝**，而是静默落到 `default` —— 表现是"那个网站打不开了"，
而不是一条报错。切换的那一刻没有报错可看。

所以切换前必须跑一遍自检：

```bash
scripts/preflight-443-cutover.sh
```

它会做这些事：

1. 收集三份域名清单 —— 现状分流表、各站点 nginx vhost 的 `server_name`、
   haproxy 配置里的 SNI 分流；
2. 逐个比对，找出**拟用分流表里缺失的域名**；
3. 检查 `default` 是不是指向 `cpp`（跟现在保持一致）；
4. 检查分流表用到的 upstream 有没有定义；
5. 检查 mptp 的 SNI 在不在表里；
6. 检查 443 现在归谁、mptp 的传输监听在不在、证书有没有过期、SAN 覆不覆盖 SNI。

有 ✗ 就先修好再往下走。脚本只读不写。

> 路径不对就用环境变量指定：
> `HAPROXY_CFG` / `NGINX_CONF_DIR` / `STREAM_CONF` / `PROPOSED_CONF` /
> `MTPT_LISTEN` / `MTPT_SNI` / `MTPT_CERT`。

---

## 5. 步骤

每一步都能独立验证，也能独立回退。

### 第 0 步：留好退路

```bash
cp /etc/haproxy/haproxy.cfg /etc/haproxy/haproxy.cfg.bak
cp /usr/local/nginx/conf/stream/stream.conf \
   /usr/local/nginx/conf/stream/stream.conf.bak
```

回退就是把两个文件还原，然后 `systemctl reload haproxy` +
`/usr/local/nginx/sbin/nginx -s reload`。

**先量一次现在的基线**（对照用）：

```bash
# 隧道时延
curl -s http://127.0.0.1:19901/metrics | grep mptp_channel_rtt_ms
# 预期 ~100–115 ms

# 明文 SSH 首包（这是换掉 haproxy 之后会变好的那个数）
python3 -c "
import socket,time
ts=[]
for _ in range(5):
    t0=time.perf_counter()
    s=socket.create_connection(('203.0.113.10',443),timeout=25); s.settimeout(25)
    s.recv(64); ts.append((time.perf_counter()-t0)*1000); s.close(); time.sleep(0.1)
print('SSH banner ms:', ' '.join(f'{x:.0f}' for x in sorted(ts)))"
# 预期 ~5800–6000 ms
```

### 第 1 步：先在别的端口上把整条路走一遍

不动 443，先加一个临时端口（**不要用 443 附近的端口**：443 是对外的，
加临时入口会招来扫描。上次用 14443 时，测试端口几小时内就被外部 IP
连过了）。

```nginx
# 临时：验证用
#
# 三点注意：
#   1. map 的**变量名**必须和现有的不一样（这里是 $probe_name），
#      nginx 不允许两个 map 用同一个变量名。
#   2. 现有的 map 里 default 是 cpp —— 验证明文分支时需要临时改成
#      frps_ssh，验完改回来。
#   3. 这个端口要能从外面连上，所以还得在 ufw 里放行（并且限定来源 IP）。
upstream frps_ssh {
    server 127.0.0.1:18006;
}

map $ssl_preread_protocol $probe_is_tls {
    default      0;
    "~^TLS"      1;
}
map $ssl_preread_server_name $probe_sni {
    default               cpp;
    mptp.example.com     mptp_ws;
}
map $probe_is_tls $probe_name {
    default     frps_ssh;
    "1"         $probe_sni;
}

server {
    listen 18099;             # 远离开 443；对外，让桥侧能连
    proxy_pass $probe_name;
    ssl_preread on;
    proxy_connect_timeout 5s;
    proxy_timeout 3600s;
}
```

```bash
/usr/local/nginx/sbin/nginx -t -c /usr/local/nginx/conf/nginx.conf
/usr/local/nginx/sbin/nginx -s reload -c /usr/local/nginx/conf/nginx.conf
```

这一步要验三件事：

1. **明文 SSH 首包变快**：`ssh -p 18099 root@203.0.113.10`，
   banner 应该在 **140 ms 左右**（对比 443 的 ~6000 ms）；
2. **隧道照常**：把桥侧 `server_addr` 临时改成 `203.0.113.10:18099`，
   确认通道能建立、`mptp_channels_healthy` 到 8；
3. **各站点照常**：`curl -sI https://<域名>/` 对每个站点都通。

> 第 1 条是**决定性**的：它直接验证「明文 SSH 快 5.7 秒」这个收益
> 在 nginx stream 上真的拿得到。
>
> 非 443 端口会被家宽的 DPI 限到 2–3 Mbps，**所以这一步带宽低是正常的**，
> 不影响首包时间测量（限速规则只压带宽，不压往返）。

### 第 2 步：把 443 从 haproxy 交给 nginx stream

```bash
# 1. 先让 haproxy 放开 443
systemctl stop haproxy
# 2. nginx stream 接管 443
#    把 stream.conf 里那个 server 块的 listen 从 8443 改成 443
#    并按 3.1 节加两层 map
/usr/local/nginx/sbin/nginx -t -c /usr/local/nginx/conf/nginx.conf
/usr/local/nginx/sbin/nginx -s reload -c /usr/local/nginx/conf/nginx.conf
```

中间有几秒 443 不可用。**这一步之后不要再依赖 haproxy**，回退要走
`systemctl start haproxy` 并把 nginx stream 的 listen 改回 8443。

> **桥侧此时还指着 443**，所以隧道会短暂断一次（443 没人接了）。
> 桥侧有自动重连（`reconnect_backoff_ms = 500`），几秒内自己回来。
> 如果不想让它断，先把桥侧指向第 1 步的临时端口。

### 第 3 步：桥侧指到 443

改桥侧 `server_addr = "203.0.113.10:443"`，重启桥侧。

> 桥侧配置在 **`192.168.1.132`（dsh-go）** 的 `/root/mptp-bridge/client.toml`，
> 不是本机。

### 第 4 步：验收

```bash
# 明文 SSH（从外面）—— 首包应该从 ~6000 ms 掉到 ~140 ms
ssh -p 443 root@203.0.113.10

# TLS 分流（各个站点）
for d in panel.example.com omnidigest.example.com \
         pve.example.com gitlab.example.com \
         harbor.example.com ragflow.example.com \
         jumpserver.example.com navigate.example.com \
         jellyfin.example.com cpp.example.com \
         newapi.example.com earth.example.com; do
  printf "%-38s " "$d"
  curl -s -o /dev/null -w '%{http_code}\n' --resolve "$d:443:203.0.113.10" "https://$d/"
done

# 隧道健康与时延（中继上）
curl -s http://127.0.0.1:19901/metrics | grep -E "mptp_channels_healthy|mptp_channel_rtt_ms"
```

**验收标准**：

| 指标 | 切换前 | 切换后 | 判定 |
|---|---|---|---|
| 明文 SSH banner | ~5800 ms | **~140 ms** | 必须显著变快 |
| 隧道 RTT | ~100–115 ms | ~100–115 ms | **不应变化**（变了说明有别的东西动了） |
| 各站点 HTTPS | 200 | 200 | 一条都不能少 |

验收通过之后，再把第 1 步加的临时端口（18099）撤掉：
删掉那个 server 块和相关的 map，`nginx -t` 通过后 reload，
并把 ufw 里临时放行的规则删掉。

---

## 6. 要注意的地方

1. **必须做两层 map。** 见 3.1 节。只写一层会让「TLS 但 SNI 没命中」的流量
   跑到 SSH 去。这是本次迁移里最容易出错、也最难发现的地方。

2. **443 明文这条路有真实用户在用。** haproxy 的 `443/tcp` ufw 规则注释写着
   「HAProxy 前置：TLS→nginx SNI mux / 明文→frp SSH」。改完之后这条路本身不变
   （还是明文转 frps），所以这些人**不受影响**；但如果中途出错，他们是会断的。

3. **不要在 443 附近加临时端口。** 见第 1 步的说明。

4. **`proxy_timeout 3600s` 要保留。** SSH 与隧道都是长连接，
   默认的 10 分钟会掐断。

5. **`tcp_nodelay` 显式写 `on`。** nginx 从 1.9.4 起默认就是 on，
   写出来是为了让下一个看配置的人知道这件事。mptp 的帧很小，
   Nagle 会在一条 40 毫秒 RTT 的链路上多压一个来回。

6. **nginx stream 与 http 不能 listen 同一个端口。** 改完 `nginx -t` 一定要过。
   如果哪个站点的 http vhost 还写着 `listen 443`，`nginx -t` 会直接报错 ——
   这时候 reload 不会生效，但也不会把正在跑的 nginx 弄坏。

7. **现有分流表里有一处域名不对称的遗留问题**（不是本次迁移造成的）：
   - map 里是 `newapi.example.com → newapi`（4440）
   - 但 4440 的 vhost `server_name` 写的是 `mewapi.example.com`
   - `mewapi` 没有 DNS 记录，`newapi` 有

   也就是说走 `newapi.example.com` 到 4440 时，Host 头是 `newapi...`，
   跟 vhost 声明的 `mewapi...` 对不上，靠 nginx 的默认 server 兜住
   （实测返回 200，所以现在能用）。**迁移时保持原样**，别顺手"修"它 ——
   一改就可能把 newapi 弄坏。

---

## 7. 做完之后

haproxy 这个进程就不用装了。它做的事 nginx 已经在做，而且少一跳，
明文 SSH 还快 5.7 秒。

如果还需要一个「443 上按 SNI 分流」的东西给别人用，这台机器上的 nginx
配置本身就是一份可以照抄的模板：`map $ssl_preread_server_name` 加上
`ssl_preread on` 的 server 块，再加一个指向 frps 的明文分支。

---

## 8. 关于 `tls` 传输（另一个独立的优化）

nginx stream 接管 443 之后，mptp 隧道前面还剩着 nginx 的 **http** 一层
（`ws` 传输走的是 443 → stream → 4450 的 nginx http → 7003）。

换成 `type = "tls"` 之后，mptp 自己终结 TLS，nginx stream 直接把它转到
7003，中间那层 nginx http 就没有了：

```
ws 传输：443 → nginx stream → nginx http(4450) → 7003(明文 ws) → mptp
tls 传输：443 → nginx stream → 7003(mptp 自己终结 TLS)
```

两者的证书都是公共 CA 签的真证书，**都不被限速**；实测带宽 `ws` 是
46–60 Mbps、`tls` 是 38–55 Mbps，同一量级。

改法：

```toml
# 中继侧（HK）
[transport]
type = "tls"
listen = "127.0.0.1:7003"
server_name = "mptp.example.com"
certificate_file = "/usr/local/nginx/certs/example.com.crt"
key_file = "/usr/local/nginx/certs/example.com.key"

# 桥侧（192.168.1.132）
[transport]
type = "tls"
server_name = "mptp.example.com"    # 两端必须一致
fingerprint = "chrome"
```

nginx stream 那边的 upstream 相应地从 4450 改成 7003：

```nginx
upstream mptp_tls {
    server 127.0.0.1:7003;
}
```

**这一步是独立的**，跟 443 的归属切换没有耦合：
第 4 步验收通过之后再做，出问题就改回 `ws`。

注意 `tls` 传输的证书**只在启动时读一次**（Xray 的热加载会在握手进行时
改写证书，是上游的数据竞争），证书续期后要重启一次中继。

> 顺带一提：HK 上的证书是 `*.example.com`（通配符），
> 覆盖 `mptp.example.com`，所以 `tls` 传输可以直接用。

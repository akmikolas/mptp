# mptp 内置传输（`[transport]`）

mptp 把 Xray 内核（Xray core v1.260327.0）编进了二进制，REALITY 传输直接用
mptp 自己的 TOML 配置。本文讲这块**怎么配、怎么排错**。

- 要部署 → 第 2 节「完整部署步骤」+ 第 3 节「字段表」；
- 配好了但连不上 → 第 7 节「常见错误信息对照表」+ 第 6 节「dest 站点的选择与排查」；
- 中继还在跑外置 Xray → 第 5 节「混合模式」。

---

## 0. 先选传输类型

四种：`tls`（中继自己终结 TLS）、`ws`（TLS 交给前面的 web 服务器，隧道
藏在站点路径后面）、`xhttp`（同 `ws`，但数据走一串普通的 HTTP 请求）、
`reality`（借用第三方的 TLS 握手）。

### 「xhttp」的要点

- 客户端的 ALPN 必须正好是 `["h2"]`：Xray 用 ALPN 决定用哪个 HTTP 版本，
  列表里出现 `http/1.1` 就会走 HTTP/1.1，而 XHTTP 的模式是按 HTTP/2 设计的。
- nginx 那边要 `http2 on;`（客户端与 nginx 之间是 h2）、`proxy_http_version
  1.1;`（nginx 与后端之间）、`proxy_request_buffering off;`（请求体是流，
  缓冲会让每个请求多等一个往返）、`proxy_buffering off;`（响应也是流）。
- nginx 默认只收 1 MB 的请求体，而 XHTTP 每个 POST 正好是 1 MB，于是每个
  请求都会被拒；要 `client_max_body_size 0;`。
- 服务端与客户端的模式要么都写、要么都不写。写了 `stream-up` 而另一端是
  `auto`，隧道就建不起来。
- 两个调优项：`xhttp_max_post_bytes`（每个请求带多少数据）与
  `xhttp_min_post_interval_ms`（两个请求之间最少隔多久）。它们**不能**提高
  带宽：瓶颈是每个请求的首字节延迟，不是请求的大小或频率。

### 「ws」的要点

- 客户端的 ALPN 必须只有 `http/1.1`：同时报 h2 会让 web 服务器挑 h2，
  WebSocket 升级就永远不会发生。
- 证书固定与指纹不能同时用。xray 的 WebSocket 拨号器在冒充浏览器时会多
  做一次 hostname 校验，那一次走系统信任库、绕过了固定，于是只有固定能
  作证的证书会被拒。用了固定就不设指纹；用公开 CA 的证书则两者都不需要。
- web 服务器的 `proxy_read_timeout` 要调大（默认 60 秒会掐掉空闲的隧道）。
- 链路上可能有清理空闲连接的中间设备（实测家宽到香港这条：443 上
  11.5 秒、3443 上 30 秒）。smux 的 keepalive 间隔必须短于它，否则隧道
  会被掐断，然后桥侧重连、中继的池子被死通道占满，形成雪崩。现在是
  5 秒。

## 0.1 选传输类型

`[transport].type` 有两种，**真链路上请用 `tls`**：

| `type` | 证书 | 家宽 → 香港实测（2026-12-11） |
|---|---|---|
| **`tls`** | 中继自己域名的**真证书**，客户端验得过 | **38–55 Mbps** |
| `reality` | 借来的握手，证书对公网 CA **验不过** | 2.6–2.7 Mbps |

原因：家宽的 DPI 会把「证书链验不过」的加密长连接限速，而且限的是这一类流量的
**总量**——8 条 REALITY 通道加起来还是 2.6 Mbps（探测是串行做的，每条各自测到
2.9 Mbps，看着像「每流 3 Mbps」，其实是总量 3 Mbps）。

对照组（同样家宽 → 香港，同样时刻）：

```
SSH（加密但非 TLS）              24-49 Mbps
TLS @443，证书链有效              74-140 Mbps
TLS @443，证书验不过（REALITY）    3.3 Mbps
TLS @7000，证书链有效              2.6-3.4 Mbps
frp（SSH 隧道，同方向）            1.5 Mbps
```

**两个条件都要满足才不被限：端口是 443，且证书链验得过。**

### `tls` 的最小配置

```toml
# 中继侧：监听留在回环，前面用 nginx/haproxy 按 SNI 分流，流量从 443 出去
[transport]
type = "tls"
listen = "127.0.0.1:7003"
server_name = "mptp.example.com"
certificate_file = "/etc/letsencrypt/live/example.com/fullchain.pem"
key_file = "/etc/letsencrypt/live/example.com/privkey.pem"

# 家里侧：只要对上 SNI，证书链由公共 CA 验
[transport]
type = "tls"
server_name = "mptp.example.com"
fingerprint = "chrome"
target = "127.0.0.1:19201"
```

要点：

- 证书用**公共 CA 签的**（Let's Encrypt 等）。自签证书验不过，一样被限速。
- `tls` **不需要密钥对**，`mptp keygen` 是给 `reality` 用的。
- 证书**只在启动时读一次**。Xray 的热加载 ticker 会在握手进行时改写证书，
  是上游的数据竞争；证书续期后重启一次中继即可。
- 客户端可以用 `pinned_peer_cert_sha256` 固定中继证书的 SHA-256（用私有 CA
  时才需要；用公共 CA 时留空）。

---

## 1. 这块是什么

### 1.1 为什么之前做不到「一个二进制 + 一份配置」

REALITY 是 Xray 的能力，mptp 自己不做加密。所以早先的部署形态是**两个进程、
两份配置**：

| | 之前 | 现在 |
|---|---|---|
| 家里 | Xray 进程（REALITY 客户端，暴露 SOCKS5） | `mptp client` 一个进程 |
| 中继 | Xray 进程（REALITY 入站，转发到 `channel_listen`） | `mptp server` 一个进程 |
| 配置 | mptp 的 TOML **+** 两份 Xray JSON | 只有 mptp 的 TOML |
| 密钥 | Xray 的 UUID、reality 私钥/公钥、shortId **+** mptp 的 token | 只有 mptp 的 `token`（UUID 由它派生） |

除了多装一个程序，Xray 那份配置还得和 mptp 的配置对得上（监听端口、密钥、
转发目标），改一边忘了另一边是常事。

现在 REALITY 内核是**编译进 mptp 二进制**的第三方内核，传输参数写在 mptp 自己的
`[transport]` 段里，两端各一个进程、各一份 TOML。

### 1.2 两端是怎么接线的

```
中继：REALITY 入站 ──► freedom 出站（redirect）──► mptp 通道监听器
家里：SOCKS5 入站（进程内）──► REALITY 出站 ──► 中继
```

三个要点：

1. **中继侧**：内置传输把收到的**所有**连接重定向到它自己的通道监听器
   （freedom 出站的 `redirect`）。所以家里在隧道里请求什么地址都到不了别的地方——
   中继不是开放代理，这和 mptp 自己「只能请求 client 声明过的 proxy」的原则一致。
2. **家里侧**：内置传输开一个**进程内 SOCKS5**（临时端口，只监听 `127.0.0.1`）。
   mptp 的 bridge 代码一行没改——它照样说 SOCKS5，只是对面接的是内置传输，
   而不是外面那个 Xray 进程。
3. **隧道里跑的东西没变**：通道探测、smux 复用、RTT 测量、选路、条带化，
   全部照旧。变的只是「通道怎么被建立起来」。

### 1.3 UUID 从 `token` 来

REALITY 用的是 VLESS，VLESS 要一个 UUID。mptp 不让你再配一个：
`config.UUIDFromToken` 用 SHA-256 从 `token` 派生（`token` 为空时退化成全 0 的
UUID）。同一个 `token` 在两端、在每次重启后都得到同一个 UUID。

于是 **`token` 既是通道握手用的 HMAC 密钥，也是 VLESS UUID 的来源**——
只维护一个密钥，也只需要在两处（两份配置）保持一致。

> `short_id` 不能这样派生：REALITY 要求它是一个两端一致、长度受限的短值，
> 所以它只能生成一次、抄到两边。

---

## 2. 完整部署步骤

### 2.1 生成密钥（在中继上做一次）

```bash
mptp keygen
# relay side ([transport] of server.toml)
private_key = "SEAoaM6fgLILFqnPohC8yg3z8I4Cc3o4tNrUnw7aY3E"

# bridge side ([transport] of client.toml)
public_key = "U-KTWkVLvjWfLhVjAe_JI6lx0fuykcEVh-lhIK-Gwm0"

# both sides
short_id = "ddc7acd2"
```

- `private_key` **只**放中继侧，绝不能外泄；`public_key` 是同一对密钥的公钥，放家里侧；
- `short_id` 两端都要放；
- 密钥格式：base64 raw-url（无 `=`  padding），解码后是 32 字节的 X25519 密钥；
- `short_id` 格式：hex、**偶数**长度、最多 16 个字符（keygen 生成 8 个字符 = 4 字节）；
- 换密钥时三个值一起换，两端同时换。

### 2.2 中继配置（server.toml）

模板见 `conf/server.example.toml`：把里面 `[transport]` 段每一行的 `# ` 去掉
就是启用内置传输（该段只有 TOML 行，去掉后直接可用），然后填上 `keygen` 的值。
完整的样子：

```toml
# 通道监听：内置传输在本机连它，不要暴露公网
channel_listen = "127.0.0.1:19201"

# 通道认证密钥，同时派生出 VLESS UUID——两端必须一致
token = "换成你自己的长随机串"

[transport]
type = "reality"

# REALITY 入站对外监听的公开地址，家里要能连到它。常用 443。
listen = "0.0.0.0:443"

# SNI，两端必须一致
server_name = "www.bing.com"

# 借证书用的真实 HTTPS 站点，见第 6 节
dest = "www.bing.com:443"

# 中继的 REALITY 私钥（mptp keygen 生成）
private_key = "SEAoaM6fgLILFqnPohC8yg3z8I4Cc3o4tNrUnw7aY3E"

# 两端必须一致的短 ID
short_id = "ddc7acd2"

# 客户端模拟的 TLS 指纹，默认 chrome（中继侧用不上这个字段）
fingerprint = "chrome"
```

### 2.3 家里配置（client.toml）

模板见 `conf/client.example.toml`，同样把 `[transport]` 段每一行的 `# ` 去掉：

```toml
# 中继的公开地址 = 中继 [transport].listen 的地址，不是通道监听端口
server_addr = "203.0.113.10:443"

# 必须和 server.toml 一致
token = "换成你自己的长随机串"

# socks5 不用写：内置传输自带一个进程内 SOCKS5，mptp 会自动改用它
# socks5 = "127.0.0.1:11081"

[transport]
type = "reality"

# SNI，两端必须一致
server_name = "www.bing.com"

# 中继私钥对应的公钥（mptp keygen 生成）
public_key = "U-KTWkVLvjWfLhVjAe_JI6lx0fuykcEVh-lhIK-Gwm0"

# 两端必须一致的短 ID
short_id = "ddc7acd2"

# 模拟的 TLS 指纹，默认 chrome
fingerprint = "chrome"

# 隧道内请求的地址，默认 "127.0.0.1:19201"（中继的通道监听地址）
target = "127.0.0.1:19201"
```

### 2.4 启动与验证

顺序：**先中继，后家里**。

```bash
# 中继
mptp server -c /etc/mptp/server.toml
# 家里
mptp client -c /etc/mptp/client.toml
```

中继启动时会先探测 `dest` 站点的握手形状（最多等 15 秒）。探测**迟迟不完成**时
会报错退出：

```
server: transport: the site "www.bing.com:443" did not answer the handshake probe
```

> 注意：这条错误只在「探测一直没结束」时出现。TCP 直接连不上（连接被拒、
> 域名解析不了）时探测会立刻结束，中继**照常启动**，失败要到第一条通道
> 建起来时才暴露（见第 7.2 节）。所以"中继起不来"和"通道建不起来"要分开看。

成功的日志长这样：

```
level=INFO msg="transport ready"   component=server addr=0.0.0.0:443 type=reality
level=INFO msg="channel listener ready" component=server addr=127.0.0.1:19201 pool_size=8
```

```
level=INFO msg="transport ready"   component=client relay=203.0.113.10:443 type=reality
level=INFO msg="bridge starting"   component=client server=203.0.113.10:443 socks5=127.0.0.1:46685 pool_size=8
level=INFO msg="channel established" component=client worker=1 peer=203.0.113.10:443
```

验证：

```bash
mptp check -c /etc/mptp/server.toml    # 配置格式自检
mptp check -c /etc/mptp/client.toml
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:19200/   # 中继侧业务端口
```

排查时看这三处：

| 看什么 | 在哪 | 说明 |
|---|---|---|
| `transport ready` | 中继日志 | 有这行 = 握手探测通过了，`dest` 可用 |
| `channel established` | 家里日志 | 没有 = 隧道没打通，看第 7 节 |
| `mptp_channels_healthy` | 中继的 Prometheus 指标 | 通道池里的健康通道数 |

---

## 3. 字段表

### 3.1 服务端 `[transport]`

| 字段 | 类型 | 默认 | 必填 | 说明 |
|---|---|---|---|---|
| `type` | string | — | 是 | 目前只有 `"reality"`；写别的会直接报错，不做静默回退 |
| `listen` | string | — | 是 | REALITY 入站对外监听的公开地址（`host:port`）。家里要能连到它，常用 `443` |
| `server_name` | string | — | 是 | SNI，**两端必须一致** |
| `dest` | string | — | 是 | 借证书用的真实 HTTPS 站点（`host:port`），要求 TLS 1.3 + X25519，见第 6 节 |
| `private_key` | string | — | 是 | 中继的 REALITY 私钥，base64 raw-url，解码后 32 字节 |
| `short_id` | string | — | 是 | hex、偶数长度、≤ 16 字符，**两端必须一致** |
| `fingerprint` | string | `"chrome"` | 否 | 客户端模拟的 TLS 指纹；**中继侧用不上** |

### 3.2 客户端 `[transport]`

| 字段 | 类型 | 默认 | 必填 | 说明 |
|---|---|---|---|---|
| `type` | string | — | 是 | 目前只有 `"reality"` |
| `server_name` | string | — | 是 | SNI，**两端必须一致** |
| `public_key` | string | — | 是 | 中继私钥对应的公钥，base64 raw-url，解码后 32 字节 |
| `short_id` | string | — | 是 | hex、偶数长度、≤ 16 字符，**两端必须一致** |
| `fingerprint` | string | `"chrome"` | 否 | 模拟的 TLS 指纹 |
| `target` | string | `"127.0.0.1:19201"` | 否 | 隧道内请求的地址；**只有中继跑外置 Xray 时才重要**，见第 5 节 |

### 3.3 顶层字段和 `[transport]` 的联动

客户端：

| 顶层字段 | 有 `[transport]` | 没有 `[transport]` |
|---|---|---|
| `server_addr` | **中继的公开地址**（= 中继 `[transport].listen`），内置传输用它去连中继 | 中继的通道监听地址（`channel_listen`） |
| `socks5` | **不用写**。内置传输自带进程内 SOCKS5，mptp 启动时自动改用它 | 外置 Xray 的 SOCKS5 地址；留空 = 直连（仅测试用） |
| `token` | 两端必须一致（UUID 由它派生） | 两端必须一致 |

中继：

| 顶层字段 | 有 `[transport]` | 没有 `[transport]` |
|---|---|---|
| `channel_listen` | 内置传输在本机连它，**必须**是 `127.0.0.1:19201`，写公网地址启动直接报错 | 通道监听地址，**不要公网开放**（只允许 relay 本机来源） |

> `mptp check` 打印的 `socks5=` 是**配置文件里的值**，不是内置传输实际用的那个
> 进程内 SOCKS5 地址（`check` 不会启动传输）。

---

## 4. 两端一致性清单

出问题时先对一遍这五行——大部分连不上都是这里对不上：

| 值 | 中继侧 | 家里侧 | 对不上的后果 |
|---|---|---|---|
| `server_name`（SNI） | `[transport].server_name` | `[transport].server_name` | TLS 握手被拒，通道建不起来 |
| `short_id` | `[transport].short_id` | `[transport].short_id` | REALITY 认证失败，连接被重置 |
| `token` | 顶层 `token` | 顶层 `token` | VLESS UUID 不一致 → 握手失败；HMAC 认证也会失败 |
| 密钥对 | `[transport].private_key` | `[transport].public_key` | 公私钥不配对 → 握手失败 |
| 中继公开地址 | `[transport].listen` | 顶层 `server_addr` | 连不上中继（连到了别的地方，或端口不对） |

两份配置都跑一遍 `mptp check -c <config>` 能确认**格式**没问题，但确认不了
**取值**对不对——对不上照样连不上。

---

## 5. 混合模式：中继跑外置 Xray

有一种组合是可能的：**家里用内置传输，中继用外置 Xray**（比如中继上的 Xray
已经跑着，不方便换）。这种模式下：

- 中继侧**不写** `[transport]`（中继不跑内置传输就没有 REALITY 入站，
  外置 Xray 的 REALITY 入站负责接受连接）；
- 外置 Xray 的入站必须把连接**转发到 mptp 的 `channel_listen`**
  （freedom 出站配 `redirect`，或者直接把入站指到 mptp 的监听端口）；
- 这时候家里的 `[transport].target` 才有意义：它是**家里在隧道里请求的地址**，
  必须等于中继 `channel_listen` 的地址（默认 `127.0.0.1:19201`）。

对照一下：

| 中继跑什么 | 家里 `[transport].target` | 说明 |
|---|---|---|
| 内置传输（推荐） | 写什么都不影响 | 内置传输把所有连接重定向到自己的通道监听器，`target` 被忽略 |
| 外置 Xray | **必须**等于中继 `channel_listen` | 外置 Xray 按家里请求的地址转发，`target` 就是那个地址 |

一句话：`target` 是给「中继不跑内置传输」的场景准备的。

---

## 6. `dest` 站点的选择与排查

### 6.1 为什么 `dest` 必须是真实 HTTPS 站点

REALITY 的原理是**借用**真实站点的 TLS 握手：家里发来的 ClientHello 不由中继
自己完成握手，而是转给真实站点（`dest`），中继把真实站点的握手结果原样送回去。
于是从外面看，这次访问就是一次**普通的 HTTPS 访问**——没有可识别的加密长连接，
家宽的 DPI 也就无从下手。

所以 `dest` 必须是**真实存在、能握手成功**的 HTTPS 站点。

### 6.2 硬性要求

- 必须支持 **TLS 1.3**；
- 必须接受 **X25519 系列的 key share**。

不是所有站点都满足——这是 REALITY 自身的约束，不是 mptp 加的规则。REALITY 的
握手探测用的是纯 X25519 的 ClientHello（TLS 1.3 的默认 key share），所以
只接受 P-256、或者只接受混合组 PQ key share 的站点，握手形状都学不到
（表现为中继起不来，或者起来了但通道建不起来）。

### 6.3 怎么筛一个站点

**在中继那台机器上**跑（探测也是从那里发起的）：

```bash
openssl s_client -connect www.bing.com:443 -servername www.bing.com -tls1_3 </dev/null
```

看输出里这一行：

```
Negotiated TLS1.3 group: X25519
```

- 出现含 `X25519` 的组名（`X25519` 或 `X25519MLKEM768`）→ 站点接受 X25519 系列，
  大概率合格；
- 这一行为空、或者握手被打断（`New, (NONE), Cipher is (NONE)`）→ 不合格，换一个；
- `X25519MLKEM768` 是 OpenSSL 3.5+ 的混合组，只说明站点支持 X25519+ML-KEM，
  少数站点仍可能不接受纯 X25519 的 ClientHello——**以中继启动时的探测结果为准**。

权威判据还是中继自己。启动时中继会先做**预检**（连一下 `dest`、做一次 TLS 1.3
握手），再等 REALITY 探测出站点的握手形状（最多等 15 秒）。任何一步不通过都直接
报错退出：

```
server: transport: the site "www.bing.com:443" is not reachable: dial tcp: ...
server: transport: the site "www.bing.com:443" does not answer with TLS 1.3: ...
server: transport: the site "www.bing.com:443" did not answer the handshake probe
```

三条错误的含义不一样，别混：

| 报错 | 说明 |
|---|---|
| `is not reachable` | TCP 连不上：端口写错、DNS 解析不了、站点被墙/被封 |
| `does not answer with TLS 1.3` | 连上了但不是 TLS 1.3：多半是端口写成了明文端口 |
| `did not answer the handshake probe` | TLS 能握手，但 REALITY 需要的握手形状学不到：站点不接受 X25519 系列的 key share |

> 前两条是**预检**给的，报错快、指向准。`dest` 不合格（不支持 X25519）只在第三条
> 里体现——REALITY 的探测会先失败再放弃，站点 TCP 连不上时它会立刻结束，所以
> 「中继起来了但通道建不起来」时，多半是 `dest` 不合格，用 6.3 的命令在中继上
> 再筛一遍。

### 6.4 常见坑

| 坑 | 现象 | 怎么避开 |
|---|---|---|
| 站点不支持 TLS 1.3 | 中继起不来，报 `does not answer with TLS 1.3` | 换一个大站的 HTTPS 入口，用 6.3 的命令先筛 |
| 站点只接受 P-256 / 只接受混合组 key share | 中继起不来，报 `did not answer the handshake probe`；或者起来了但通道建不起来 | 换一个协商出 X25519 的站点 |
| `dest` 端口写错或漏了 | 中继起不来，报 `is not reachable` | `dest` 必须带端口，一般是 `:443` |
| `dest` 在中继那边连不上（被墙 / 被封 / 防火墙） | 中继起不来，报 `is not reachable` | 换站点；确认中继出网正常 |
| `dest` 不合格（不支持 TLS 1.3 / 不接受 X25519） | 中继**起不来**并直接报错（预检 / 探测都会失败） | 用 6.3 的命令在中继上重新筛一个站点 |
| `dest` 和 `server_name` 不是同一个域名 | 探测失败或握手异常 | `dest` 和 SNI 用同一个域名（`dest` 带端口） |
| 站点临时抽风 | 中继起不来 | 换一个稳定的大站 |
| 端口和别的服务撞了 | 中继起不来，报 `bind: address already in use` | 换端口；443 常被 nginx / Xray 占着 |

---

## 7. 常见错误信息对照表

### 7.1 配置校验（`mptp check` 或启动时就会报）

| 报错 | 原因 | 怎么修 |
|---|---|---|
| `server.transport.type: unsupported transport type "vmess"` | `type` 写错了，目前只支持 `"reality"` | 改成 `type = "reality"` |
| `server.transport.listen must not be empty` | 少了 `listen` | 填中继的公开地址 |
| `server.transport.listen must be host:port (got "0.0.0.0")` | `listen` 少了端口 | 写成 `"0.0.0.0:443"` |
| `server.transport.server_name must not be empty` | 少了 `server_name` | 填 SNI，两端一致 |
| `server.transport.dest must not be empty` | 少了 `dest` | 填真实 HTTPS 站点 |
| `server.transport.dest must be host:port (got "www.bing.com")` | `dest` 少了端口 | 写成 `"www.bing.com:443"` |
| `server.transport.private_key must not be empty` | 少了 `private_key` | `mptp keygen` 生成的私钥 |
| `server.transport.private_key must be base64 raw-url encoded (got "...")` | 私钥抄错了（或带了空白/换行） | 原样复制 |
| `server.transport.private_key must decode to 32 bytes (got 5)` | 私钥不是 X25519 私钥（长度不对） | 用 `mptp keygen` 重新生成 |
| `server.transport.short_id must not be empty` | 少了 `short_id` | `mptp keygen` 生成的短 ID |
| `server.transport.short_id must have an even length (got 3)` | 短 ID 是奇数长度 | 一个字节 = 两个 hex 字符，别少抄一个 |
| `server.transport.short_id must be at most 16 characters (got 20)` | 短 ID 太长 | 截到 ≤ 16 个字符 |
| `server.transport.short_id must be a hex string (got "zzzz")` | 短 ID 不是 hex | 只用 `0-9a-f` |
| `client.transport.public_key must ...` | 与私钥那几条同构 | 同上 |

（`client.transport.*` 那几条的字段名换成 `public_key`。）

### 7.2 运行期

| 现象 / 报错 | 原因 | 怎么修 |
|---|---|---|
| `server: transport: the site "..." is not reachable: ...` | 中继连不上 `dest` 站点（预检失败） | 见第 6 节：换站点 / 检查 `dest` 端口 / 检查中继出网 |
| `server: transport: the site "..." does not answer with TLS 1.3: ...` | `dest` 能连上但不是 TLS 1.3（预检失败） | `dest` 的端口多半写成了明文端口；换站点 |
| `server: transport: the site "..." did not answer the handshake probe` | 中继探测 `dest` 的握手**一直没完成**（最多等 15 秒后放弃） | 见第 6 节：换站点 / 检查 `dest` 端口 / 检查中继出网 |
| `listen pve (127.0.0.1:19200): listen tcp ...: bind: address already in use` | 业务监听端口被占（常见于 `[[listeners]]` 和传输的 `listen` 撞了） | 换端口；传输的 `listen` 和业务端口要错开 |
| 家里侧：`[Error] transport/internet/reality: REALITY: received real certificate (potential MITM or redirection)` | **公钥和中继私钥不配对**（中继把客户端当成普通访客，转给了 `dest` 站点） | 重新 `mptp keygen`，把 `public_key` 抄到家里、`private_key` 抄到中继 |
| 家里侧：`level=WARN msg="channel ended" ... err="hello: read tcp ...: connection reset by peer"` | 隧道握手被拒：`short_id` 不一致、密钥不配对、或 `token` 不一致 | 对第 4 节的一致性清单；`short_id` 和 `token` 两处最容易错 |
| 家里侧一直没有 `channel established` | 隧道没打通 | 先看 `transport ready` 有没有，再看上面两条 |
| 家里侧：`socks5=127.0.0.1:xxxxx` 里端口每次都不一样 | 正常：内置传输用的是临时端口 | 无需处理 |
| `unknown proxy requested` | 中继请求了 client 没声明的 proxy 名字 | 与传输无关：核对 `[[proxies]]` 和 `[[listeners]]` 的名字 |
| `dial local failed` | client 连不上本地服务 | 与传输无关：核对 `[[proxies]]` 的 `local` 地址 |

---

## 8. 性能说明

- **启动预热**：REALITY 中继侧要先把 `dest` 站点的握手形状学到手（三个 ALPN
  变体都要学到），这个学习在后台跑。不预热的话，第一条通道会被 REALITY 卡住
  5 秒；mptp 在**启动时**就等它（最多 15 秒），代价由启动承担。
- **建连是毫秒级的**：预热做好之后，实测通道建立 **2.7ms**。
- **隧道里的一切照旧**：探测、smux、选路、条带化的行为和用外置 Xray 时完全一样，
  内置传输只是换了个建立通道的方式。

---

## 9. 相关文件

| 文件 | 内容 |
|---|---|
| `conf/server.example.toml` | 中继配置模板，`[transport]` 段是注释掉的 |
| `conf/client.example.toml` | 家里配置模板，`[transport]` 段是注释掉的 |
| `internal/config/transport.go` | `[transport]` 的校验和 UUID 派生 |
| `internal/transport/` | 内置 REALITY 传输的实现 |

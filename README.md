# mptp

多路隧道代理：在家庭网络和公网中继之间维持**多条加密隧道**，用**实测吞吐**筛选出快路径，
只把业务流量转发到快通道上。

> 解决的实际问题：家宽出口对"可识别的加密长连接"会随机限速——同一时刻建的多条
> 长连接里，一部分被压到很低的速度，另一部分能跑满。frp 只维持一条长连接，
> 一旦抽中慢流就永久卡住；mptp 通过"多通道 + 探测选路"把可用带宽恢复到接近线路上限。

## 架构

```
用户/nginx ──► mptp server (HK)                        mptp client (home)
                │  listener: 127.0.0.1:19200               │
                │      │ 选一条"快"通道                    │
                │      ▼                                    │
                │  channel pool: [REALITY 加密 TCP] x N ◄──┼── 内置 REALITY 传输
                │      │ smux 多路复用                      │   （进程内 SOCKS5）
                │      ▼                                    │
                └──► OPEN <proxy-name> ───────────────────► 连接本地服务
                                                             内网服务:port
```

- **通道**：每条通道是一条经过 Xray REALITY 的独立 TCP 连接，带有独立"抽签"；
- **探测**：通道建立时，server 让 client 分块回环 `probe_bytes` 字节，
  **只统计后半段速率**（避开 TCP 慢启动）；首块超过 `quick_reject_ms` 直接判慢；
  低于 `probe_threshold_mbps` 的通道**立即丢弃**，client 自动重建（重新抽签）。
  探测串行执行，避免多通道互抢上行；client 启动时按 `stagger_ms` 错峰建连；
- **周期复检**：每 `reprobe_interval_seconds` 对空闲通道重新探测，退化到阈值以下的
  通道会被移出池并断开（client 自动重连重抽签）；
- **选路**：每个通道同时记录**实测速率**和**实测往返时延（RTT）**，server 选路时按
  「预计这条流多久能跑完」打分，而不是单纯挑连接数最少的通道：
  `score = RTT + (该通道在跑流数 + 1) × 4MiB × 8 / 速率`。
  同一条线路上不同通道的速率能差一个数量级，而 RTT 只差几十毫秒，
  所以带宽项必须主导——否则一个大文件会被甩到慢隧道上，而快隧道空转。
  RTT 作为基础项，让空闲的快隧道排在空闲的慢隧道前面；流数项让已经
  跑满的通道给空闲通道让位，并发连接因此摊到整个通道池上。
  等待通道时是**事件唤醒**（通道集合一变就通知），不是每 20ms 轮询。
- **条带化**：一条业务连接可以拆成块，摊到多条通道上传输（`stripe_width`）。
  单条流的速度上限本来是它所在通道的速率，而线路的上行能跑更高——
  差的那部分只有并发才能吃到。条带化让**单条**流也能用上多条的速率：
  bridge 把本地服务的响应切成块、按 `seq` 轮转分摊到各条通道，relay 再按 `seq`
  还原成一条有序的字节流。
  代价是：这条流的速度由**最慢**的那条通道决定，而且中途掉一条通道整条连接就
  失败（字节流会断在半路，没法降级成"少几条通道继续跑"）。默认关闭。
- **复用**：通道通过后包在 smux 会话里（窗口 4MB / 帧 64KB），每条业务连接是一个 smux stream；
- **声明式**：client 声明 `[[proxies]]`，server 声明 `[[listeners]]`，
  server 只发送 proxy 名字，**不能指挥 client 连接任意地址**。
- **多客户端**：一个 relay 可以同时服务多台 bridge（家里不同的机器各跑一个 client）。
  每台 bridge 用 `client_id` 表明身份，每条 listener 用 `client` 指定它归属哪台，
  选路时只在那个 client 自己的通道里挑。没有这一层隔离，`OPEN <proxy>` 会被发到
  别人的通道上，proxy 名字在那边不存在，连接直接失败。
  只跑一个客户端时两边都可以留空（未命名池，等价于旧行为）。
- **内置传输**：REALITY 内核（Xray core v1.260327.0）**直接编进 mptp 二进制**，
  两端不用再单独跑一个 Xray 进程，也不用再维护第二份 Xray 配置——整个部署形态
  变成 frp 那种「**一个二进制 + 一份配置**」。通道池里那几条 REALITY 加密 TCP
  就是内置传输提供的；不启用 `[transport]` 时则退回外置 Xray 的老路径（仍兼容）。

## 构建

```bash
make build          # 产出 bin/mptp（静态编译）
make vet test
```

版本号在链接期注入（`-X`），源码里的 `internal/version/version.go` 只是兜底默认值，
所以**必须**是 `var` 而不是 `const`。

## 快速开始

### 方式 A：内置传输（推荐，一个二进制 + 一份配置）

REALITY 内核已经编进 mptp，两端都不用再单独跑 Xray。

1. 在**中继**上生成 REALITY 密钥对和短 ID：

   ```bash
   mptp keygen
   # relay side ([transport] of server.toml)
   private_key = "..."
   # bridge side ([transport] of client.toml)
   public_key = "..."
   # both sides
   short_id = "..."
   ```

2. 写两份配置。模板见 `conf/server.example.toml`、`conf/client.example.toml`，
   把示例里 `[transport]` 段每一行的 `# ` 去掉就是启用内置传输：

   **server.toml**（中继）：

   ```toml
   channel_listen = "127.0.0.1:19201"   # 内置传输在本机连它，不要暴露公网
   token = "<两端一致的长随机串>"

   [transport]
   type = "reality"
   listen = "0.0.0.0:443"              # REALITY 入站的公开地址
   server_name = "www.bing.com"         # SNI，两端必须一致
   dest = "www.bing.com:443"            # 借证书用的真实 HTTPS 站点
   private_key = "<keygen 的 private_key>"
   short_id = "<keygen 的 short_id>"     # 两端必须一致
   fingerprint = "chrome"
   ```

   **client.toml**（家里）：

   ```toml
   server_addr = "<中继公网地址>:443"    # = 中继 [transport].listen 的地址
   token = "<和 server.toml 一致>"        # VLESS UUID 由 token 派生，不用另配
   # socks5 不用写：内置传输自带一个进程内 SOCKS5

   [transport]
   type = "reality"
   server_name = "www.bing.com"          # SNI，两端必须一致
   public_key = "<keygen 的 public_key>"
   short_id = "<keygen 的 short_id>"      # 两端必须一致
   fingerprint = "chrome"
   target = "127.0.0.1:19201"            # 中继的通道监听地址
   ```

3. 启动（先中继，后家里）：

   ```bash
   # 中继
   mptp server -c /etc/mptp/server.toml
   # 家里
   mptp client -c /etc/mptp/client.toml
   ```

   中继启动时会先探测 `dest` 站点的握手（最多等 15 秒），探测一直没完成会直接
   报错退出。

4. 验证：

   ```bash
   curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:19200/  # server 侧
   mptp check -c /etc/mptp/server.toml
   ```

   通道建立是毫秒级的：REALITY 的握手形状在启动时就已经预热好，
   不用把代价留给第一条通道。

字段说明、两端一致性清单、`dest` 站点的要求与排错见 `docs/TRANSPORT.md`。

### 方式 B：外置 Xray（旧方式，仍然兼容）

配置里不写 `[transport]` 就是这条路径：家里另外跑一个 Xray REALITY 客户端暴露
本地 SOCKS5，中继另外跑一个 Xray REALITY 入站把连接转到通道监听器，
mptp 两端之间走普通 TCP 通道。

1. 家里机器启动 Xray 客户端，暴露本地 SOCKS5（例如 `127.0.0.1:11081`），
   通过 REALITY 连接 HK 的入站；
2. HK：

   ```bash
   mptp server -c /etc/mptp/server.toml
   ```

3. 家里（client.toml 里要写 `socks5 = "127.0.0.1:11081"`）：

   ```bash
   mptp client -c /etc/mptp/client.toml
   ```

4. 验证：

   ```bash
   curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:19200/  # server 侧
   mptp check -c /etc/mptp/server.toml
   ```

## 配置

见 `conf/server.example.toml`、`conf/client.example.toml`。

| 服务端 | 说明 |
|---|---|
| `channel_listen` | 通道监听地址（**不要公网开放**，只允许 relay 本机来源）。启用 `[transport]` 时**必须**是回环地址，写公网地址启动会直接报错 |
| `token` | 通道认证 token（HMAC 握手）；**两端必须一致**，REALITY 的 VLESS UUID 也由它派生 |
| `pool_size` | 期望维持的快通道数量（建议 ≥ 并发连接数/4） |
| `probe_bytes` / `probe_threshold_mbps` | 探测大小（必须是 256KiB 的整数倍且 ≤ 1MiB）与快通道阈值 |
| `quick_reject_ms` | 首块探测超过该时长直接判慢（加速预热） |
| `reprobe_interval_seconds` | 空闲通道周期复检间隔（**写 0 = 关闭**；不写则用默认 60s） |
| `metrics_listen` | Prometheus 文本指标监听（空 = 关闭） |
| `queue_timeout_seconds` | 无快通道时用户连接排队时长 |
| `stripe_width` | 一条业务连接摊到几条通道（**默认 1 = 关闭**；2–16 开启条带化） |
| `[[listeners]]` | nginx upstream 指向的本地端口 → 名字 |
| `[transport]` | 内置 REALITY 传输段（见下）；**不写 = 关闭内置传输**，退回普通 TCP 通道 |

| 客户端 | 说明 |
|---|---|
| `server_addr` | server 地址；**有 `[transport]` 时写中继的公开地址**（内置传输用它去连中继，不是通道监听端口） |
| `socks5` | 本地 Xray SOCKS5（空 = 直连，仅测试用）；**有 `[transport]` 时不用写**，内置传输自带进程内 SOCKS5 |
| `pool_size` | 并发通道数 |
| `[[proxies]]` | 名字必须与 server 的 listener 一一对应 |
| `[transport]` | 内置 REALITY 传输段（见下） |

### `[transport]` 字段

| 服务端 `[transport]` | 说明 |
|---|---|
| `type` | `"reality"`（目前只有这一种） |
| `listen` | REALITY 入站对外监听的公开地址，例如 `"0.0.0.0:443"` |
| `server_name` | SNI，**两端必须一致** |
| `dest` | 借证书用的真实 HTTPS 站点（`host:port`），要求 TLS 1.3 + X25519 |
| `private_key` | 中继的 REALITY 私钥（`mptp keygen` 生成） |
| `short_id` | 两端必须一致的短 ID（hex、偶数长度、≤ 16 字符） |
| `fingerprint` | 客户端模拟的 TLS 指纹，默认 `"chrome"`（中继侧用不上） |

| 客户端 `[transport]` | 说明 |
|---|---|
| `type` | `"reality"`（目前只有这一种） |
| `server_name` | SNI，**两端必须一致** |
| `public_key` | 中继 REALITY 私钥对应的公钥 |
| `short_id` | 两端必须一致的短 ID |
| `fingerprint` | 模拟的 TLS 指纹，默认 `"chrome"` |
| `target` | 隧道内请求的地址，默认 `"127.0.0.1:19201"`；**只有中继跑外置 Xray 时才重要** |

完整细节见 `docs/TRANSPORT.md`。

## 内置传输（`[transport]`）

### 两种传输类型：`tls`（推荐）和 `reality`

| `type` | 证书 | 适合 |
|---|---|---|
| **`tls`** | 中继自己域名的**真证书**，客户端验得过 | 有域名、能申请公共 CA 证书（推荐） |
| `reality` | 借来的握手，证书对公网 CA **验不过** | 没有域名 |

家宽的 DPI 会把「证书验不过」的加密长连接限速，而且限的是**这一类流量的总量**，
不是每流上限——所以多开通道也不能突破。有域名就用 `tls`：

```toml
# 中继侧
[transport]
type = "tls"
listen = "127.0.0.1:7003"                    # 建议留在回环，前面用 nginx/haproxy 按 SNI 转
server_name = "mptp.example.com"
certificate_file = "/etc/letsencrypt/live/example.com/fullchain.pem"
key_file = "/etc/letsencrypt/live/example.com/privkey.pem"

# 家里侧
[transport]
type = "tls"
server_name = "mptp.example.com"             # 两端必须一致
fingerprint = "chrome"
target = "127.0.0.1:19201"
```

要点：

- **证书链必须验得过**。用公共 CA 签的证书（Let's Encrypt 等），客户端
  按系统根证书验。中继监听留在回环、前面用 nginx/haproxy 按 SNI 分流，这样
  流量从 **443** 出去——只有 443 上的、验得过证书的 TLS 不被限速。
- **`tls` 类型不需要密钥对**：`mptp keygen` 是给 `reality` 用的。
- VLESS UUID 仍然由 `token` 派生，两端一致就行。

### 为什么现在能做到「一个二进制 + 一份配置」

以前这套部署是**两个进程、两份配置**：家里跑一个 Xray（REALITY 客户端，暴露
SOCKS5），中继跑一个 Xray（REALITY 入站，把连接转到 mptp 的通道监听），
mptp 自己只管通道池和选路。除了要装两个东西，Xray 那份配置还得和 mptp 的
配置对得上（端口、密钥、监听地址），改一个地方容易忘另一个。

现在 REALITY 内核（Xray core v1.260327.0）**编进了 mptp 二进制**，
传输配置写进 mptp 自己的 TOML：

- **中继**：`[transport]` 段声明 REALITY 入站，内置传输把收到的连接全部重定向到
  它自己的通道监听器（所以中继不是开放代理）；
- **家里**：`[transport]` 段声明 REALITY 出站，内置传输自带一个进程内 SOCKS5
  （只监听 `127.0.0.1` 的临时端口），mptp 的 bridge 代码一行没改——它照样说
  SOCKS5，只是对面接的是内置传输而不是外部 Xray；
- 通道探测、smux 复用、选路、条带化这些逻辑**完全不变**，变的只是"通道怎么被
  建立起来"。

**UUID 不用配**：REALITY 需要的 VLESS UUID 由 mptp 的 `token` 派生
（`config.UUIDFromToken`）。两端同一个 `token` 就得到同一个 UUID，
所以**只维护一个密钥**。

### 两端必须一致的东西

| 值 | 中继侧 | 家里侧 |
|---|---|---|
| `server_name`（SNI） | `[transport].server_name` | `[transport].server_name` |
| `short_id` | `[transport].short_id` | `[transport].short_id` |
| `token`（派生 VLESS UUID） | 顶层 `token` | 顶层 `token` |
| REALITY 密钥对 | `[transport].private_key` | `[transport].public_key` |
| `fingerprint` | 用不上 | `[transport].fingerprint` |

另外：中继的 `[transport].listen` 必须和家里 `server_addr` 对得上——
**`server_addr` 写的是中继的公开地址**（`listen` 那个），不是通道监听端口。

### `dest` 站点的要求

`dest` 是 REALITY **借证书**用的真实 HTTPS 站点，硬性要求：

- 必须支持 **TLS 1.3**；
- 必须接受 **X25519 系列的 key share**。

不是所有站点都满足——这是 REALITY 自身的约束，不是 mptp 加的。
中继启动时会**先预检**这个站点（连一下、做一次 TLS 1.3 握手），再等 REALITY
探测出它的握手形状（最多等 15 秒）；任何一步不通都直接报错退出，不会等到建通道
时才发现：

```
server: transport: the site "www.bing.com:443" is not reachable: ...
server: transport: the site "www.bing.com:443" does not answer with TLS 1.3: ...
server: transport: the site "www.bing.com:443" did not answer the handshake probe
```

选站点的办法、常见坑和错误信息对照表见 `docs/TRANSPORT.md`。

## 协议 v1

```
magic "MPTP" (4) | version (1) | type (1) | payload len (4, LE) | payload
```

| 帧 | 方向 | 说明 |
|---|---|---|
| `HELLO` | client→server | `nonce(16) || HMAC-SHA256(token, nonce)(32)` |
| `HELLO_OK` / `AUTH_ERR` | server→client | 认证结果 |
| `PING` | server→client | 8 字节随机 nonce，用于测 RTT |
| `PONG` | client→server | 原样回显 `PING` 的 payload |
| `PROBE` | server→client | `uint32 n`，要求回环 n 字节（256KB 一块） |
| `PROBE_ACK` | client→server | 每块 256KB，共 n/256KB 帧；relay 只用后半段计算速率 |

握手时 server 把 `PING` 和 `PROBE` **背靠背**发出：client 读到 `PING` 立刻回 `PONG`，
不等 `PROBE`，所以测 RTT **不额外消耗一个 RTT**，也不拖慢握手。`PONG` 的 payload
必须与 `PING` 完全一致，否则说明会话已经错位，该通道直接丢弃。

探测通过后，该 TCP 连接升级为 smux 会话；每个业务连接是一个 smux stream，
stream 首行是 `OPEN <proxy-name>`，client 回复 `OK` 或 `ERR <reason>`，随后为原始字节流。

复检走的是同一条 stream 上的**命令序列**，不是一条一个命令：

| 命令 | 方向 | 说明 |
|---|---|---|
| `PING` | server→client | 复检时刷新 RTT，client 回 `PONG` |
| `PROBE <n>` | server→client | 回环 n 字节，用来复测速率 |
| `OPEN <name>` | server→client | 打开业务连接（单通道） |
| `OPEN <name> <transfer-id> <width>` | server→client | 打开业务连接（条带化，`width` 条通道共用） |

命令与后续的裸字节共用同一个 `bufio.Reader`——新建一个 reader 会把上一个 reader
已经缓冲的字节丢掉，导致探测长度错位或隧道首段字节丢失。

### 条带化的数据阶段

条带化连接在命令阶段之后分成两个方向：

- **请求方向**（server→client）：裸字节，走第一条 stream。请求没有块头，也就没有
  顺序信息，没法摊开，所以只走一条；
- **响应方向**（client→server）：每条 stream 上一串**块**：

  ```
  seq (uint32, LE) | len (uint32, LE) | payload
  ```

  `seq` 是**整条连接内全局递增**的块序号。bridge 按 `seq % width` 把块轮转分摊到
  各条通道，各条通道是独立的 TCP 流，到达顺序不保证，relay 靠 `seq` 还原顺序。

relay 侧的重组器对内存有上限：乱序缓存 64MiB（超了说明通道严重失衡，判定整条连接
失败），就绪队列 4MiB（写侧跟不上时让读取方阻塞，形成对用户的背压而不是无限缓存）。
所有 stream 都结束后会先把缓存里的块刷完；如果中间缺号，判定响应被截断，整条连接
失败——悄悄少发一段字节比直接失败更糟。

## 设计原则

- **不自己实现加密**：外层用 Xray REALITY（伪装成普通 HTTPS），本项目只做多路选路；
  REALITY 内核是**直接编进二进制**的第三方内核（Xray core v1.260327.0），
  mptp 不自己实现任何加密算法；
- **v1 只做 TCP**：现有隧道全部是 TCP；UDP 预留扩展位（`transport.go` 里 `udp: false`），
  需要时再开；
- **不做开放代理**：server 只能请求 client 已声明的 proxy 名字；通道端口不应暴露公网；
- **keepalive 5 秒**：家宽到中继的链路上有中间设备会清理空闲连接。smux 的 keepalive
  间隔必须短于这个清理窗口，否则通道被掐断 → 桥侧重连 → 池子被死通道占满 →
  新通道以「池满」被丢弃，形成雪崩。通道上一直有流量，中间设备就不会去清理它；
- **frp 保留**：作为 OOB 与回滚通道。

> 实测数据、延迟归因、性能结论不放在 README 里，统一存在私有知识库
> （`mptp-knowledge`）。README 只保留架构叙述和操作教程。

## 三种传输类型怎么选

| type | 长什么样 | 适合 |
|---|---|---|
| `tls` | 中继自己终结 TLS，用自己的域名和真证书 | 自己的域名，愿意单独开一个 SNI |
| `ws` | TLS 由前面的 web 服务器终结，隧道藏在站点的某个路径后面 | 想把隧道藏在现有站点里 |
| `reality` | 借用第三方的 TLS 握手 | 没有自己的域名 |

`ws` 从外面看就是一次普通的 HTTPS 访问：证书验得过，路径混在站点自己的
路径里，主动探测只会看到那个站点。代价是 TLS 的终结要交给 web 服务器，
所以中继前面得有一个（nginx、caddy 都行）。

```toml
# 中继：只说明文 WebSocket，TLS 交给前面的 web 服务器
[transport]
type = "ws"
listen = "127.0.0.1:7003"
server_name = "mptp.example.com"
path = "/mptp-tunnel"

# 桥侧：直连那个 web 服务器的 443
[transport]
type = "ws"
server_name = "mptp.example.com"
path = "/mptp-tunnel"
```

web 服务器那边要把这个路径转给中继（nginx）：

```nginx
location = /mptp-tunnel {
    proxy_pass http://127.0.0.1:7003;
    proxy_http_version 1.1;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $connection_upgrade;
    proxy_read_timeout 3600s;
    proxy_send_timeout 3600s;
    proxy_buffering off;
}
```

## 多站点（按 frp 模式）

mptp 和 frp 一样是**一个 client 对一个 server**：需要连几个站点，就跑几组
（relay + client），各自一份配置。**client 不监听任何端口**，所以同一台机器上
跑多个 client 实例零端口冲突。

```
家里（bridge）                     HK（中继）            JP（中继）
mptp client (hk.toml)  ─────────▶ mptp server (hk.toml)
mptp client (jp.toml)  ─────────▶                     mptp server (jp.toml)
```

每组各自独立的 token、通道池、指标。中继侧仍只发送 proxy 名字，不会指挥
client 连接任意地址。

## 与 frp 的关系

mptp 借用了 frp 的"控制/数据连接分离 + work conn 池 + 声明式配置"的思路，
但补上了 frp 缺失的能力：**按实测吞吐选路**（frp 的 work conn 池是 FIFO，健康检查只看连通性），
以及**条带化**（一条业务连接拆块摊到多条通道，突破单连接限速）。

> 两者的实测差距、延迟归因、优化方案都记在私有知识库 `mptp-knowledge` 里。
> 仓库内不放这些数据（含真实 IP / 域名 / token）。

## 指标（Prometheus 文本格式）

`metrics_listen` 启用后访问 `http://<addr>/metrics`：

| 指标 | 类型 | 说明 |
|---|---|---|
| `mptp_channels_healthy` | gauge | 当前健康通道数 |
| `mptp_channel_rate_mbps{id}` | gauge | 每条通道最近一次实测速率 |
| `mptp_channel_rtt_ms{id}` | gauge | 每条通道最近一次实测往返时延 |
| `mptp_channel_streams{id}` | gauge | 每条通道当前活跃业务流数 |
| `mptp_streams_active` | gauge | 活跃业务流数 |
| `mptp_stripe_width` | gauge | 当前配置的条带宽度（1 = 关闭） |
| `mptp_striped_transfers_total` | counter | 条带化连接数 |
| `mptp_channel_accepted_total` | counter | 通过探测入池的通道数 |
| `mptp_channel_slow_dropped_total` | counter | 建立时探测太慢被丢弃的通道数 |
| `mptp_channel_reprobe_ok_total` | counter | 复检通过的次数 |
| `mptp_channel_reprobe_slow_dropped_total` | counter | 复检退化被移出池的次数 |
| `mptp_user_conns_total` / `mptp_user_conns_rejected_total` | counter | 用户连接总数 / 无通道被拒数 |
| `mptp_uptime_seconds` | gauge | 进程运行时长 |

## 状态

- **P1（已完成）**：单二进制、通道池、吞吐探测、smux 复用、声明式配置、静态编译；
- **P2（已完成）**：Prometheus 指标、周期复检 + 慢通道 drain、快速拒绝预热优化、
  客户端探测应答、错峰启动、e2e 覆盖指标与复检；
- **P3（进行中）**：
  - ✅ **RTT 测量**：握手期用 `PING`/`PONG` 测每条通道的往返时延，复检时刷新；
  - ✅ **带宽/时延感知选路**：按预计完成时间打分选通道，事件唤醒代替 20ms 轮询；
  - ✅ **goreleaser 发布**：多架构产物 + checksum + GitLab Release，见 `docs/RELEASE.md`；
  - ⬜ 平滑重载（SIGHUP）：改阈值/加 listener 不重启（改 listener 目前要重启）；
  - ⬜ 可选 mTLS：外层已是 REALITY，收益有限，优先级低；
  - ⬜ 24h 浸泡测试、灰度上生产；
- **P4（已完成）**：**条带化（striping）**——一条业务连接拆成块摊到多条通道上，
  单条流不再被单条通道的速率卡住。
  `stripe_width` 控制宽度，**默认 1 = 关闭**；生产环境建议设成 `4`（8 条池留一半余量），
  上线前请先在真链路上做 A/B 实测。
- **P5（待做）**：
  - ⬜ 平滑重载（SIGHUP）：改阈值/加 listener 不重启（改 listener 目前要重启）；
  - ⬜ 条带化的链路容错：中途掉一条通道目前整条连接失败，可以考虑降级到剩余通道
    （需要给块加"流边界"标记才能安全续传）；
  - ⬜ 可选 mTLS：外层已是 REALITY，收益有限，优先级低；
  - ⬜ 24h 浸泡测试、灰度上生产。
- **P6（已完成）**：**内置 Xray 传输**——Xray core v1.260327.0 编进二进制，
  REALITY 传输用 `[transport]` 段声明，**一个二进制 + 一份配置**即可部署，
  不再需要两端各跑一个 Xray 进程、各维护一份 Xray 配置。
  VLESS UUID 由 `token` 派生，**只维护一个密钥**；`mptp keygen` 生成密钥对和短 ID；
  启动时预热握手形状，通道建立是毫秒级的。
  外置 Xray 的老路径仍然兼容（不写 `[transport]` 即启用）。
  细节见 `docs/TRANSPORT.md`。

## 发布

```bash
make release-goreleaser    # 需要在打了 tag 的提交上跑
make release-snapshot      # 本地预演：出产物但不发布
make release-check         # 只校验 .goreleaser.yaml
```

细节见 `docs/RELEASE.md`。

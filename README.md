# mptp

多路隧道代理：在家庭网络和公网中继之间维持**多条加密隧道**，用**实测吞吐**筛选出快路径，
只把业务流量转发到快通道上。

> 解决的实际问题：家宽出口对"可识别的加密长连接"会随机限速（约 60% 的 TCP 流被压到 2–3 Mbps，
> 40% 能跑满）。frp 只维持一条长连接，一旦抽中慢流就永久卡住；
> mptp 通过"多通道 + 探测选路"把可用带宽恢复到接近线路上限。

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
                                                             192.168.1.x:port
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
  同一条线路上的通道速率能差 30 倍（2–3 Mbps vs 85 Mbps），而 RTT 只差几十毫秒，
  所以带宽项必须主导——否则一个大文件会被甩到 2 Mbps 的慢隧道上，而 85 Mbps 的
  隧道空转。RTT 作为基础项，让空闲的快隧道排在空闲的慢隧道前面；流数项让已经
  跑满的通道给空闲通道让位，并发连接因此摊到整个通道池上。
  等待通道时是**事件唤醒**（通道集合一变就通知），不是每 20ms 轮询。
- **条带化**：一条业务连接可以拆成块，摊到多条通道上传输（`stripe_width`）。
  bridge 把本地服务的响应切成 64 KiB 块、按 `seq` 轮转分摊到各条通道，
  relay 再按 `seq` 还原成一条有序的字节流。

  **这是 mptp 相对 frp 的核心价值。** 2026-12-12 真链路交替 A/B 实测：

  | | 单流 | 8 流 | 倍数 |
  |---|---|---|---|
  | 吞吐 | 1.86 MB/s（14.9 Mbps） | 6.43 MB/s（51.4 Mbps） | **3.45×** |

  两个区间完全不重叠（单流 1.37–4.28，8 流 5.21–7.36 MB/s）。
  **不开条带 = 只拿到 29% 的潜力**（相对 frp 5.7× vs 19.8×）。

  代价是：这条流的速度由**最慢**的那条通道决定，而且中途掉一条通道整条连接就
  失败（字节流会断在半路，没法降级成"少几条通道继续跑"）。
  **默认 1 = 关闭**，但生产上强烈建议设成 `4`（8 条池留一半余量）。
- **复用**：通道通过后包在 smux 会话里（窗口 4MB / 帧 64KB），每条业务连接是一个 smux stream；
- **声明式**：client 声明 `[[proxies]]`，server 声明 `[[listeners]]`，
  server 只发送 proxy 名字，**不能指挥 client 连接任意地址**。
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

   通道建立是毫秒级的（实测 2.7ms）：REALITY 的握手形状在启动时就已经预热好，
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

| `type` | 证书 | 真链路带宽（家宽→香港，2026-12-11 实测） |
|---|---|---|
| **`tls`** | 中继自己域名的**真证书**，客户端验得过 | **38–55 Mbps** |
| `reality` | 借来的握手，证书对公网 CA **验不过** | 2.6–2.7 Mbps |

家宽的 DPI 会把「证书验不过」的加密长连接限速，而且限的是**这一类流量的总量**
（8 条通道加起来还是 2.6 Mbps）。所以真链路上要用 `tls`：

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
server_name = "mptp.example.com"    # 两端必须一致
fingerprint = "chrome"
target = "127.0.0.1:19201"
```

要点：

- **证书链必须验得过**。用公共 CA 签的证书（Let's Encrypt 等），客户端
  按系统根证书验。中继监听留在回环、前面用 nginx/haproxy 按 SNI 分流，这样
  流量从 **443** 出去——实测只有 443 上的、验得过证书的 TLS 不被限速。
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
- **v1 只做 TCP**：现有隧道全部是 TCP；UDP 预留扩展位，实测裸 UDP 上行未被限速，但暂无需求；
- **不做开放代理**：server 只能请求 client 已声明的 proxy 名字；通道端口不应暴露公网；
- **frp 保留**：作为 OOB 与回滚通道。

## 实测

环境：HK relay ↔ 家宽（中国移动）经 Xray REALITY（SNI `www.bing.com`），2026-12-10 晚高峰。

| 项目 | 结果 |
|---|---|
| 通道探测 | 快通道 51–89 Mbps 入池；慢通道 1.5–4.5 Mbps 被丢弃 |
| 预热（填满 6 通道） | 约 35 秒（快速拒绝生效） |
| 单流 20MB | 2.69s，**7.4 MB/s（60 Mbps）** |
| 4 并发 4×200MB | 83.6s，**9.56 MB/s（76 Mbps）** |
| 周期复检（30s） | 22 次通过、3 次退化通道被移出重建 |
| 同时段 frp 对照 | 0.31–0.36 MB/s（约 2.5–2.9 Mbps） |

### 条带化真链路 A/B（2026-12-12）

**测量方法很重要：串行测 1/2/4/8 流得到的是非单调结果**（2 流 69.5 > 4 流 60.6 >
8 流 48.2 Mbps），因为这条链路的限速**时变**，串行测量不可比。
**下表是交替 A/B**（每轮先测单流、再测 8 流，6 轮），控制时间变量。

| 轮次 | 单流 MB/s | 8 流 MB/s | 倍数 |
|---|---|---|---|
| 1 | 4.28 | 6.37 | 1.49× |
| 2 | 3.29 | 5.21 | 1.58× |
| 3 | 1.37 | 7.07 | 5.16× |
| 4 | 1.95 | 7.36 | 3.77× |
| 5 | 1.69 | 6.49 | 3.84× |
| 6 | 1.78 | 6.20 | 3.48× |
| **中位** | **1.86（14.9 Mbps）** | **6.43（51.4 Mbps）** | **3.45×** |

**两个区间完全不重叠：单流 1.37–4.28，8 流 5.21–7.36 MB/s。**

三条结论：

1. **单条连接被限速在 1.4–4.3 MB/s。** 无论选路多准，单个业务连接的上限就是
   单通道速率——「多通道 + 筛选」这个策略本身有天窗。
2. **只有条带化能突破。** `stripe_width=1` 时，mptp 相对 frp 只有 5.7×；
   开条带后是 **19.8×**。**不开条带等于只拿到 29% 的潜力。**
3. **`stripe_width=4` 已接近池的上限**（8 流 6.43 vs 4 流 6.31，在噪声内），
   开 8 纯属浪费——池只有 8 条，开 8 会把整个池吃光。

> ⚠️ **同时发现一个测量 bug**：`mptp_channel_rate_mbps` 报告 20–310 Mbps，
> 比真实值（1.4–4.3 MB/s = 11–34 Mbps）虚高 1–7 倍且无规律。
> 根因是 `MaxStreamBuffer = 4 MiB` 远大于探测包 `1 MiB`——整个探测被缓冲区吞掉，
> `tailRate()` 的 `tailElapsed` 趋近 0。**这会让选路按噪声挑通道。**
> 修法（被动测量）见 `docs/OPTIMIZE-MPTP.md` T1。

### frp 对照（2026-12-13，同期同链路）

| 通路 | 吞吐 | 相对 frp |
|---|---|---|
| **frp 隧道**（HK:18006 → 桥侧:22） | **0.33 MB/s（2.6 Mbps）** | 1.0× |
| **mptp 单通道** | 1.86 MB/s（14.9 Mbps） | **5.7×** |
| **mptp 8 通道条带** | 6.43 MB/s（51.4 Mbps） | **19.8×** |

frp 20 MB 传输耗时 **59–65 秒**，两次独立测量一致（0.31 / 0.34 MB/s）。

### 受控环境复现（`scripts/bench-wan.sh`）

真链路的限速是运营商行为，没法复现。基准测试在本机造一条像家宽↔中继的链路：
一对 veth 当广域网（**100 Mbps、RTT 30 ms、丢包 0.2%**），再用一个**每连接
单独限速**的代理把每条可识别的长连接压到 **3 Mbps**——正是家宽对加密长连接做的
事。每条连接各拿一份额度，所以并发的连接数就是能吃到的总带宽。

用**真实二进制**（`mptp server` / `mptp client`）和 `scripts/bench.sh` 跑，
4 MiB 载荷：

| 场景 | 吞吐 | 通道上的流 | 说明 |
|---|---|---|---|
| 单通道（frp 式，无传输） | **3.0 Mbps** | 1 条流 / 1 条通道 | 一条流，一份额度 |
| 单通道 + 内置 REALITY 传输 | **2.9 Mbps** | 1 条流 / 1 条通道 | **传输层没有吃掉任何带宽** |
| 8 通道 + 内置传输，**不条带** | **3.1 Mbps** | 1 条流 / 1 条通道 | **池子大没用**：一条业务连接仍然只骑一条通道 |
| 8 通道 + 内置传输，**条带化** | **29.5 Mbps** | 8 条流 / 8 条通道 | 一条业务流摊到 8 条通道，拿到 8 份额度 |
| 8 通道 + 内置传输，**8 条并发业务连接** | **24.8 Mbps** | 8 条流 / 8 条通道 | 并发自然摊开，每条 3.1 Mbps |
| 8 通道 + **无传输**，8 条并发业务连接 | **24.3 Mbps** | 8 条流 / 8 条通道 | 不带传输也一样，传输不是瓶颈 |

三条结论：

1. **带宽来自并发，不是连接数。** 池子开到 8 条，单条业务连接照样只有 3 Mbps——
   它只骑一条通道，就只拿一份额度。池子是「并发能用几份额度」的上限，不是
   单连接的加速器。
2. **条带化把「一条业务连接只能用一条通道」这个限制去掉**，所以单个大文件也能
   吃满整池（29.5 Mbps ≈ 8 × 3.7）。代价是这条流的速度由**最慢**的那条通道
   决定，且中途掉一条通道整条连接就失败（没法降级成「少几条继续跑」）。
3. **内置 REALITY 传输不吃带宽**（2.9 vs 3.0 Mbps），它只增加一次握手和一层
   加密。

所以怎么配取决于负载：**单个大文件**要开 `stripe_width`；**多个并发请求**靠
并发本身摊开就行，不用条带化。

复现：`scripts/bench-wan.sh [MiB] [并发数] [场景过滤]`（需要 root，建 veth 要
`CAP_NET_ADMIN`）。loopback 上的轻量版：`go run ./test/bench`。

### 真链路实测：`scripts/bench.sh`

在中继上跑，测一条已经跑起来的隧道（只测量，不改配置）：

```bash
scripts/bench.sh http://127.0.0.1:19200/big.bin http://127.0.0.1:9911 [并发数]
```

输出吞吐、耗时，以及中继侧的通道状态（健康通道数、每通道 RTT、每通道速率、
条带宽度、丢弃的慢通道数）。

### 三种传输类型怎么选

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

## 真实家宽链路实测（2026-12-11）

在家宽侧 ↔ 香港的真实链路上实测（家宽 → 香港方向，上行）。

**先说结论：限速的触发条件是「对端证书链验不过」，而且只在 443 上才放行。**
把传输层换成「443 + 自己域名的真证书」之后，带宽从 2.6 Mbps 回到 **38–55 Mbps**。

限速是怎么来的，用同一时刻的对照测出来的（**每一组都是连着测的**，因为这条
链路的容量在晚高峰里波动很大：同一份 TLS 测试在不同时刻差 3 倍）：

| 流量形态 | 家宽 → 香港 上行 |
|---|---|
| TLS @443，证书链有效 | **74–201 Mbps** |
| TLS @443，证书链验不过（REALITY） | **3.3 Mbps** |
| TLS @7000，证书链有效 | **2.6–3.9 Mbps** |
| TLS @7000，自签证书 | **3.0–4.6 Mbps** |
| 纯 TCP @7000（压根没有 TLS） | **2.0–11.0 Mbps** |
| SSH @22 | **8.8–48 Mbps** |
| frp（SSH 隧道，同方向） | **1.5 Mbps** |

`ws` 传输（藏在 nginx 后面，用站点自己的证书）实测同样不限速：单连接
**46–60 Mbps**，8 条通道条带化 **68.6 Mbps**，5 分钟零断连。

### 每个 HTTP 请求都要付一次首字节的代价

这条链路上**一个新的 HTTP 请求**要 380–540 毫秒才拿到第一个字节，而同一台
机器内部只要 14 毫秒、裸 TLS 只要 37 毫秒。

所以「把数据分成一串独立的 HTTP 请求」这种做法在这条链路上注定跑不动
带宽：每个数据块都要付一次这个代价。实测确实如此——单连接只有
3.2–5.1 Mbps，8 条通道条带化也只有 11.5 Mbps，而 `ws` 是 46–60 Mbps 和
68.6 Mbps。

把每个请求调大、去掉请求之间的间隔，都没有改变结果：瓶颈是往返本身，不是
请求的大小或频率。

这条链路适合的是**一条长连接**（`ws` 或 `tls`），不是一串短请求。

### 延迟

家宽到香港这条链路上的延迟（2026-12-12）：

| 测什么 | 数字 |
|---|---|
| ICMP ping（裸链路） | **38 ms** |
| 裸 TCP 往返 | **38–41 ms** |
| **隧道内的往返（ws）** | **99–108 ms** |
| 端到端（一来一回，隧道走两趟） | **206 ms** |

每条通道的往返由中继侧测量，结果在 `mptp_channel_rtt_ms` 里。

### 这 60 ms 在哪：**不是 haproxy，是桥侧 `.49` 的透明代理**

> **2026-12-12 更正。** 本节原先写的是「多出来的 61 ms 是 haproxy 那一层加的」。
> 在真实链路上做完 A/B 之后，**这个结论是错的** —— 见下。

**真正的 A/B：同一个桥侧，只把 HK 的目标 IP 从 `.49`（默认网关）挪到 `.1`，测完还原。**

| 路径 | TLS 握手 | 隧道 RTT |
|---|---|---|
| 桥侧默认（经 `.49`） | **0.82–1.03 s** | **100–108 ms** |
| 加 `/32` 路由走 `.1`（绕过 `.49`） | **0.12–0.14 s** | **42–48 ms** |

**7 倍差异。** 42–48 ms 正好等于 ICMP 实测的地板（38–43 ms），
说明绕开之后链路已经没有额外损耗。

**为什么是 `.49`：** 桥侧到 HK 的 443/22 流量被 `.49`（OpenWrt）的透明代理劫持，
绕「局域网内另一台机器(haproxy) → 运营商出口」→ HK，多走的 57 ms 全在这一段。

**haproxy 和 nginx 都是无辜的**（前序 A/B）：

| 路径 | 隧道 RTT |
|---|---|
| 直连中继（不过 haproxy） | 115.2 ms |
| 经 haproxy 的 443 | 111.8 ms |

**两者无差别。** 之前把 61 ms 归给 haproxy，是因为当时没排除 `.49` 这个变量。

要低延迟就**让桥侧绕开 `.49`**（加一条 `/32` 路由走 `.1`，或在 `.49` 上加直连规则），
不是拆 haproxy。完整归因见 `docs/LATENCY-HK.md`。

> 拆 haproxy 仍有价值，但**不是延迟**：它能让对外只开 443 一个端口。
> 只值 −3.4 ms（8%），见 `docs/SINGLE-BINARY.md`。

### 链路上的两个中间设备

**会清理空闲连接的那个。**

家宽到香港的链路上有个中间设备会清理空闲连接：一条空闲的 TLS 连接在
443 上活 11.5 秒，在 3443 上活 30 秒；在同一台机器内部（不走这段链路）
则可以一直挂着。

所以 smux 的 keepalive 间隔必须短于这个清理窗口，否则通道会被它掐掉：
桥侧不停重连，中继的池子被死通道占满，新通道以「池满」被丢弃，形成雪崩。
现在的间隔是 5 秒，通道上一直有流量，中间设备就不会去清理它。

这不是 mptp 独有的问题，但只有隧道需要长期静默地挂着，才会被撞上。

链路本身是干净的：到香港 **0% 丢包、RTT 37.5 ms、抖动 ±0.4 ms**。所以那几兆
不是拥塞，是**按流量形态限速**。不限速的条件是**两个都要满足**：

1. **端口是 443**。同样一张真证书，在 443 上是 74–201 Mbps，在 7000 上只有
   2.6–3.9 Mbps。纯 TCP 也一样被压（2.0–11.0 Mbps）——所以这条规则是按**端口**
   走的，跟里面跑的是什么协议、什么证书无关。
2. **证书链验得过**。在 443 上，证书验不过的 REALITY 只有 3.3 Mbps。

换句话说：**能跑满的只有「看起来像普通 HTTPS」的流量**——443 端口 + 证书验得
过的 TLS。换个目的地也一样（同样的 TLS 推 Cloudflare 是 112 Mbps），所以不是
针对某一个目的地的策略。

还有个容易看错的坑：限速是**这一类流量的总量上限**，不是每流上限。所以 8 条
REALITY 通道加起来还是 2.6 Mbps——探测是串行做的，每条各自测到 2.9 Mbps，
看着像「每流 3 Mbps」，其实是总量 3 Mbps。

**⇒ 传输层必须让客户端验得过证书链，而且走 443。** REALITY 给客户端看的证书
是本地签的、对公网 CA 验不过，正好落在被限的那一类里；frp 的
`transport.tls.enable` 用自签证书，同理。

换掉传输层之后的实测：

| 场景 | REALITY | **「tls」传输（真证书 @443）** |
|---|---|---|
| 单连接（frp 式） | 2.6 Mbps | **36.8 Mbps** |
| 条带化 8 条（单连接） | 2.7 Mbps | **29.9 Mbps**（8 条流摊在 8 条通道上） |
| 8 条并发业务连接 | 2.6 Mbps | **61.5 Mbps**（每条 7.6 Mbps） |

同一时刻各通道的速率并不一样（5 / 22 / 30 / 37 / 44 / 51 / 62 / 68 / 71 Mbps），
所以多通道能真正聚合——这正是「多流化」要解决的问题。

对照 frp 的 1.5–2.5 Mbps：**快 14–24 倍**。

> 2026-12-10 那次记的「单流 60 Mbps、4 并发 76 Mbps」走的是外置 Xray。今天用
> 内嵌 REALITY 复测只有 2.6 Mbps，差别就在证书链能不能验过。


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
但补上了 frp 缺失的能力：**按实测吞吐选路**（frp 的 work conn 池是 FIFO，健康检查只看连通性）。

**实测差距（同链路同期，2026-12-13）：**

| 通路 | 吞吐 | 相对 frp |
|---|---|---|
| frp 隧道 | 0.33 MB/s（2.6 Mbps） | 1.0× |
| mptp 单通道 | 1.86 MB/s（14.9 Mbps） | 5.7× |
| mptp 8 通道条带 | 6.43 MB/s（51.4 Mbps） | **19.8×** |

**关键：frp 的端口映射是「一个业务连接对应一条 frp 连接」，所以必然被卡在单连接限速上。
mptp 如果也只用单通道（`stripe_width=1`），只有 5.7× —— 和 frp 没有本质区别，只是换了协议。
只有条带化才能真正突破。**

## 文档

| 文档 | 内容 |
|---|---|
| `docs/TRANSPORT.md` | 内置传输（`[transport]`）的实现细节 |
| `docs/RELEASE.md` | 发布流程（goreleaser） |
| `docs/LATENCY-HK.md` | **到香港的延迟为什么这么高** —— 归因到桥侧 `.49` 透明代理劫持，含 A/B 证据 |
| `docs/OPTIMIZE-MPTP.md` | **加速与降延迟方案** —— 条带化 3.45×、速率测量 bug、优先级 |
| `docs/SINGLE-BINARY.md` | **单二进制 + 443-only 部署方案** —— 6 组件 3 层 → 2 组件 1 端口 |
| `docs/DEPLOY-HAPROXY.md` | haproxy → nginx stream 的 443 切换方案（历史，结论已被 LATENCY-HK 更正） |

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
  单条流不再被单条通道的速率卡住（实测单流 60 Mbps vs 上行总带宽 76 Mbps）。
  `stripe_width` 控制宽度，**默认 1 = 关闭**，上线前请先在真链路上做 A/B 实测。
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
  启动时预热握手形状，通道建立是毫秒级的（实测 2.7ms）。
  外置 Xray 的老路径仍然兼容（不写 `[transport]` 即启用）。
  细节见 `docs/TRANSPORT.md`。

## 已知问题

| # | 问题 | 影响 | 状态 |
|---|---|---|---|
| 1 | **`mptp_channel_rate_mbps` 虚高 1–7 倍** | 选路按噪声挑通道 → 池震荡（666 次重建/103 分钟）、`pool is full` 频繁替换 | 已定位，待修 |
| 2 | `probe_threshold_mbps` 默认 16，与真实速率（11–34 Mbps）不匹配 | 误杀正常通道 | 已定位，待调 |
| 3 | 通道 churn（带宽争抢时） | 探测往返超 `quick_reject_ms` 即被判慢丢弃 | 已定位 |

**问题 1 的根因（已定位）：**

```go
// internal/server/server.go:381
func tailRate(arrivals []time.Time, chunk int) float64 {
    ...
    tailElapsed := arrivals[chunks-1].Sub(arrivals[mid-1]).Seconds()
    return tailBytes * 8 / tailElapsed / 1e6   // tailElapsed ≈ 0 → 天文数字
}
```

`MaxStreamBuffer = 4 MiB`，而探测包只有 `1 MiB` —— **整个探测能塞进 smux 缓冲区**，
4 个 chunk 被一次性读取，`tailElapsed` 趋近 0。

**推荐修法：被动测量** —— 用真实业务流量算速率，零额外开销，且测的就是真实负载。
合成探测只保留首次排名。详细设计见 `docs/OPTIMIZE-MPTP.md` T1。

## 发布

```bash
make release-goreleaser    # 需要在打了 tag 的提交上跑
make release-snapshot      # 本地预演：出产物但不发布
make release-check         # 只校验 .goreleaser.yaml
```

细节见 `docs/RELEASE.md`。

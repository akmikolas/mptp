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
                │  channel pool: [REALITY 加密 TCP] x N ◄──┼── 通过本地 Xray SOCKS5
                │      │ smux 多路复用                      │   并发建立 N 条通道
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
  单条流的速度上限本来是它所在通道的速率（实测 60 Mbps），而线路的上行能跑
  76 Mbps——差的那部分只有并发才能吃到。条带化让**单条**流也能用上多条的速率：
  bridge 把本地服务的响应切成块、按 `seq` 轮转分摊到各条通道，relay 再按 `seq`
  还原成一条有序的字节流。
  代价是：这条流的速度由**最慢**的那条通道决定，而且中途掉一条通道整条连接就
  失败（字节流会断在半路，没法降级成"少几条通道继续跑"）。默认关闭。
- **复用**：通道通过后包在 smux 会话里（窗口 4MB / 帧 64KB），每条业务连接是一个 smux stream；
- **声明式**：client 声明 `[[proxies]]`，server 声明 `[[listeners]]`，
  server 只发送 proxy 名字，**不能指挥 client 连接任意地址**。

## 构建

```bash
make build          # 产出 bin/mptp（静态编译）
make vet test
```

版本号在链接期注入（`-X`），源码里的 `internal/version/version.go` 只是兜底默认值，
所以**必须**是 `var` 而不是 `const`。

## 快速开始

1. 在家里机器启动 Xray 客户端，暴露本地 SOCKS5（例如 `127.0.0.1:11081`），
   通过 REALITY 连接 HK 的入站；
2. HK：

   ```bash
   mptp server -c /etc/mptp/server.toml
   ```

3. 家里：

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
| `channel_listen` | 通道监听地址（**不要公网开放**，只允许 relay 本机来源） |
| `token` | 通道认证 token（HMAC 握手） |
| `pool_size` | 期望维持的快通道数量（建议 ≥ 并发连接数/4） |
| `probe_bytes` / `probe_threshold_mbps` | 探测大小（必须是 256KiB 的整数倍且 ≤ 1MiB）与快通道阈值 |
| `quick_reject_ms` | 首块探测超过该时长直接判慢（加速预热） |
| `reprobe_interval_seconds` | 空闲通道周期复检间隔（**写 0 = 关闭**；不写则用默认 60s） |
| `metrics_listen` | Prometheus 文本指标监听（空 = 关闭） |
| `queue_timeout_seconds` | 无快通道时用户连接排队时长 |
| `stripe_width` | 一条业务连接摊到几条通道（**默认 1 = 关闭**；2–16 开启条带化） |
| `[[listeners]]` | nginx upstream 指向的本地端口 → 名字 |

| 客户端 | 说明 |
|---|---|
| `server_addr` | server 通道地址 |
| `socks5` | 本地 Xray SOCKS5（空 = 直连，仅测试用） |
| `pool_size` | 并发通道数 |
| `[[proxies]]` | 名字必须与 server 的 listener 一一对应 |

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
| 条带化（`stripe_width=4`） | **尚未在真链路实测**——只在 loopback 验证过正确性（40MB 逐字节一致） |

## 与 frp 的关系

mptp 借用了 frp 的"控制/数据连接分离 + work conn 池 + 声明式配置"的思路，
但补上了 frp 缺失的能力：**按实测吞吐选路**（frp 的 work conn 池是 FIFO，健康检查只看连通性）。

详见 `docs/` 下的分析（待补充）。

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

## 发布

```bash
make release-goreleaser    # 需要在打了 tag 的提交上跑
make release-snapshot      # 本地预演：出产物但不发布
make release-check         # 只校验 .goreleaser.yaml
```

细节见 `docs/RELEASE.md`。

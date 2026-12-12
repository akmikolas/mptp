# 把 haproxy 拿掉：443 的入口交给 nginx stream

本文记一件事：**香港那台服务器上的 443 现在由 haproxy 占着，它可以被 nginx
stream 完整替代**，而且替代之后隧道里的往返会从 102 毫秒降到 41 毫秒。

这份文档是**方案与步骤**，不是实施记录 —— 迁移本身还没做。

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

haproxy 的两个前端分支都是**纯 TCP 转发**，没有协议处理：

| 分支 | 去向 | 谁在用 |
|---|---|---|
| 443 上的 **TLS** | nginx:8443（stream 模块按 SNI 再分流） | 所有站点的 HTTPS 流量，含 mptp 隧道 |
| 443 上的**明文** | frps:18006 → frp 隧道 → 家宽的 SSH | 从外面控制家宽（`dsh-go`）的通道 |

nginx stream 在 8443 上用 `ssl_preread` 按 SNI 分流，各站点自己的 nginx http
在 44xx 上终结 TLS。**每一层都已经是 nginx**，haproxy 只在最前面多跳了一次。

---

## 2. 问题：haproxy 让往返多了 61 毫秒

同一套 mptp 代码、同一个中继、同一时刻的 A/B（2026-12-12）：

| 路径 | 隧道内的往返 |
|---|---|
| 裸 TCP（不经任何东西） | **39 ms** |
| **直连中继**（不过 haproxy） | **41 ms** |
| 经 haproxy 的 443 | **102 ms** |
| 经 haproxy + nginx（`ws` 传输） | **103 ms** |

两件事因此确定：

1. **mptp 这一层几乎不花钱** —— 直连时的 41 毫秒等于裸 TCP 的 39 毫秒，
   `ws` + smux + VLESS + nginx 一整套只值 2 毫秒。
2. **多出来的 61 毫秒是 haproxy 加的** —— 把传输换成不过 nginx 的 `tls`
   之后数字不变（102 ms），所以与 nginx 无关。

另外，haproxy 让 **TLS 握手从 84 毫秒变成 339 毫秒**：它要读完 ClientHello
才能按 SNI 分流（`tcp-request inspect-delay`）。握手之后的稳态往返则没有
差别。

> 也就是说：**haproxy 在这台机器上唯一的净效果是给每一趟往返加 61 毫秒。**

---

## 3. 方案：nginx stream 直接 listen 443

nginx stream 的 `ssl_preread` 是**流式**的：读到第一个字节就知道是不是 TLS，
不是 TLS 就立刻把 `$ssl_preread_server_name` 置空，`map` 于是走 `default`。

所以 nginx stream 能在一个端口上同时处理 TLS 分流与明文转发 —— 这正是
haproxy 现在做的事。

### 3.1 已经验证过的部分

在 HK 本机用一个临时端口（`127.0.0.1:8444`）实测，两个分支都通：

```
明文: 1 ms, 收到 b'hello-plain'                    ← 走 default
TLS:   2 ms, b'HTTP/1.1 101 Switching Protocols'   ← 按 SNI 分流
```

### 3.2 改动只有两处

**第一处：`map` 的 `default` 改成 frps。**

现在 `default` 是 `cpp`（一个站点）。明文 SSH 要走 `default`，所以：

```nginx
upstream frps_ssh {
    server 127.0.0.1:18006;    # frps → 家宽的 SSH
}

map $ssl_preread_server_name $upstream_name {
    panel.example.com       panel;
    ...各域名不变...
    mptp.example.com         mptp_ws;
    default                           frps_ssh;   # ← 原来是 cpp
}
```

**第二处：`server` 块从 8443 改到 443。**

```nginx
server {
    listen 0.0.0.0:443 reuseport;
    listen [::]:443 reuseport;
    proxy_pass $upstream_name;
    ssl_preread on;
    proxy_connect_timeout 5s;
    proxy_timeout 3600s;
}
```

nginx 的 http 模块与 stream 模块**不能 listen 同一个端口**。改动后：

| 端口 | 谁在 listen |
|---|---|
| 443 | nginx stream（新的入口） |
| 8443 | 空出来（可以先留着不动，验证完再删） |
| 44xx | 各站点的 nginx http（终结 TLS） |
| 18007 | nginx stream → frps:18006（现有的 SSH 入口，不动） |

---

## 4. 步骤

每一步都能独立验证，也能独立回退。

### 第 0 步：留好退路

```bash
cp /etc/haproxy/haproxy.cfg /etc/haproxy/haproxy.cfg.bak
cp /usr/local/nginx/conf/stream/stream.conf \
   /usr/local/nginx/conf/stream/stream.conf.bak
```

回退就是把两个文件还原，然后 `systemctl reload haproxy` +
`/usr/local/nginx/sbin/nginx -s reload`。

### 第 1 步：先在别的端口上把整条路走一遍

不动 443，先加一个临时端口（**不要用 443 附近的端口**：443 是对外的，
加临时入口会招来扫描。上次用 14443 时，测试端口几小时内就被外部 IP
连过了）。

```nginx
# 临时：验证用
upstream frps_ssh {
    server 127.0.0.1:18006;
}

map $ssl_preread_server_name $upstream_name_test {
    default             frps_ssh;
    mptp.example.com mptp_ws;
}

server {
    listen 127.0.0.1:8444;      # 只监听回环，从外面连不到
    proxy_pass $upstream_name_test;
    ssl_preread on;
    proxy_connect_timeout 5s;
    proxy_timeout 3600s;
}
```

在这一步要验三件事：

1. **明文 SSH**：从外面连这个端口，能拿到 `SSH-2.0-OpenSSH_...` 的 banner；
2. **TLS 分流**：用带 SNI 的 TLS 连它，能拿到对应站点的响应；
3. **延迟**：把 mptp 桥侧的 `server_addr` 改成这个端口，读中继的
   `mptp_channel_rtt_ms`，看是不是掉到 40–60 ms。

### 第 2 步：把 mptp 的桥侧指到 443（走 nginx stream）

桥侧配置改成：

```toml
server_addr = "203.0.113.10:443"
```

中继的 `[transport]` 保持 `type = "ws"`、`listen = "127.0.0.1:7003"` 不变 ——
nginx stream 的 `mptp_ws` upstream 指向 4450（nginx http），再转 7003。

### 第 3 步：切换 443 的归属

```bash
# 1. 先让 haproxy 放开 443
systemctl stop haproxy
# 2. nginx stream 接管 443
#    把 server 块的 listen 从 8443 改成 443
/usr/local/nginx/sbin/nginx -t -c /usr/local/nginx/conf/nginx.conf
/usr/local/nginx/sbin/nginx -s reload -c /usr/local/nginx/conf/nginx.conf
```

中间有几秒 443 不可用。**这一步之后不要再依赖 haproxy**，回退要走
`systemctl start haproxy` 并把 nginx stream 的 listen 改回 8443。

### 第 4 步：验收

```bash
# 明文 SSH（从外面）
ssh -p 443 root@203.0.113.10        # 应该出 SSH banner 并能登录

# TLS 分流（各个站点）
curl -sI https://mptp.example.com/ | head -1

# 隧道健康与延迟（中继上）
curl -s http://127.0.0.1:19901/metrics | grep mptp_channel_rtt_ms
```

---

## 5. 要注意的地方

1. **`default` 的语义变了。** 现在 `default` 是 `cpp`（一个站点），改完是
   `frps_ssh`。任何**没有匹配 SNI 的 TLS 连接**都会落到 SSH 上 —— 这与
   haproxy 现在的 `default_backend be_ssh` 行为一致，但要确认 `cpp` 站点
   没有靠「不带 SNI 访问」的用法。

2. **443 明文这条路有真实用户在用。** 最近的 haproxy 日志里，除了家宽
   自己（203.0.113.21），还有 95.214.53.196、120.224.150.247、
   172.235.40.131 等外部地址在用。改完之后这条路本身不变（还是明文转
   frps），所以这些人**不受影响**；但如果中途出错，他们是会断的。

3. **不要在 443 附近加临时端口。** 见第 1 步的说明。

4. **nginx stream 的 `proxy_timeout 3600s` 要保留。** SSH 与隧道都是长
   连接，默认的 10 分钟会掐断。

---

## 6. 做完之后

haproxy 这个进程就不用装了。它做的事 nginx 已经在做，而且少一跳。

如果还需要一个「443 上按 SNI 分流」的东西给别人用，这台机器上的 nginx
配置本身就是一份可以照抄的模板：`map $ssl_preread_server_name` 加上
`ssl_preread on` 的 server 块，再加一个指向 frps 的 `default`。

# mptp

Multi-path tunnel proxy: maintain **several independent encrypted tunnels** between a
private network and a public relay, measure the throughput of each one, and route
business traffic over the tunnels that are actually fast.

## Why this exists

On some networks the throughput of a long-lived encrypted connection is highly
variable, and the variation is **per connection**: open two connections at the same
moment and one may be an order of magnitude slower than the other, for reasons that
never change for the lifetime of that connection.

Tools that keep a single long-lived connection — most reverse-tunnel and port-mapping
tools do — inherit that variance permanently. Once such a connection lands on a slow
draw, it stays slow until it is torn down.

mptp takes a different approach: it keeps a **pool** of independent connections, probes
each one, and routes each business connection over the pool member expected to finish
it soonest. Adding striping on top lets a *single* business connection use several pool
members at once, so one slow draw no longer caps the whole transfer.

The practical effect is that bursty, per-connection bandwidth noise is smoothed out and
the usable throughput gets closer to what the link can actually carry. mptp does not
create bandwidth and does not defeat any specific policy — it routes around variance.

## Architecture

```
user/nginx ──► mptp server (relay)                     mptp client (bridge)
                │  listener: 127.0.0.1:19200               │
                │      │ pick a "fast" channel              │
                │      ▼                                    │
                │  channel pool: [encrypted TCP] x N ◄──────┼── embedded transport
                │      │ smux multiplexing                  │   (in-process SOCKS5)
                │      ▼                                    │
                └──► OPEN <proxy-name> ───────────────────► dial local service
                                                             internal host:port
```

- **Channel** — one independent TCP connection carried over the embedded transport.
  Each channel is a separate draw, so each has its own throughput.
- **Probe** — when a channel is established, the relay asks the client to echo back
  `probe_bytes` in fixed-size chunks and measures the **second half** of the transfer
  (so TCP slow start does not pollute the sample). A first chunk slower than
  `quick_reject_ms` rejects the channel immediately; anything below
  `probe_threshold_mbps` is dropped and the client reconnects for a new draw.
  Probes run one at a time so they do not compete for the uplink, and clients stagger
  their connections by `stagger_ms`.
- **Periodic re-probe** — every `reprobe_interval_seconds` an idle channel is measured
  again; a channel that has degraded below the threshold is removed from the pool and
  closed, and the client reconnects.
- **Channel selection** — every channel tracks both its **measured rate** and its
  **measured round-trip time**. The relay scores candidates by "how long will one more
  stream take on this channel" rather than by connection count alone:

  ```
  score = rtt + (streams_on_channel + 1) * 4MiB * 8 / rateMbps
  ```

  On the same link, channel rates can differ by an order of magnitude while RTTs differ
  by tens of milliseconds, so the bandwidth term has to dominate — otherwise a large
  download gets parked on a slow channel while a fast one idles. RTT is the base term so
  an idle fast channel outranks an idle slow one; the stream count makes a busy channel
  yield to an idle one, spreading concurrent connections across the pool. Waiting for a
  channel is event-driven (a broadcast whenever the channel set changes), not a 20 ms poll.
- **Striping** — one business connection can be split into blocks and spread over
  `stripe_width` channels. A single stream is otherwise capped at the rate of the one
  channel it rides, and the extra aggregate capacity is only reachable through
  concurrency; striping lets a *single* stream use several channels. The bridge cuts the
  local service's response into blocks and round-robins them by `seq`; the relay restores
  order by `seq`.

  The cost: the stream runs at the speed of its **slowest** channel, and losing one
  channel mid-transfer fails the whole connection (the byte stream breaks and cannot
  degrade to "continue on the remaining channels"). Off by default.
- **Multiplexing** — after the probe passes, the connection is wrapped in an smux
  session (4 MB window, 64 KB frames); every business connection is one smux stream.
- **Declarative** — the client declares `[[proxies]]`, the relay declares `[[listeners]]`.
  The relay only ever sends a proxy *name*; it **cannot ask the client to dial an
  arbitrary address**.
- **Multi-client** — one relay can serve several bridges (one client per machine). Each
  bridge identifies itself with `client_id`, and each listener names the `client` it
  belongs to; selection only considers that client's own channels. Without this
  isolation, `OPEN <proxy>` could land on someone else's channel where the proxy name
  does not exist, and the connection would fail. With a single client both fields may be
  left empty (an unnamed pool, equivalent to the old behaviour).
- **Embedded transport** — the REALITY core (Xray core v1.260327.0) is **compiled into
  the mptp binary**. Neither side needs a separate Xray process or a second Xray config,
  so the deployment shape becomes "**one binary + one config**", like frp. The encrypted
  TCP connections in the pool are provided by the embedded transport; leaving
  `[transport]` out falls back to the old external-Xray path, which still works.

## Build

```bash
make build          # produces bin/mptp (static)
make vet test
```

The version string is injected at link time (`-X`). `internal/version/version.go` holds
only a fallback default, which is why it must be a `var` and not a `const`.

## Quick start

### Option A: embedded transport (recommended — one binary, one config)

The REALITY core is already compiled in; neither side runs Xray separately.

1. Generate a REALITY key pair and short id on the **relay**:

   ```bash
   mptp keygen
   # relay side ([transport] of server.toml)
   private_key = "..."
   # bridge side ([transport] of client.toml)
   public_key = "..."
   # both sides
   short_id = "..."
   ```

2. Write two configs. Templates live in `conf/server.example.toml` and
   `conf/client.example.toml`; uncommenting the `[transport]` block in each enables the
   embedded transport.

   **server.toml** (relay):

   ```toml
   channel_listen = "127.0.0.1:19201"   # the embedded transport dials this locally; never expose it
   token = "<long random string, identical on both sides>"

   [transport]
   type = "reality"
   listen = "0.0.0.0:443"              # public address of the REALITY inbound
   server_name = "www.example.com"      # SNI, must match on both sides
   dest = "www.example.com:443"         # real HTTPS site whose handshake is borrowed
   private_key = "<private_key from keygen>"
   short_id = "<short_id from keygen>"   # must match on both sides
   fingerprint = "chrome"
   ```

   **client.toml** (bridge):

   ```toml
   server_addr = "<relay public address>:443"   # = the relay's [transport].listen
   token = "<same as server.toml>"               # the VLESS UUID is derived from it
   # socks5 is not needed: the embedded transport ships an in-process SOCKS5

   [transport]
   type = "reality"
   server_name = "www.example.com"       # SNI, must match on both sides
   public_key = "<public_key from keygen>"
   short_id = "<short_id from keygen>"    # must match on both sides
   fingerprint = "chrome"
   target = "127.0.0.1:19201"            # the relay's channel listener
   ```

3. Start the relay first, then the bridge:

   ```bash
   # relay
   mptp server -c /etc/mptp/server.toml
   # bridge
   mptp client -c /etc/mptp/client.toml
   ```

   On startup the relay probes the `dest` site's handshake first (waiting up to 15
   seconds); if that never completes it exits with an error.

4. Verify:

   ```bash
   curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:19200/  # server side
   mptp check -c /etc/mptp/server.toml
   ```

   Channel establishment is on the order of milliseconds: the REALITY handshake shape is
   warmed up at startup, so the first channel does not pay for it.

Field reference, the two-sides-must-match checklist, `dest` requirements, and
troubleshooting are in `docs/TRANSPORT.md`.

### Option B: external Xray (legacy, still supported)

Omitting `[transport]` selects this path: a separate Xray REALITY client on the bridge
exposes a local SOCKS5, a separate Xray REALITY inbound on the relay forwards
connections to the channel listener, and mptp speaks plain TCP between them.

1. Start an Xray client on the bridge exposing a local SOCKS5 (e.g. `127.0.0.1:11081`),
   connecting to the relay's inbound over REALITY.
2. On the relay:

   ```bash
   mptp server -c /etc/mptp/server.toml
   ```

3. On the bridge (set `socks5 = "127.0.0.1:11081"` in client.toml):

   ```bash
   mptp client -c /etc/mptp/client.toml
   ```

4. Verify:

   ```bash
   curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:19200/  # server side
   mptp check -c /etc/mptp/server.toml
   ```

## Configuration

See `conf/server.example.toml` and `conf/client.example.toml`.

| Server | Meaning |
|---|---|
| `channel_listen` | Channel listener address (**never expose publicly**; only the relay host should reach it). With `[transport]` enabled it **must** be a loopback address — a public address is rejected at startup |
| `token` | Channel auth token (HMAC handshake); **must match on both sides**. The REALITY VLESS UUID is derived from it too |
| `pool_size` | Target number of fast channels to keep (suggest ≥ concurrent connections / 4) |
| `probe_bytes` / `probe_threshold_mbps` | Probe size (a multiple of 256 KiB, ≤ 1 MiB) and the fast-channel threshold |
| `quick_reject_ms` | Reject a channel whose first probe chunk takes longer than this (speeds up warm-up) |
| `reprobe_interval_seconds` | Re-probe interval for idle channels (**0 = disabled**; omitted = default 60 s) |
| `metrics_listen` | Prometheus text metrics listener (empty = disabled) |
| `queue_timeout_seconds` | How long a user connection queues while no fast channel exists |
| `stripe_width` | How many channels one business connection is spread over (**default 1 = off**; 2–16 enables striping) |
| `[[listeners]]` | Local port that an nginx upstream points at, a `name`, and `client` (which bridge's channels may serve it; empty = unnamed pool) |
| `[transport]` | Embedded transport block (see below); **omitted = disabled**, falling back to plain TCP channels |

| Client | Meaning |
|---|---|
| `server_addr` | Server address; **with `[transport]`, use the relay's public address** (the embedded transport dials that, not the channel listener port) |
| `client_id` | Identity of this bridge. The relay groups channels into a pool per id, and each listener only selects from the channels of the `client` it declares. Empty = unnamed pool (single-client setup) |
| `socks5` | Local Xray SOCKS5 (empty = direct, test use only); **not needed with `[transport]`**, which ships an in-process SOCKS5 |
| `pool_size` | Number of concurrent channels |
| `[[proxies]]` | Names must correspond one-to-one with the server's listeners |
| `[transport]` | Embedded transport block (see below) |

### `[transport]` fields

| Server `[transport]` | Meaning |
|---|---|
| `type` | `"reality"`, `"tls"` or `"ws"` |
| `listen` | Public address the inbound listens on, e.g. `"0.0.0.0:443"` |
| `server_name` | SNI, **must match on both sides** |
| `dest` | Real HTTPS site whose handshake is borrowed (`host:port`); needs TLS 1.3 + X25519 |
| `private_key` | The relay's REALITY private key (from `mptp keygen`) |
| `short_id` | Short id, identical on both sides (hex, even length, ≤ 16 chars) |
| `fingerprint` | TLS fingerprint the client impersonates; default `"chrome"` (unused on the relay) |
| `certificate_file` / `key_file` | Certificate and key for the `tls` transport (both or neither) |
| `path` | HTTP path for the `ws` transport |

| Client `[transport]` | Meaning |
|---|---|
| `type` | `"reality"`, `"tls"` or `"ws"` |
| `server_name` | SNI, **must match on both sides** |
| `public_key` | Public key matching the relay's REALITY private key |
| `short_id` | Short id, identical on both sides |
| `fingerprint` | TLS fingerprint to impersonate; default `"chrome"` |
| `path` | HTTP path for the `ws` transport |
| `target` | Address requested inside the tunnel; default `"127.0.0.1:19201"`; only matters when the relay runs an external Xray |

Full details are in `docs/TRANSPORT.md`.

## Embedded transport (`[transport]`)

### Transport types: `ws`, `tls` and `reality`

| `type` | Certificate | Good for |
|---|---|---|
| **`ws`** | Terminated by a web server in front; the tunnel hides behind a path on that site | Hiding the tunnel inside an existing site |
| **`tls`** | The relay's own domain and a real certificate the client can verify | You have a domain and a public-CA certificate |
| `reality` | A borrowed handshake; the certificate does **not** verify against public CAs | You have no domain |

Some ISP traffic inspection treats encrypted long-lived connections with a
non-verifying certificate chain differently from ordinary HTTPS, so the choice of
transport affects how much throughput you keep. If you have a domain, prefer `tls`:

```toml
# relay side
[transport]
type = "tls"
listen = "127.0.0.1:7003"                    # keep on loopback; front it with nginx/haproxy by SNI
server_name = "mptp.example.com"
certificate_file = "/etc/letsencrypt/live/example.com/fullchain.pem"
key_file = "/etc/letsencrypt/live/example.com/privkey.pem"

# bridge side
[transport]
type = "tls"
server_name = "mptp.example.com"             # must match
fingerprint = "chrome"
target = "127.0.0.1:19201"
```

Points to note:

- **The certificate chain must verify.** Use a certificate signed by a public CA
  (Let's Encrypt and friends); the client verifies against the system roots. Keeping the
  relay listener on loopback and fronting it with nginx/haproxy by SNI lets the traffic
  leave on **443**, which is what keeps it looking like ordinary HTTPS.
- **The `tls` type needs no key pair** — `mptp keygen` is for `reality`.
- The VLESS UUID is still derived from `token`, so only that has to match.

### Why "one binary + one config" is now possible

This deployment used to be **two processes and two configs**: an Xray process on the
bridge (REALITY client exposing SOCKS5) and another on the relay (REALITY inbound
forwarding to mptp's channel listener), with mptp only handling the channel pool and
selection. Besides installing two things, the Xray config had to stay consistent with
mptp's (ports, keys, listen addresses), and changing one place meant remembering the
other.

Now the REALITY core (Xray core v1.260327.0) is **compiled into the mptp binary**, and
the transport config lives in mptp's own TOML:

- **Relay**: the `[transport]` block declares a REALITY inbound; the embedded transport
  redirects every accepted connection to its own channel listener (so the relay is not
  an open proxy).
- **Bridge**: the `[transport]` block declares a REALITY outbound; the embedded transport
  ships an in-process SOCKS5 on an ephemeral loopback port. The mptp bridge code is
  unchanged — it still speaks SOCKS5, it just talks to the embedded transport instead of
  an external Xray.
- Channel probing, smux multiplexing, selection and striping are **completely unchanged**;
  only *how a channel gets established* differs.

**No UUID to configure**: the VLESS UUID REALITY needs is derived from mptp's `token`
(`config.UUIDFromToken`). The same `token` on both sides yields the same UUID, so there
is **one secret to maintain**.

### What must match on both sides

| Value | Relay | Bridge |
|---|---|---|
| `server_name` (SNI) | `[transport].server_name` | `[transport].server_name` |
| `short_id` | `[transport].short_id` | `[transport].short_id` |
| `token` (derives the VLESS UUID) | top-level `token` | top-level `token` |
| REALITY key pair | `[transport].private_key` | `[transport].public_key` |
| `fingerprint` | unused | `[transport].fingerprint` |

Also: the relay's `[transport].listen` must line up with the bridge's `server_addr` —
**`server_addr` is the relay's public address** (the `listen` one), not the channel
listener port.

### Requirements on the `dest` site

`dest` is a real HTTPS site whose handshake REALITY **borrows**. It must:

- support **TLS 1.3**, and
- accept an **X25519-family key share**.

Not every site qualifies — that is a REALITY constraint, not something mptp adds. At
startup the relay **pre-checks** the site (connects, does one TLS 1.3 handshake) and then
waits for REALITY to learn its handshake shape (up to 15 seconds). Any failure exits
immediately rather than surfacing later when a channel is established:

```
server: transport: the site "www.example.com:443" is not reachable: ...
server: transport: the site "www.example.com:443" does not answer with TLS 1.3: ...
server: transport: the site "www.example.com:443" did not answer the handshake probe
```

How to choose a site, common pitfalls, and an error-message reference are in
`docs/TRANSPORT.md`.

## Protocol v2

```
magic "MPTP" (4) | version (1) | type (1) | payload len (4, LE) | payload
```

The current wire version is **2**. Since version 2 the `HELLO` frame carries the client
identity, so one relay can serve several bridges (see *Multi-client* above).

| Frame | Direction | Meaning |
|---|---|---|
| `HELLO` | client → server | `clientIDLen(2, LE) \|\| clientID \|\| nonce(16) \|\| HMAC-SHA256(token, clientIDLen \|\| clientID \|\| nonce)(32)` |
| `HELLO_OK` / `AUTH_ERR` | server → client | Authentication result |
| `PING` | server → client | 8 random bytes, used to measure RTT |
| `PONG` | client → server | Echoes the `PING` payload verbatim |
| `PROBE` | server → client | `uint32 n`; asks for `n` bytes echoed back in 256 KB chunks |
| `PROBE_ACK` | client → server | One 256 KB chunk per frame, `n/256KB` frames; the relay measures only the second half |

- The client identity is at most 64 bytes (`MaxClientIDLen`). The HMAC covers the
  identity, so a man in the middle cannot move a channel into another client's pool.
  An empty id is allowed and means the *unnamed* pool (a single-client setup).
- The version byte is checked on every frame: a v1 bridge talking to a v2 relay (or the
  reverse) fails with `ErrBadVersion`. Upgrade both sides together.

During the handshake the server sends `PING` and `PROBE` **back to back**: the client
answers `PONG` as soon as it reads `PING` without waiting for `PROBE`, so measuring RTT
costs **no extra round trip** and does not slow the handshake. The `PONG` payload must
match the `PING` exactly; otherwise the session has desynchronised and the channel is
dropped.

Once the probe passes, the TCP connection is upgraded to an smux session. Every business
connection is one smux stream whose first line is `OPEN <proxy-name>`; the client replies
`OK` or `ERR <reason>`, followed by raw bytes.

Re-probing uses a **command sequence** on one stream rather than one command per stream:

| Command | Direction | Meaning |
|---|---|---|
| `PING` | server → client | Refresh RTT during re-probe; client replies `PONG` |
| `PROBE <n>` | server → client | Echo `n` bytes to re-measure the rate |
| `OPEN <name>` | server → client | Open a business connection (single channel) |
| `OPEN <name> <transfer-id> <width>` | server → client | Open a business connection (striped over `width` channels) |

The commands and the raw bytes that follow share the same `bufio.Reader` — creating a new
reader would discard bytes the previous one had already buffered, desynchronising the
probe length or losing the first bytes of the tunnel.

### Striped data phase

After the command phase a striped connection splits into two directions:

- **Request direction** (server → client): raw bytes on the first stream. Requests carry
  no block header and therefore no ordering information, so they cannot be spread out and
  ride one channel only.
- **Response direction** (client → server): a series of **blocks** on every stream:

  ```
  seq (uint32, LE) | len (uint32, LE) | payload
  ```

  `seq` is a block sequence number that increases across the whole connection. The bridge
  distributes blocks by `seq % width` across the channels. Each channel is an independent
  TCP flow, so arrival order is not guaranteed; the relay restores order by `seq`.

The relay-side reassembler is bounded: 64 MiB of out-of-order buffering (exceeding it
means the channels are badly unbalanced and the whole connection is failed), and a 4 MiB
ready queue (when the writer cannot keep up the reader blocks, giving the user back-pressure
instead of unbounded buffering). After all streams end, buffered blocks are flushed first;
a missing sequence number means the response was truncated and the connection fails —
silently dropping a segment is worse than failing loudly.

## Design principles

- **No home-grown crypto.** The outer layer is Xray REALITY (indistinguishable from
  ordinary HTTPS), and the REALITY core is a third-party kernel **compiled into the
  binary** (Xray core v1.260327.0). mptp implements no cryptographic algorithm itself.
- **TCP only.** All tunnels are TCP today; UDP is reserved (`udp: false` in
  `transport.go`) and can be enabled when needed.
- **Not an open proxy.** The server can only request proxy names the client already
  declared, and the channel port should never be exposed publicly.
- **5-second keepalive.** Links often have a middlebox that reaps idle connections. The
  smux keepalive interval must be shorter than that window; otherwise channels get cut →
  the bridge reconnects → dead channels fill the pool → new channels are rejected as
  "pool full", an avalanche. With traffic always flowing, the middlebox leaves it alone.
- **frp stays available** as an out-of-band and rollback path.

## Choosing a transport

| type | What it looks like | Good for |
|---|---|---|
| `tls` | The relay terminates TLS itself with its own domain and a real certificate | You have a domain and can dedicate an SNI |
| `ws` | TLS is terminated by a web server in front; the tunnel hides behind a path | Hiding the tunnel inside an existing site |
| `reality` | Borrows a third party's TLS handshake | You have no domain |

From the outside `ws` looks like an ordinary HTTPS visit: the certificate verifies and the
path sits among the site's own paths, so an active prober only sees that site. The
trade-off is that TLS termination moves to the web server, so the relay needs one in
front (nginx or caddy will do).

```toml
# relay: plain WebSocket only; TLS is left to the web server in front
[transport]
type = "ws"
listen = "127.0.0.1:7003"
server_name = "mptp.example.com"
path = "/mptp-tunnel"

# bridge: dial that web server on 443
[transport]
type = "ws"
server_name = "mptp.example.com"
path = "/mptp-tunnel"
```

On the web server, forward that path to the relay (nginx):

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

## Multiple sites (frp-style)

Like frp, mptp is **one client to one server**: to reach N sites, run N pairs
(relay + client), each with its own config. **The client listens on no ports**, so
several client instances can coexist on one machine without port conflicts.

```
bridge                          relay-a                relay-b
mptp client (a.toml)  ─────────▶ mptp server (a.toml)
mptp client (b.toml)  ─────────▶                       mptp server (b.toml)
```

Each pair has its own token, channel pool and metrics. The relay side still only sends
proxy names and never asks the client to dial an arbitrary address.

## Relationship to frp

mptp borrows frp's ideas of separating control from data, pooling work connections, and
declarative configuration, and adds what frp lacks: **throughput-aware channel
selection** (frp's work-conn pool is FIFO and its health check only looks at
reachability) and **striping** (splitting one business connection across several
channels so a single connection is no longer capped by one channel).

## Metrics (Prometheus text format)

With `metrics_listen` set, `http://<addr>/metrics` exposes:

| Metric | Type | Meaning |
|---|---|---|
| `mptp_channels_healthy` | gauge | Currently healthy channels |
| `mptp_channel_rate_mbps{id}` | gauge | Last measured rate per channel. Real business traffic updates a smoothed average; re-probe bytes are excluded, and a channel idle for more than 90 s falls back to its probe reading |
| `mptp_channel_rtt_ms{id}` | gauge | Last measured round-trip time per channel |
| `mptp_channel_streams{id}` | gauge | Active business streams per channel |
| `mptp_streams_active` | gauge | Active business streams |
| `mptp_stripe_width` | gauge | Configured stripe width (1 = off) |
| `mptp_striped_transfers_total` | counter | Striped connections |
| `mptp_channel_accepted_total` | counter | Channels admitted to the pool |
| `mptp_channel_slow_dropped_total` | counter | Channels dropped as too slow at establishment |
| `mptp_channel_reprobe_ok_total` | counter | Successful re-probes |
| `mptp_channel_reprobe_slow_dropped_total` | counter | Channels removed from the pool after degrading |
| `mptp_user_conns_total` / `mptp_user_conns_rejected_total` | counter | User connections / rejected for lack of a channel |
| `mptp_uptime_seconds` | gauge | Process uptime |

## Status

- **P1 (done)** — single binary, channel pool, throughput probing, smux multiplexing,
  declarative config, static build.
- **P2 (done)** — Prometheus metrics, periodic re-probe with slow-channel drain,
  quick-reject warm-up, client-side probe answering, staggered start, e2e coverage of
  metrics and re-probing.
- **P3 (done)** — RTT measurement via `PING`/`PONG` at handshake and on re-probe;
  bandwidth/latency-aware selection scoring by expected completion time with event-driven
  wakeups instead of a 20 ms poll; goreleaser releases (multi-arch artifacts, checksums,
  GitHub releases — see `docs/RELEASE.md`).
- **P4 (done)** — **striping**: one business connection split into blocks across several
  channels so a single stream is no longer capped by one channel. Controlled by
  `stripe_width`, **default 1 = off**; a width of `4` is a reasonable production starting
  point. Benchmark on your own link before enabling it.
- **P6 (done)** — **embedded transport**: Xray core v1.260327.0 compiled into the binary,
  the transport declared via `[transport]`, so deployment is **one binary + one config**.
  The VLESS UUID is derived from `token`, so there is only one secret; `mptp keygen`
  produces the key pair and short id; the handshake shape is warmed at startup so channels
  come up in milliseconds. The external-Xray path remains supported (omit `[transport]`).
  See `docs/TRANSPORT.md`.
- **P5 (open)**:
  - ⬜ Graceful reload (SIGHUP): change thresholds or add listeners without a restart
    (changing listeners currently requires one).
  - ⬜ Stripe fault tolerance: losing one channel fails the whole connection today; a
    degrade-to-remaining-channels mode would need a stream-boundary marker in each block.
  - ⬜ Optional mTLS: the outer layer is already REALITY, so the benefit is small.
  - ⬜ 24 h soak test and a canary rollout.

## Release

```bash
make release-goreleaser    # run on a tagged commit
make release-snapshot      # local dry run: builds artifacts without publishing
make release-check         # validate .goreleaser.yaml only
```

Details in `docs/RELEASE.md`.

## License

MIT — see `LICENSE`.

This project embeds and links third-party components under their own licenses; see
`THIRD-PARTY-NOTICES.md`, in particular **Xray-core, which is MPL 2.0**. mptp does not
modify Xray-core sources; it consumes the module unmodified and only builds a
configuration in memory.

## Disclaimer

mptp is a networking tool, provided "as is", without warranty of any kind. The
MIT License disclaims all liability for defects, data loss and damages.

**Acceptable use.** You are solely responsible for how you use this software. In
particular:

- **Terms of service.** You must comply with the terms of service of every network
  you use it on. Many ISPs restrict aggregating bandwidth across multiple
  connections or circumventing traffic management. Breaching those terms is a matter
  between you and your provider, and typical consequences range from throttling to
  service termination.
- **Applicable law.** You must comply with the laws that apply to you, including laws
  governing cross-border data transport, encrypted communication and telecommunications
  services. These vary widely between jurisdictions.
- **Not a public service.** Do not operate this software as a relay service for third
  parties unless you have established the regulatory requirements that apply to you.
  Publishing a tool and operating a service are different activities with different
  obligations.

**No legal advice.** This project does not provide legal advice, and nothing in this
repository should be read as such. If you are unsure whether a particular use is
permitted, consult a qualified lawyer in your jurisdiction.

The authors do not control how this software is deployed and accept no liability for
misuse.

# mptp built-in transport (`[transport]`)

mptp compiles the Xray core (Xray core v1.260327.0) into the binary, and the REALITY
transport uses mptp's own TOML configuration directly. This document explains
**how to configure it and how to troubleshoot it**.

- To deploy → Section 2, "Full deployment steps", plus Section 3, "Field reference";
- Configured but unable to connect → Section 7, "Common error messages", plus
  Section 6, "Choosing and troubleshooting the `dest` site";
- The relay still runs an external Xray → Section 5, "Mixed mode".

---

## 0. First choose a transport type

Three of them: `tls` (the relay terminates TLS itself), `ws` (TLS is delegated to
the web server in front, and the tunnel hides behind the site path), `reality`
(borrows a third party's TLS handshake).

### Key points for `ws`

- The client's ALPN must be `http/1.1` only: advertising h2 as well makes the web
  server pick h2, and the WebSocket upgrade then never happens.
- Certificate pinning and fingerprinting cannot be used together. When
  impersonating a browser, xray's WebSocket dialer performs one extra hostname
  check; that check uses the system trust store and bypasses pinning, so a
  certificate that only pinning can vouch for gets rejected. If you use pinning,
  do not set a fingerprint; with a public-CA certificate you need neither.
- The web server's `proxy_read_timeout` must be increased (the default 60 seconds
  cuts idle tunnels).
- There may be middleboxes on the path that reap idle connections (measured on a
  residential ISP link to a remote relay: 11.5 seconds on 443, 30 seconds on
  3443). The smux keepalive interval must be shorter than that, otherwise the
  tunnel gets cut, the bridge reconnects, the relay's pool fills up with dead
  channels, and an avalanche follows. It is 5 seconds now.

## 0.1 Choosing the transport type

`[transport].type` has two values; **on real links use `tls`**:

| `type` | Certificate | Measured on a residential ISP link to a remote relay (2026-12-11) |
|---|---|---|
| **`tls`** | A **real certificate** for the relay's own domain, verifiable by the client | **38–55 Mbps** |
| `reality` | A borrowed handshake; the certificate **does not verify** against a public CA | 2.6–2.7 Mbps |

Reason: DPI on residential ISP links rate-limits long-lived encrypted connections
whose certificate chain does not validate, and it limits the **total volume** of
this class of traffic — the 8 REALITY channels together still came to 2.6 Mbps
(the probe ran serially; each channel measured 2.9 Mbps on its own, which looks
like "3 Mbps per flow" but is really 3 Mbps in total).

Control group (same residential ISP link to a remote relay, same time):

```
SSH (encrypted but not TLS)            24-49 Mbps
TLS @443, valid certificate chain      74-140 Mbps
TLS @443, chain does not verify (REALITY)  3.3 Mbps
TLS @7000, valid certificate chain     2.6-3.4 Mbps
frp (SSH tunnel, same direction)       1.5 Mbps
```

**Both conditions must hold to escape the throttle: the port is 443, and the
certificate chain validates.**

### Minimal `tls` configuration

```toml
# Relay side: keep the listener on loopback and put nginx/haproxy in front to
# route by SNI; traffic leaves on 443
[transport]
type = "tls"
listen = "127.0.0.1:7003"
server_name = "mptp.example.com"
certificate_file = "/etc/letsencrypt/live/example.com/fullchain.pem"
key_file = "/etc/letsencrypt/live/example.com/privkey.pem"

# Bridge side: only needs to match the SNI; the certificate chain is verified by a public CA
[transport]
type = "tls"
server_name = "mptp.example.com"
fingerprint = "chrome"
target = "127.0.0.1:19201"
```

Key points:

- Use a **public CA-signed** certificate (Let's Encrypt or similar). A self-signed
  certificate does not validate and is throttled just the same.
- `tls` **does not need a key pair**; `mptp keygen` is for `reality`.
- The certificate is **read only once at startup**. Xray's hot-reload ticker
  rewrites certificates while handshakes are in progress, which is a data race
  upstream; after renewing the certificate, restart the relay once.
- The client can pin the relay certificate's SHA-256 with
  `pinned_peer_cert_sha256` (only needed with a private CA; leave it empty with a
  public CA).

---

## 1. What this is

### 1.1 Why "one binary + one config" was not possible before

REALITY is an Xray capability; mptp does not do encryption itself. So the earlier
deployment shape was **two processes, two configs**:

| | Before | Now |
|---|---|---|
| Bridge | Xray process (REALITY client, exposing SOCKS5) | One `mptp client` process |
| Relay | Xray process (REALITY inbound, forwarding to `channel_listen`) | One `mptp server` process |
| Configuration | mptp's TOML **+** two Xray JSON files | Only mptp's TOML |
| Keys | Xray's UUID, reality private/public keys, shortId **+** mptp's token | Only mptp's `token` (the UUID is derived from it) |

Besides installing one more program, that Xray config also had to agree with
mptp's config (listen ports, keys, forwarding target); changing one side and
forgetting the other was routine.

Now the REALITY core is a third-party core **compiled into the mptp binary**, the
transport parameters live in mptp's own `[transport]` section, and each end runs a
single process with a single TOML file.

### 1.2 How the two ends are wired

```
Relay:  REALITY inbound ──► freedom outbound (redirect) ──► mptp channel listener
Bridge: SOCKS5 inbound (in-process) ──► REALITY outbound ──► relay
```

Three key points:

1. **Relay side**: the built-in transport redirects **all** received connections
   to its own channel listener (the freedom outbound's `redirect`). So whatever
   address the bridge requests inside the tunnel, it cannot reach anywhere else —
   the relay is not an open proxy, which is consistent with mptp's own principle
   that a client may only request proxies it has declared.
2. **Bridge side**: the built-in transport opens an **in-process SOCKS5** listener
   (an ephemeral port, bound to `127.0.0.1` only). Not one line of mptp's bridge
   code changed — it still speaks SOCKS5; only the other end is now the built-in
   transport instead of the external Xray process.
3. **What runs inside the tunnel is unchanged**: channel probing, smux
   multiplexing, RTT measurement, channel selection, striping — all as before.
   Only "how channels get established" changed.

### 1.3 The UUID comes from `token`

REALITY uses VLESS, and VLESS needs a UUID. mptp does not ask you to configure
another one: `config.UUIDFromToken` derives it from `token` with SHA-256 (an empty
`token` degrades to an all-zero UUID). The same `token` yields the same UUID on
both ends and after every restart.

So **`token` is both the HMAC key for the channel handshake and the source of the
VLESS UUID** — you maintain a single secret, and only need to keep it consistent
in two places (the two configs).

> `short_id` cannot be derived this way: REALITY requires it to be a short value
> that is identical on both ends and length-limited, so it can only be generated
> once and copied to both sides.

---

## 2. Full deployment steps

### 2.1 Generate keys (once, on the relay)

```bash
mptp keygen
# relay side ([transport] of server.toml)
private_key = "SEAoaM6fgLILFqnPohC8yg3z8I4Cc3o4tNrUnw7aY3E"

# bridge side ([transport] of client.toml)
public_key = "U-KTWkVLvjWfLhVjAe_JI6lx0fuykcEVh-lhIK-Gwm0"

# both sides
short_id = "ddc7acd2"
```

- `private_key` goes on the relay side **only** and must never leak; `public_key`
  is the public half of the same key pair and goes on the bridge side;
- `short_id` goes on both ends;
- Key format: base64 raw-url (no `=` padding); decoded it is a 32-byte X25519 key;
- `short_id` format: hex, **even** length, at most 16 characters (keygen generates
  8 characters = 4 bytes);
- When rotating keys, rotate all three values together, on both ends at once.

### 2.2 Relay configuration (server.toml)

See `conf/server.example.toml` for the template: remove the `# ` prefix from every
line of its `[transport]` section and the built-in transport is enabled (that
section contains only TOML lines, so it is directly usable once uncommented); then
fill in the values from `keygen`. The complete form:

```toml
# Channel listener: the built-in transport connects to it on this host; do not
# expose it to the public
channel_listen = "127.0.0.1:19201"

# Channel authentication key; the VLESS UUID is also derived from it — must be
# identical on both ends
token = "replace-with-your-own-long-random-string"

[transport]
type = "reality"

# Public address the REALITY inbound listens on for the outside world; the bridge
# must be able to reach it. Usually 443.
listen = "0.0.0.0:443"

# SNI, must be identical on both ends
server_name = "www.bing.com"

# The real HTTPS site whose certificate is borrowed; see Section 6
dest = "www.bing.com:443"

# The relay's REALITY private key (generated by mptp keygen)
private_key = "SEAoaM6fgLILFqnPohC8yg3z8I4Cc3o4tNrUnw7aY3E"

# Short ID, must be identical on both ends
short_id = "ddc7acd2"

# TLS fingerprint the client impersonates, default chrome (unused on the relay side)
fingerprint = "chrome"
```

### 2.3 Bridge configuration (client.toml)

See `conf/client.example.toml`; likewise remove the `# ` prefix from every line of
the `[transport]` section:

```toml
# Public address of the relay = the relay's [transport].listen address, not the
# channel listener port
server_addr = "relay.example.com:443"

# Must match server.toml
token = "replace-with-your-own-long-random-string"

# socks5 does not need to be set: the built-in transport ships an in-process
# SOCKS5, and mptp switches to it automatically
# socks5 = "127.0.0.1:11081"

[transport]
type = "reality"

# SNI, must be identical on both ends
server_name = "www.bing.com"

# The public key matching the relay's private key (generated by mptp keygen)
public_key = "U-KTWkVLvjWfLhVjAe_JI6lx0fuykcEVh-lhIK-Gwm0"

# Short ID, must be identical on both ends
short_id = "ddc7acd2"

# TLS fingerprint to impersonate, default chrome
fingerprint = "chrome"

# Address requested inside the tunnel, default "127.0.0.1:19201" (the relay's channel listener address)
target = "127.0.0.1:19201"
```

### 2.4 Start and verify

Order: **relay first, bridge second**.

```bash
# relay
mptp server -c /etc/mptp/server.toml
# bridge
mptp client -c /etc/mptp/client.toml
```

At startup the relay first probes the handshake shape of the `dest` site (waiting
up to 15 seconds). If the probe **never completes**, it reports an error and
exits:

```
server: transport: the site "www.bing.com:443" did not answer the handshake probe
```

> Note: this error appears only when "the probe never finishes". When TCP cannot
> connect at all (connection refused, DNS resolution failure), the probe ends
> immediately and the relay **starts as usual**; the failure is exposed only when
> the first channel is established (see Section 7.2). So "the relay will not
> start" and "channels cannot be established" are two separate problems.

A successful log looks like this:

```
level=INFO msg="transport ready"   component=server addr=0.0.0.0:443 type=reality
level=INFO msg="channel listener ready" component=server addr=127.0.0.1:19201 pool_size=8
```

```
level=INFO msg="transport ready"   component=client relay=relay.example.com:443 type=reality
level=INFO msg="bridge starting"   component=client server=relay.example.com:443 socks5=127.0.0.1:46685 pool_size=8
level=INFO msg="channel established" component=client worker=1 peer=relay.example.com:443
```

Verify:

```bash
mptp check -c /etc/mptp/server.toml    # config format self-check
mptp check -c /etc/mptp/client.toml
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:19200/   # relay-side service port
```

When troubleshooting, look at these three places:

| What | Where | Meaning |
|---|---|---|
| `transport ready` | Relay log | Present = the handshake probe passed, `dest` is usable |
| `channel established` | Bridge log | Absent = the tunnel is not up; see Section 7 |
| `mptp_channels_healthy` | The relay's Prometheus metrics | Number of healthy channels in the channel pool |

---

## 3. Field reference

### 3.1 Server `[transport]`

| Field | Type | Default | Required | Description |
|---|---|---|---|---|
| `type` | string | — | yes | Currently only `"reality"`; any other value is an immediate error, with no silent fallback |
| `listen` | string | — | yes | Public address (`host:port`) the REALITY inbound listens on for the outside world. The bridge must be able to reach it; `443` is usual |
| `server_name` | string | — | yes | SNI, **must be identical on both ends** |
| `dest` | string | — | yes | The real HTTPS site whose certificate is borrowed (`host:port`); requires TLS 1.3 + X25519, see Section 6 |
| `private_key` | string | — | yes | The relay's REALITY private key, base64 raw-url, 32 bytes after decoding |
| `short_id` | string | — | yes | hex, even length, ≤ 16 characters, **must be identical on both ends** |
| `fingerprint` | string | `"chrome"` | no | TLS fingerprint the client impersonates; **unused on the relay side** |

### 3.2 Client `[transport]`

| Field | Type | Default | Required | Description |
|---|---|---|---|---|
| `type` | string | — | yes | Currently only `"reality"` |
| `server_name` | string | — | yes | SNI, **must be identical on both ends** |
| `public_key` | string | — | yes | The public key matching the relay's private key, base64 raw-url, 32 bytes after decoding |
| `short_id` | string | — | yes | hex, even length, ≤ 16 characters, **must be identical on both ends** |
| `fingerprint` | string | `"chrome"` | no | The TLS fingerprint to impersonate |
| `target` | string | `"127.0.0.1:19201"` | no | Address requested inside the tunnel; **only matters when the relay runs an external Xray**, see Section 5 |

### 3.3 Interaction between top-level fields and `[transport]`

Client:

| Top-level field | With `[transport]` | Without `[transport]` |
|---|---|---|
| `server_addr` | **The relay's public address** (= the relay's `[transport].listen`); the built-in transport uses it to connect to the relay | The relay's channel listener address (`channel_listen`) |
| `socks5` | **Do not set it.** The built-in transport ships an in-process SOCKS5, and mptp switches to it automatically at startup | The external Xray's SOCKS5 address; empty = direct connection (for testing only) |
| `token` | Must be identical on both ends (the UUID is derived from it) | Must be identical on both ends |

Relay:

| Top-level field | With `[transport]` | Without `[transport]` |
|---|---|---|
| `channel_listen` | The built-in transport connects to it on this machine; it **must** be `127.0.0.1:19201`, and writing a public address is an immediate startup error | The channel listener address; **do not expose it publicly** (only sources on the relay itself are allowed) |

> The `socks5=` that `mptp check` prints is **the value from the config file**, not
> the in-process SOCKS5 address the built-in transport actually uses (`check` does
> not start the transport).

---

## 4. Two-end consistency checklist

When something goes wrong, check these five rows first — most connection failures
are a mismatch here:

| Value | Relay side | Bridge side | Consequence of a mismatch |
|---|---|---|---|
| `server_name` (SNI) | `[transport].server_name` | `[transport].server_name` | TLS handshake rejected; channels cannot be established |
| `short_id` | `[transport].short_id` | `[transport].short_id` | REALITY authentication fails; the connection is reset |
| `token` | top-level `token` | top-level `token` | VLESS UUIDs differ → handshake fails; HMAC authentication fails as well |
| Key pair | `[transport].private_key` | `[transport].public_key` | The private and public keys do not match → handshake fails |
| Relay public address | `[transport].listen` | top-level `server_addr` | Cannot reach the relay (it connects somewhere else, or the port is wrong) |

Running `mptp check -c <config>` on both configs confirms that the **format** is
fine, but it cannot confirm that the **values** are correct — a mismatch still
fails to connect.

---

## 5. Mixed mode: the relay runs an external Xray

One combination is possible: **the bridge uses the built-in transport while the
relay uses an external Xray** (for example, the Xray on the relay is already
running and inconvenient to replace). In this mode:

- The relay side **omits** `[transport]` (without the built-in transport there is
  no REALITY inbound on the relay; the external Xray's REALITY inbound accepts the
  connections);
- The external Xray's inbound must **forward connections to mptp's
  `channel_listen`** (configure the freedom outbound with `redirect`, or point the
  inbound directly at mptp's listening port);
- Only then does the bridge's `[transport].target` matter: it is **the address the
  bridge requests inside the tunnel**, and it must equal the relay's
  `channel_listen` address (default `127.0.0.1:19201`).

For comparison:

| What the relay runs | Bridge `[transport].target` | Meaning |
|---|---|---|
| Built-in transport (recommended) | Whatever you write has no effect | The built-in transport redirects all connections to its own channel listener, so `target` is ignored |
| External Xray | **Must** equal the relay's `channel_listen` | The external Xray forwards to the address the bridge requested, and `target` is that address |

In short: `target` exists for the case where the relay does not run the built-in
transport.

---

## 6. Choosing and troubleshooting the `dest` site

### 6.1 Why `dest` must be a real HTTPS site

REALITY works by **borrowing** a real site's TLS handshake: the ClientHello sent
by the bridge is not completed by the relay itself but passed on to the real site
(`dest`), and the relay sends the real site's handshake result back verbatim. So
from the outside this visit is **an ordinary HTTPS visit** — there is no
identifiable long-lived encrypted connection, and DPI on residential ISP links has
nothing to latch onto.

Therefore `dest` must be an HTTPS site that **really exists and completes a
handshake successfully**.

### 6.2 Hard requirements

- Must support **TLS 1.3**;
- Must accept **X25519-family key shares**.

Not every site qualifies — this is a constraint of REALITY itself, not a rule mptp
added. REALITY's handshake probe uses a pure-X25519 ClientHello (the TLS 1.3
default key share), so for sites that only accept P-256, or only accept a hybrid
PQ key share, the handshake shape cannot be learned (the symptom is that the relay
will not start, or it starts but channels cannot be established).

### 6.3 How to screen a site

Run this **on the relay machine** (the probe originates there as well):

```bash
openssl s_client -connect www.bing.com:443 -servername www.bing.com -tls1_3 </dev/null
```

Look for this line in the output:

```
Negotiated TLS1.3 group: X25519
```

- A group name containing `X25519` (`X25519` or `X25519MLKEM768`) → the site
  accepts the X25519 family and will most likely qualify;
- The line is empty, or the handshake is interrupted
  (`New, (NONE), Cipher is (NONE)`) → it does not qualify; pick another one;
- `X25519MLKEM768` is OpenSSL 3.5+'s hybrid group; it only says the site supports
  X25519+ML-KEM, and a few sites may still not accept a pure-X25519 ClientHello —
  **the probe result at relay startup is authoritative**.

The authoritative judge is still the relay itself. At startup the relay first
performs a **precheck** (connect to `dest`, do one TLS 1.3 handshake), then waits
for REALITY to probe the site's handshake shape (up to 15 seconds). If any step
fails it reports an error and exits immediately:

```
server: transport: the site "www.bing.com:443" is not reachable: dial tcp: ...
server: transport: the site "www.bing.com:443" does not answer with TLS 1.3: ...
server: transport: the site "www.bing.com:443" did not answer the handshake probe
```

The three errors mean different things; do not mix them up:

| Error | Meaning |
|---|---|
| `is not reachable` | TCP cannot connect: wrong port, DNS resolution failure, site blocked or filtered |
| `does not answer with TLS 1.3` | Connected, but not TLS 1.3: most likely the port is a plaintext port |
| `did not answer the handshake probe` | TLS handshakes, but the handshake shape REALITY needs cannot be learned: the site does not accept an X25519-family key share |

> The first two come from the **precheck**; they fail fast and point precisely. A
> `dest` that does not qualify (no X25519 support) shows up only in the third —
> REALITY's probe fails first and then gives up, whereas when the site's TCP
> cannot be reached it ends immediately. So when "the relay starts but channels
> cannot be established", it is most likely that `dest` does not qualify; screen
> again on the relay with the command from 6.3.

### 6.4 Common pitfalls

| Pitfall | Symptom | How to avoid it |
|---|---|---|
| The site does not support TLS 1.3 | The relay will not start and reports `does not answer with TLS 1.3` | Switch to a major site's HTTPS endpoint and screen it first with the 6.3 command |
| The site only accepts P-256 / only a hybrid key share | The relay will not start and reports `did not answer the handshake probe`; or it starts but channels cannot be established | Switch to a site that negotiates X25519 |
| `dest` port wrong or missing | The relay will not start and reports `is not reachable` | `dest` must include the port, usually `:443` |
| `dest` unreachable from the relay (blocked / filtered / firewalled) | The relay will not start and reports `is not reachable` | Switch sites; make sure the relay's egress works |
| `dest` does not qualify (no TLS 1.3 / no X25519) | The relay **will not start** and errors immediately (both the precheck and the probe fail) | Screen a replacement site on the relay with the 6.3 command |
| `dest` and `server_name` are not the same domain | The probe fails or the handshake misbehaves | Use the same domain for `dest` and the SNI (`dest` includes the port) |
| The site is temporarily flaking | The relay will not start | Switch to a stable major site |
| The port collides with another service | The relay will not start and reports `bind: address already in use` | Change the port; 443 is often taken by nginx / Xray |

---

## 7. Common error messages

### 7.1 Configuration validation (reported by `mptp check` or at startup)

| Error | Cause | How to fix it |
|---|---|---|
| `server.transport.type: unsupported transport type "vmess"` | `type` is wrong; only `"reality"` is supported at present | Change it to `type = "reality"` |
| `server.transport.listen must not be empty` | `listen` is missing | Fill in the relay's public address |
| `server.transport.listen must be host:port (got "0.0.0.0")` | `listen` is missing the port | Write `"0.0.0.0:443"` |
| `server.transport.server_name must not be empty` | `server_name` is missing | Fill in the SNI, identical on both ends |
| `server.transport.dest must not be empty` | `dest` is missing | Fill in a real HTTPS site |
| `server.transport.dest must be host:port (got "www.bing.com")` | `dest` is missing the port | Write `"www.bing.com:443"` |
| `server.transport.private_key must not be empty` | `private_key` is missing | The private key generated by `mptp keygen` |
| `server.transport.private_key must be base64 raw-url encoded (got "...")` | The private key was copied wrong (or contains whitespace/newlines) | Copy it verbatim |
| `server.transport.private_key must decode to 32 bytes (got 5)` | The private key is not an X25519 private key (wrong length) | Regenerate it with `mptp keygen` |
| `server.transport.short_id must not be empty` | `short_id` is missing | The short ID generated by `mptp keygen` |
| `server.transport.short_id must have an even length (got 3)` | The short ID has odd length | One byte = two hex characters; do not lose one |
| `server.transport.short_id must be at most 16 characters (got 20)` | The short ID is too long | Truncate it to ≤ 16 characters |
| `server.transport.short_id must be a hex string (got "zzzz")` | The short ID is not hex | Use only `0-9a-f` |
| `client.transport.public_key must ...` | Same shape as the private-key entries | See above |

(For the `client.transport.*` entries, the field name becomes `public_key`.)

### 7.2 Runtime

| Symptom / error | Cause | How to fix it |
|---|---|---|
| `server: transport: the site "..." is not reachable: ...` | The relay cannot reach the `dest` site (precheck failed) | See Section 6: switch sites / check the `dest` port / check the relay's egress |
| `server: transport: the site "..." does not answer with TLS 1.3: ...` | `dest` can be reached but is not TLS 1.3 (precheck failed) | The `dest` port is most likely a plaintext port; switch sites |
| `server: transport: the site "..." did not answer the handshake probe` | The relay's probe of `dest`'s handshake **never completes** (gives up after waiting up to 15 seconds) | See Section 6: switch sites / check the `dest` port / check the relay's egress |
| `listen pve (127.0.0.1:19200): listen tcp ...: bind: address already in use` | The service listen port is taken (commonly `[[listeners]]` colliding with the transport's `listen`) | Change the port; the transport's `listen` and the service port must not overlap |
| Bridge side: `[Error] transport/internet/reality: REALITY: received real certificate (potential MITM or redirection)` | **The public key does not match the relay's private key** (the relay treats the client as an ordinary visitor and forwards it to the `dest` site) | Run `mptp keygen` again, copy `public_key` to the bridge and `private_key` to the relay |
| Bridge side: `level=WARN msg="channel ended" ... err="hello: read tcp ...: connection reset by peer"` | The tunnel handshake was rejected: mismatched `short_id`, mismatched key pair, or mismatched `token` | Go through the consistency checklist in Section 4; `short_id` and `token` are the two easiest to get wrong |
| The bridge side never shows `channel established` | The tunnel is not up | Check whether `transport ready` appeared, then the two entries above |
| Bridge side: the port in `socks5=127.0.0.1:xxxxx` differs every time | Normal: the built-in transport uses an ephemeral port | Nothing to do |
| `unknown proxy requested` | The relay requested a proxy name the client did not declare | Unrelated to the transport: check the names in `[[proxies]]` and `[[listeners]]` |
| `dial local failed` | The client cannot reach the local service | Unrelated to the transport: check the `local` address in `[[proxies]]` |

---

## 8. Performance notes

- **Startup warm-up**: on the relay side REALITY must first learn the `dest`
  site's handshake shape (all three ALPN variants), and this learning runs in the
  background. Without warm-up, the first channel is stalled by REALITY for 5
  seconds; mptp waits for it **at startup** (up to 15 seconds), so the cost is
  paid by startup.
- **Connection establishment is in the millisecond range**: once warm-up is done,
  channel establishment measured **2.7ms**.
- **Everything inside the tunnel is unchanged**: probing, smux, channel selection,
  and striping behave exactly as they do with an external Xray; the built-in
  transport only changes the way channels are established.

---

## 9. Related files

| File | Contents |
|---|---|
| `conf/server.example.toml` | Relay config template; the `[transport]` section is commented out |
| `conf/client.example.toml` | Bridge config template; the `[transport]` section is commented out |
| `internal/config/transport.go` | Validation of `[transport]` and UUID derivation |
| `internal/transport/` | Implementation of the built-in REALITY transport |

# Third-Party Notices

mptp is distributed under the MIT License (see `LICENSE`). It links against
the following third-party components, each under its own license. When you
redistribute mptp — in source or binary form — you must keep these notices and
comply with the terms below.

## github.com/xtls/xray-core — Mozilla Public License 2.0

Used as an embedded library: mptp builds an Xray configuration in memory and
starts it in-process to provide the VLESS protocol, the WebSocket / TLS /
REALITY transports, and the process-internal SOCKS5 inbound.

Xray-core is licensed under the **Mozilla Public License, v. 2.0**. A copy of
that license is available at <https://mozilla.org/MPL/2.0/>.

**mptp does not modify any Xray-core source file.** The dependency is consumed
unmodified through the Go module system, so the file-level copyleft of MPL 2.0
applies only to Xray-core's own files. Per MPL 2.0 §3.3, mptp is a "Larger
Work" and may be distributed under the MIT License, provided that:

- Xray-core's source files are not modified (they are not), and
- Xray-core's license text and notices are preserved and reproduced here.

If you build a binary for distribution, include a copy of the MPL 2.0 text
alongside it.

## github.com/xtls/reality — Mozilla Public License 2.0

REALITY transport helpers, under the same terms as Xray-core.

## github.com/xtaci/smux — MIT License

Stream multiplexing over a single connection. mptp uses one smux session per
channel, and one smux stream per business connection.

## github.com/BurntSushi/toml — MIT License

TOML configuration parser.

## Other indirect dependencies

`go.sum` and the `require` blocks in `go.mod` list the full transitive
dependency set. Their licenses are their own; this file covers only the
components that shape mptp's architecture.

---

If you believe a component is missing from this list, please open an issue.

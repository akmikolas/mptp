// Package client implements the mptp home-side bridge.
//
// It maintains a pool of encrypted channel connections to the server, answers
// throughput probes, and dials local services on behalf of the server.
package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/xtaci/smux"

	"github.com/akmikolas/mptp/internal/config"
	"github.com/akmikolas/mptp/internal/protocol"
)

// Client is the home-side bridge.
type Client struct {
	cfg     *config.Client
	log     *slog.Logger
	proxies map[string]string
	// transfers holds the striped transfers that are running. A transfer
	// is created by the first OPEN of a connection and collects the
	// streams of its channels.
	transfers *transferRegistry
	// stripe holds the timeouts of the striped transfers.
	stripe stripeTimeouts
}

// New creates a Client.
func New(cfg *config.Client, log *slog.Logger) *Client {
	m := make(map[string]string, len(cfg.Proxies))
	for _, p := range cfg.Proxies {
		m[p.Name] = p.Local
	}
	cfg.ApplyDefaults()
	return &Client{
		cfg:       cfg,
		log:       log,
		proxies:   m,
		transfers: newTransferRegistry(),
		stripe:    defaultStripeTimeouts(),
	}
}

// Run starts pool_size channel workers and blocks until ctx is cancelled.
func (c *Client) Run(ctx context.Context) error {
	c.log.Info("bridge starting", "server", c.cfg.ServerAddr,
		"socks5", c.cfg.Socks5, "pool_size", c.cfg.PoolSize, "proxies", len(c.proxies))
	stagger := c.cfg.Stagger()
	for i := 0; i < c.cfg.PoolSize; i++ {
		worker := i
		go func() {
			if stagger > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Duration(worker) * stagger):
				}
			}
			c.channelLoop(ctx, worker)
		}()
	}
	<-ctx.Done()
	return nil
}

func (c *Client) channelLoop(ctx context.Context, id int) {
	backoff := c.cfg.ReconnectBackoff()
	for {
		if ctx.Err() != nil {
			return
		}
		start := time.Now()
		err := c.runChannel(ctx, id)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			c.log.Warn("channel ended", "worker", id, "err", err)
		}
		// Long-lived channel resets the backoff; a fast failure grows it.
		if time.Since(start) > 30*time.Second {
			backoff = c.cfg.ReconnectBackoff()
		} else {
			backoff *= 2
			if max := 5 * time.Second; backoff > max {
				backoff = max
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
	}
}

func (c *Client) runChannel(ctx context.Context, id int) error {
	conn, err := c.dialServer()
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer conn.Close()

	nonce, err := protocol.NewNonce()
	if err != nil {
		return err
	}
	if err := protocol.WriteFrame(conn, protocol.TypeHello,
		protocol.BuildHello(c.cfg.Token, c.cfg.ClientID, nonce)); err != nil {
		return err
	}
	// The relay answers the hello right away, but the ping and the probe
	// that follow it wait for their turn: the relay measures one channel
	// at a time so that the channels do not compete for the same uplink.
	// A handshake therefore has to outlast the queue of the probes that
	// are already running, which is why the budget is the dial timeout
	// and not a fixed ten seconds.
	_ = conn.SetDeadline(time.Now().Add(c.cfg.DialTimeout()))
	typ, payload, err := protocol.ReadFrame(conn)
	if err != nil {
		return fmt.Errorf("hello: %w", err)
	}
	if typ != protocol.TypeHelloOK {
		return fmt.Errorf("auth rejected: %s", strings.TrimSpace(string(payload)))
	}

	// The relay follows HELLO_OK with a PING and a PROBE, sent back to back.
	// The PING is answered with a PONG carrying the same payload so the
	// relay can measure this channel's round-trip time; because the relay
	// does not wait for the PONG before sending the PROBE, answering the
	// ping must not cost the handshake an extra RTT.
	//
	// Refresh the deadline first: the auth reply may have eaten a good part
	// of the handshake budget and the ping/probe frames are still in flight.
	_ = conn.SetDeadline(time.Now().Add(c.cfg.DialTimeout()))
	n, pings, err := readHandshake(conn)
	if err != nil {
		return err
	}
	if pings > 0 {
		c.log.Debug("handshake ping answered", "worker", id, "pings", pings)
	}

	chunk := protocol.ProbeChunkSize
	// The relay must send a size the bridge can echo in whole chunks. Accept
	// only an already normalized value so that both sides agree on the
	// framing and the probe can never desynchronise.
	if normalized, _ := protocol.NormalizeProbeSize(n); normalized != n {
		return fmt.Errorf("bad probe size %d (expected %d)", n, normalized)
	}
	chunkData := bytes.Repeat([]byte{'P'}, chunk)
	for sent := 0; sent < n; sent += chunk {
		if err := protocol.WriteFrame(conn, protocol.TypeProbeAck, chunkData); err != nil {
			return fmt.Errorf("probe ack: %w", err)
		}
	}
	_ = conn.SetDeadline(time.Time{})

	sess, err := smux.Client(conn, smuxConfig())
	if err != nil {
		return err
	}
	c.log.Info("channel established", "worker", id, "peer", c.cfg.ServerAddr)

	for {
		stream, err := sess.AcceptStream()
		if err != nil {
			return err
		}
		go c.handleStream(stream)
	}
}

// readHandshake consumes the frames the relay sends after HELLO_OK and
// returns the size of the throughput probe together with the number of pings
// that were answered.
//
// Every PING is echoed with a PONG carrying the identical payload: the relay
// uses the nonce to match the answer to its ping, and the time it takes for
// the PONG to come back is the round-trip time of this channel. A relay that
// does not send a PING (older version) is still fine, the PROBE frame is
// then simply the first frame that arrives.
func readHandshake(conn net.Conn) (probeSize, pings int, err error) {
	for {
		typ, payload, readErr := protocol.ReadFrame(conn)
		if readErr != nil {
			return 0, pings, fmt.Errorf("handshake: %w", readErr)
		}
		switch typ {
		case protocol.TypePing:
			// Echo the payload unchanged; the relay owns the nonce format.
			if err := protocol.WriteFrame(conn, protocol.TypePong, payload); err != nil {
				return 0, pings, fmt.Errorf("pong: %w", err)
			}
			pings++
		case protocol.TypeProbe:
			if len(payload) != 4 {
				return 0, pings, fmt.Errorf("bad probe frame: %d bytes", len(payload))
			}
			return int(binary.LittleEndian.Uint32(payload)), pings, nil
		default:
			return 0, pings, fmt.Errorf("unexpected frame %d during handshake", typ)
		}
	}
}

// handleStream serves one relay command stream.
//
// The relay may push several commands back to back on the same stream (a
// re-check sends "PING" and then "PROBE <n>"), so the commands are read in a
// loop instead of one line per stream.
//
// All reads of this stream go through a single bufio.Reader: the reader may
// already have buffered bytes that the relay sent after the command line,
// and a second reader would drop them, which would shift the probe bytes or
// the first bytes of a tunneled connection.
func (c *Client) handleStream(stream *smux.Stream) {
	br := bufio.NewReader(stream)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			stream.Close()
			return
		}
		fields := strings.Fields(line)
		switch {
		case len(fields) == 1 && fields[0] == "PING":
			// Latency probe: answer it and keep the stream open, the relay
			// sends more commands on it.
			if _, err := fmt.Fprint(stream, "PONG\n"); err != nil {
				stream.Close()
				return
			}
		case len(fields) == 2 && fields[0] == "PROBE":
			// Re-probe request from the relay: echo n bytes in 256KB chunks.
			c.echoProbe(stream, fields[1])
			stream.Close()
			return
		case len(fields) == 2 && fields[0] == "OPEN":
			c.openProxy(stream, br, fields[1])
			stream.Close()
			return
		case len(fields) == 4 && fields[0] == "OPEN":
			// Striped transfer: the streams of one connection share the
			// response. The transfer owns the stream from here on, so it
			// must not be closed when this function returns.
			if !c.openStriped(stream, br, fields[1], fields[2], fields[3]) {
				stream.Close()
			}
			return
		default:
			_, _ = fmt.Fprint(stream, "ERR bad request\n")
			stream.Close()
			return
		}
	}
}

// echoProbe answers a re-probe request by sending n filler bytes back on the
// stream; the relay measures the tail rate of those bytes.
func (c *Client) echoProbe(stream *smux.Stream, arg string) {
	n, err := strconv.Atoi(arg)
	if err != nil || n <= 0 || n > protocol.MaxPayload {
		return
	}
	data := bytes.Repeat([]byte{'P'}, protocol.ProbeChunkSize)
	for sent := 0; sent < n; {
		k := len(data)
		if rem := n - sent; rem < k {
			k = rem
		}
		if _, err := stream.Write(data[:k]); err != nil {
			return
		}
		sent += k
	}
}

// openProxy dials the declared local service and pipes the stream to it.
//
// The reader is the stream's single bufio.Reader, not a fresh one: it may
// still hold bytes that the relay sent right after the OPEN line, and those
// bytes belong to the tunneled connection.
func (c *Client) openProxy(stream *smux.Stream, br *bufio.Reader, name string) {
	target, ok := c.proxies[name]
	if !ok {
		c.log.Warn("unknown proxy requested", "proxy", name)
		_, _ = fmt.Fprint(stream, "ERR unknown proxy\n")
		return
	}
	local, err := net.DialTimeout("tcp", target, c.cfg.DialTimeout())
	if err != nil {
		c.log.Warn("dial local failed", "proxy", name, "target", target, "err", err)
		_, _ = fmt.Fprint(stream, "ERR dial local failed\n")
		return
	}
	defer local.Close()
	if _, err := fmt.Fprint(stream, "OK\n"); err != nil {
		return
	}
	// stream -> local
	go func() {
		_, _ = io.Copy(local, br)
		_ = local.(*net.TCPConn).CloseWrite()
	}()
	// local -> stream
	_, _ = io.Copy(stream, local)
}

// dialServer connects to the server channel port, optionally through a local
// SOCKS5 proxy (typically Xray REALITY).
func (c *Client) dialServer() (net.Conn, error) {
	// The address the bridge asks for inside the tunnel is the relay's
	// channel listener. It is only different from ServerAddr when a
	// transport is in the way: the transport delivers the connection to the
	// relay, so asking for the relay's public address would be wrong.
	target := c.cfg.ServerAddr
	if c.cfg.TunnelTarget != "" {
		target = c.cfg.TunnelTarget
	}
	var conn net.Conn
	var err error
	if c.cfg.Socks5 == "" {
		conn, err = net.DialTimeout("tcp", target, c.cfg.DialTimeout())
	} else {
		conn, err = dialSocks5(c.cfg.Socks5, target, c.cfg.DialTimeout())
	}
	if err != nil {
		return nil, err
	}
	// Nagle's algorithm would hold back every small write until the
	// previous one is acknowledged, which costs a full round trip on a
	// link that is far away. The frames are small and frequent, so they
	// must go out as they are.
	protocol.SetNoDelay(conn)
	return conn, nil
}

// dialSocks5 performs a minimal SOCKS5 CONNECT (no auth).
func dialSocks5(socksAddr, target string, timeout time.Duration) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp", socksAddr, timeout)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(timeout))

	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		conn.Close()
		return nil, err
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil {
		conn.Close()
		return nil, err
	}
	if resp[0] != 0x05 || resp[1] != 0x00 {
		conn.Close()
		return nil, fmt.Errorf("socks5: auth rejected")
	}

	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		conn.Close()
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		conn.Close()
		return nil, fmt.Errorf("socks5: bad port %q", portStr)
	}

	req := []byte{0x05, 0x01, 0x00}
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			req = append(req, 0x01)
			req = append(req, ip4...)
		} else {
			req = append(req, 0x04)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			conn.Close()
			return nil, fmt.Errorf("socks5: host too long")
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	req = append(req, byte(port>>8), byte(port))
	if _, err := conn.Write(req); err != nil {
		conn.Close()
		return nil, err
	}

	br := bufio.NewReader(conn)
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(br, hdr); err != nil {
		conn.Close()
		return nil, err
	}
	if hdr[0] != 0x05 || hdr[1] != 0x00 {
		conn.Close()
		return nil, fmt.Errorf("socks5: connect failed (rep=%d)", hdr[1])
	}
	switch hdr[3] {
	case 0x01:
		_, _ = io.CopyN(io.Discard, br, 4+2)
	case 0x04:
		_, _ = io.CopyN(io.Discard, br, 16+2)
	case 0x03:
		l, err := br.ReadByte()
		if err != nil {
			conn.Close()
			return nil, err
		}
		_, _ = io.CopyN(io.Discard, br, int64(l)+2)
	default:
		conn.Close()
		return nil, fmt.Errorf("socks5: bad atyp %d", hdr[3])
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func smuxConfig() *smux.Config {
	cfg := smux.DefaultConfig()
	cfg.Version = 2
	// The keepalive has to be well clear of the timeout, and the timeout
	// has to be longer than the time a link may stay quiet. A 20 second
	// interval with a 60 second timeout closed every channel after a
	// minute: the NOP frames that answer the ping did not always get
	// through, and a single missed answer was enough to end the session.
	//
	// The interval also has to be shorter than the time a middlebox on
	// the path lets an idle connection live. On a home link that is
	// about ten seconds, so five keeps the traffic from looking idle.
	cfg.KeepAliveInterval = 5 * time.Second
	cfg.KeepAliveTimeout = 300 * time.Second
	cfg.MaxFrameSize = 65535
	cfg.MaxStreamBuffer = 4 * 1024 * 1024
	cfg.MaxReceiveBuffer = 16 * 1024 * 1024
	return cfg
}

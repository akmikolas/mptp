package client

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/xtaci/smux"

	"github.com/akmikolas/mptp/internal/config"
	"github.com/akmikolas/mptp/internal/protocol"
)

// testClient builds a bridge with the given proxy declarations.
func testClient(t *testing.T, proxies ...config.Proxy) *Client {
	t.Helper()
	cfg := &config.Client{
		ServerAddr:         "127.0.0.1:1",
		Token:              "test-token",
		PoolSize:           1,
		DialTimeoutSeconds: 5,
		Proxies:            proxies,
	}
	return New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// smuxPair returns a relay-side and a bridge-side smux session connected to
// each other over a loopback connection.
func smuxPair(t *testing.T) (relay, bridge *smux.Session) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	acceptCh := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			close(acceptCh)
			return
		}
		acceptCh <- conn
	}()

	local, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	peer, ok := <-acceptCh
	if !ok {
		t.Fatal("accept failed")
	}
	relay, err = smux.Server(peer, smuxConfig())
	if err != nil {
		t.Fatalf("smux server: %v", err)
	}
	bridge, err = smux.Client(local, smuxConfig())
	if err != nil {
		t.Fatalf("smux client: %v", err)
	}
	t.Cleanup(func() {
		_ = relay.Close()
		_ = bridge.Close()
	})
	return relay, bridge
}

// serveBridge hands the next accepted stream to the bridge's command loop.
func serveBridge(t *testing.T, bridge *smux.Session, c *Client) {
	t.Helper()
	go func() {
		stream, err := bridge.AcceptStream()
		if err != nil {
			return
		}
		c.handleStream(stream)
	}()
}

// echoServer starts a TCP service that echoes everything back.
func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return ln.Addr().String()
}

// The relay re-checks a channel by sending "PING" and then "PROBE <n>" on
// the same stream. The bridge has to answer the ping, keep the stream open
// and serve the probe afterwards.
func TestHandleStreamPingThenProbe(t *testing.T) {
	relay, bridge := smuxPair(t)
	c := testClient(t)

	stream, err := relay.OpenStream()
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	serveBridge(t, bridge, c)
	_ = stream.SetReadDeadline(time.Now().Add(10 * time.Second))

	if _, err := fmt.Fprint(stream, "PING\n"); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	br := bufio.NewReader(stream)
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read pong: %v", err)
	}
	if strings.TrimSpace(line) != "PONG" {
		t.Fatalf("reply = %q, want PONG", line)
	}

	if _, err := fmt.Fprint(stream, "PROBE 100\n"); err != nil {
		t.Fatalf("write probe: %v", err)
	}
	buf := make([]byte, 100)
	if _, err := io.ReadFull(br, buf); err != nil {
		t.Fatalf("read probe bytes: %v", err)
	}
	for i, b := range buf {
		if b != 'P' {
			t.Fatalf("probe byte %d = %q, want 'P'", i, b)
		}
	}
}

// A probe larger than one chunk is sent in 256KB pieces; the relay reads
// the exact byte count it asked for.
func TestHandleStreamProbeMultipleChunks(t *testing.T) {
	relay, bridge := smuxPair(t)
	c := testClient(t)

	stream, err := relay.OpenStream()
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	serveBridge(t, bridge, c)
	_ = stream.SetReadDeadline(time.Now().Add(10 * time.Second))

	const n = protocol.ProbeChunkSize + 1234
	if _, err := fmt.Fprintf(stream, "PROBE %d\n", n); err != nil {
		t.Fatalf("write probe: %v", err)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(bufio.NewReader(stream), buf); err != nil {
		t.Fatalf("read probe bytes: %v", err)
	}
	for i, b := range buf {
		if b != 'P' {
			t.Fatalf("probe byte %d = %q, want 'P'", i, b)
		}
	}
}

// The relay may send the OPEN command and the first payload bytes in one
// write. The bridge's reader buffers them together, so the tunnel has to
// continue from that same buffer: a second reader would swallow the first
// bytes of the tunneled connection.
func TestHandleStreamOpenKeepsBufferedBytes(t *testing.T) {
	addr := echoServer(t)
	c := testClient(t, config.Proxy{Name: "echo", Local: addr})
	relay, bridge := smuxPair(t)

	stream, err := relay.OpenStream()
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	serveBridge(t, bridge, c)
	_ = stream.SetReadDeadline(time.Now().Add(10 * time.Second))

	payload := []byte("hello tunnel")
	if _, err := stream.Write(append([]byte("OPEN echo\n"), payload...)); err != nil {
		t.Fatalf("write: %v", err)
	}
	br := bufio.NewReader(stream)
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read ok: %v", err)
	}
	if strings.TrimSpace(line) != "OK" {
		t.Fatalf("reply = %q, want OK", line)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(br, got); err != nil {
		t.Fatalf("read payload: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload = %q, want %q", got, payload)
	}
}

// An unknown proxy name has to be refused instead of dialling something
// else.
func TestHandleStreamOpenUnknownProxy(t *testing.T) {
	relay, bridge := smuxPair(t)
	c := testClient(t)

	stream, err := relay.OpenStream()
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	serveBridge(t, bridge, c)
	_ = stream.SetReadDeadline(time.Now().Add(10 * time.Second))

	if _, err := fmt.Fprint(stream, "OPEN nope\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	line, err := bufio.NewReader(stream).ReadString('\n')
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	if strings.TrimSpace(line) != "ERR unknown proxy" {
		t.Fatalf("reply = %q, want ERR unknown proxy", line)
	}
}

// A command the bridge does not know ends the stream with an error.
func TestHandleStreamBadRequest(t *testing.T) {
	relay, bridge := smuxPair(t)
	c := testClient(t)

	stream, err := relay.OpenStream()
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	serveBridge(t, bridge, c)
	_ = stream.SetReadDeadline(time.Now().Add(10 * time.Second))

	if _, err := fmt.Fprint(stream, "WHAT IS THIS\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	line, err := bufio.NewReader(stream).ReadString('\n')
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	if strings.TrimSpace(line) != "ERR bad request" {
		t.Fatalf("reply = %q, want ERR bad request", line)
	}
}

// The handshake answers a ping with a pong carrying the identical payload
// and then reads the probe size.
func TestReadHandshakeAnswersPing(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	local, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer local.Close()
	peer, err := ln.Accept()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	defer peer.Close()

	nonce := []byte{0xde, 0xad, 0xbe, 0xef, 0x01, 0x02, 0x03, 0x04}
	const wantProbe = 2 * protocol.ProbeChunkSize
	go func() {
		_ = protocol.WriteFrame(peer, protocol.TypePing, nonce)
		hdr := make([]byte, 4)
		binary.LittleEndian.PutUint32(hdr, wantProbe)
		_ = protocol.WriteFrame(peer, protocol.TypeProbe, hdr)
		// The pong has to come back with the very same payload.
		typ, payload, err := protocol.ReadFrame(peer)
		if err != nil {
			return
		}
		if typ != protocol.TypePong || !bytes.Equal(payload, nonce) {
			t.Errorf("pong = type %d payload %x, want type %d payload %x",
				typ, payload, protocol.TypePong, nonce)
		}
	}()

	n, pings, err := readHandshake(local)
	if err != nil {
		t.Fatalf("read handshake: %v", err)
	}
	if n != wantProbe {
		t.Fatalf("probe size = %d, want %d", n, wantProbe)
	}
	if pings != 1 {
		t.Fatalf("pings = %d, want 1", pings)
	}
}

// A relay that does not send a ping (older version) still works: the probe
// frame is simply the first frame that arrives.
func TestReadHandshakeWithoutPing(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	local, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer local.Close()
	peer, err := ln.Accept()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	defer peer.Close()

	const wantProbe = 3 * protocol.ProbeChunkSize
	go func() {
		hdr := make([]byte, 4)
		binary.LittleEndian.PutUint32(hdr, wantProbe)
		_ = protocol.WriteFrame(peer, protocol.TypeProbe, hdr)
	}()

	n, pings, err := readHandshake(local)
	if err != nil {
		t.Fatalf("read handshake: %v", err)
	}
	if n != wantProbe {
		t.Fatalf("probe size = %d, want %d", n, wantProbe)
	}
	if pings != 0 {
		t.Fatalf("pings = %d, want 0", pings)
	}
}

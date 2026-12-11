package e2e_test

// End-to-end coverage for the embedded transport.
//
// When a transport is configured, the channels no longer travel over a plain
// TCP connection: the bridge dials the SOCKS5 listener of the in-process
// transport, the transport tunnels the connection through REALITY to the
// relay's own transport, and that transport hands it to the relay's channel
// listener. The mptp protocol itself does not know about any of this, so the
// test has to prove that the whole stack still works on top of it.
//
// The test also covers the plain mode: a configuration without a transport
// section has to behave exactly as before.
//
// The test never touches the internet. REALITY borrows the TLS handshake of a
// real HTTPS site, so the test runs a local TLS server and points the
// transport's "dest" at it.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akmikolas/mptp/internal/client"
	"github.com/akmikolas/mptp/internal/config"
	"github.com/akmikolas/mptp/internal/server"
	"github.com/akmikolas/mptp/internal/transport"
)

// localTLSDest is the stand-in for the HTTPS site the REALITY server borrows
// its TLS handshake from.
//
// The relay forwards the bridge's ClientHello to that site and reuses its
// answer, so the site has to speak TLS 1.3 and present a certificate for the
// SNI the bridge uses. A test must not depend on the internet, so the site is
// a local TLS server with a self-signed certificate.
func localTLSDest(t *testing.T) string {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "example.com"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		DNSNames:              []string{"example.com"},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	})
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
				// Only the handshake matters here: the REALITY server
				// borrows the ServerHello and the certificate, the body
				// is never used.
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()
	return ln.Addr().String()
}

// transportTarget serves a deterministic payload.
//
// The payload has a pattern in it, so a stream that is scrambled or truncated
// on the way through the tunnel is caught and not only a length mismatch.
func transportTarget(t *testing.T, payload []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// startRelay starts the mptp relay and waits until it is ready.
//
// The relay has to be up before the bridge dials in: the transport hands
// every accepted connection to the channel listener, and a connection that
// arrives before that listener exists is lost. The metrics endpoint answers
// only after the channel listener and the proxy listeners are up, so it is
// the readiness signal.
func startRelay(t *testing.T, cfg *config.Server, logger *slog.Logger) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	errCh := make(chan error, 1)
	go func() { errCh <- server.New(cfg, logger).Run(ctx) }()

	metricsURL := "http://" + cfg.MetricsListen + "/metrics"
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-errCh:
			t.Fatalf("relay exited: %v", err)
		default:
		}
		resp, err := http.Get(metricsURL)
		if err == nil {
			resp.Body.Close()
			return metricsURL
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the relay did not come up")
	return ""
}

// startBridge starts the mptp bridge.
//
// The bridge establishes its channel on its own: it retries with a backoff
// until the relay is reachable, so there is nothing to wait for here.
func startBridge(t *testing.T, cfg *config.Client, logger *slog.Logger) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		if err := client.New(cfg, logger).Run(ctx); err != nil {
			t.Logf("bridge: %v", err)
		}
	}()
}

// fetchThroughTunnel waits until the relay forwards a request and returns the
// time that took.
//
// The tunnel comes up asynchronously: the bridge has to establish its channel
// first, and the relay only accepts a user connection once a healthy channel
// exists. Polling the listener is therefore the readiness check, and the
// elapsed time is the cost of the whole stack coming up.
func fetchThroughTunnel(t *testing.T, start time.Time, url string, want []byte) time.Duration {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				if !bytes.Equal(body, want) {
					t.Fatalf("body mismatch: got %d bytes, want %d", len(body), len(want))
				}
				return time.Since(start)
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the tunnel did not come up")
	return 0
}

// waitAccepted waits until the relay has accepted at least one channel.
//
// The counter is the proof that a channel was really established: a request
// could also succeed over a channel that the relay has not accounted for.
func waitAccepted(t *testing.T, metricsURL string) float64 {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	accepted := 0.0
	for time.Now().Before(deadline) {
		accepted = metricValue(t, metricsURL, "mptp_channel_accepted_total")
		if accepted >= 1 {
			return accepted
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("mptp_channel_accepted_total = %v, want >= 1: no channel was accepted", accepted)
	return accepted
}

// bufferedConn is a connection whose reads go through a buffered reader.
//
// The SOCKS5 reply has a variable length, so it has to be read through a
// buffered reader. A reader that is dropped afterwards would lose the bytes
// it already holds.
type bufferedConn struct {
	net.Conn
	br *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.br.Read(p) }

// socksConnect performs the SOCKS5 handshake the bridge speaks and returns
// the connected socket.
//
// The reply of the SOCKS5 inbound is written before the tunnel is even
// opened, so a successful handshake proves nothing about the tunnel: the
// caller has to carry a payload to see the other end.
func socksConnect(socksAddr, target string) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp", socksAddr, 10*time.Second)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))

	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		conn.Close()
		return nil, err
	}
	greeting := make([]byte, 2)
	if _, err := io.ReadFull(conn, greeting); err != nil {
		conn.Close()
		return nil, err
	}
	if greeting[0] != 0x05 || greeting[1] != 0x00 {
		conn.Close()
		return nil, fmt.Errorf("socks5: authentication rejected")
	}

	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		conn.Close()
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		conn.Close()
		return nil, fmt.Errorf("socks5: bad target port %q", portStr)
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
		return nil, fmt.Errorf("socks5: connect failed with %d", hdr[1])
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
		return nil, fmt.Errorf("socks5: bad address type %d", hdr[3])
	}
	_ = conn.SetDeadline(time.Time{})
	return &bufferedConn{Conn: conn, br: br}, nil
}

// echoServer is a TCP server that sends every byte back.
//
// It is the target of the transport pair the handshake is measured on: the
// transport of the mptp stack hands every connection to the relay's channel
// listener, so the other end of the tunnel is only visible with a pair of
// its own.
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

// measureTransportHandshake returns the time a plain TCP connection needs to
// travel through a transport pair and back.
//
// The measurement uses a transport pair of its own, with an echo server as
// its target: the transport of the mptp stack redirects every connection to
// the relay's channel listener, so the far end of the tunnel is not visible
// there.
func measureTransportHandshake(t *testing.T, dest, priv, pub, shortID, uuid string) time.Duration {
	t.Helper()

	echo := echoServer(t)
	listen := fmt.Sprintf("127.0.0.1:%d", freePort(t))

	relay, err := transport.NewServer(&transport.Config{
		Type:        transport.TypeReality,
		Listen:      listen,
		ServerName:  "example.com",
		Dest:        dest,
		PrivateKey:  priv,
		ShortID:     shortID,
		Fingerprint: "chrome",
		UUID:        uuid,
	}, echo)
	if err != nil {
		t.Fatalf("start the relay transport: %v", err)
	}
	t.Cleanup(func() { _ = relay.Close() })

	bridge, err := transport.NewClient(&transport.Config{
		Type:        transport.TypeReality,
		Address:     listen,
		ServerName:  "example.com",
		PublicKey:   pub,
		ShortID:     shortID,
		Fingerprint: "chrome",
		UUID:        uuid,
	}, echo)
	if err != nil {
		t.Fatalf("start the bridge transport: %v", err)
	}
	t.Cleanup(func() { _ = bridge.Close() })

	start := time.Now()
	conn, err := socksConnect(bridge.Addr(), echo)
	if err != nil {
		t.Fatalf("connect through the transport: %v", err)
	}
	defer conn.Close()

	// The SOCKS5 reply arrives before the tunnel is open, so the payload
	// has to make the whole round trip for the measurement to mean
	// anything.
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	payload := []byte("mptp transport handshake")
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("write through the transport: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read through the transport: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload mismatch: got %q, want %q", got, payload)
	}
	return time.Since(start)
}

// countingProxy forwards TCP connections to a target and counts them.
//
// The proxy is the proof that the traffic really went through the transport.
// It sits between the relay's transport and the relay's channel listener, so
// a connection that it counts is one the transport delivered. A bridge that
// reached the channel listener on its own would not show up here.
type countingProxy struct {
	addr  string
	conns atomic.Int64
}

// Connections returns the number of connections the proxy has forwarded.
func (p *countingProxy) Connections() int64 { return p.conns.Load() }

// startCountingProxy starts the proxy and forwards to target.
func startCountingProxy(t *testing.T, target string) *countingProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	p := &countingProxy{addr: ln.Addr().String()}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			p.conns.Add(1)
			go func() {
				defer conn.Close()
				upstream, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer upstream.Close()
				// A half close has to travel with the data: the tunnel
				// closes its write side when the channel ends.
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					_, _ = io.Copy(upstream, conn)
					_ = upstream.(*net.TCPConn).CloseWrite()
				}()
				go func() {
					defer wg.Done()
					_, _ = io.Copy(conn, upstream)
					_ = conn.(*net.TCPConn).CloseWrite()
				}()
				wg.Wait()
			}()
		}
	}()
	return p
}

// The whole stack has to work when the channels travel through the embedded
// transport: the bridge dials the transport's own SOCKS5 listener, the
// transport carries the channel to the relay, and the relay hands it to the
// channel listener.
func TestEmbeddedTransportCarriesWholeStack(t *testing.T) {
	const token = "e2e-transport-token"

	payload := stripePayload(128 << 10)
	target := transportTarget(t, payload)

	// The site the relay borrows its TLS handshake from. It has to be a
	// local server: the test must not depend on the internet.
	dest := localTLSDest(t)

	channelPort := freePort(t)
	listenerPort := freePort(t)
	metricsPort := freePort(t)
	transportPort := freePort(t)

	channelAddr := fmt.Sprintf("127.0.0.1:%d", channelPort)
	transportAddr := fmt.Sprintf("127.0.0.1:%d", transportPort)

	// The key pair belongs to the relay, the short id is shared by both
	// ends, and the user id is derived from the token both ends already
	// know.
	priv, pub, err := transport.GenerateKeyPair()
	if err != nil {
		t.Fatalf("generate key pair: %v", err)
	}
	shortID, err := transport.GenerateShortID()
	if err != nil {
		t.Fatalf("generate short id: %v", err)
	}
	uuid := config.UUIDFromToken(token)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// The proxy sits between the relay's transport and the relay's channel
	// listener. Every connection it counts is one the transport delivered,
	// so the counter proves that the channel really went through the
	// tunnel and not around it.
	proxy := startCountingProxy(t, channelAddr)

	// The relay side of the transport: every connection it accepts is
	// handed to the relay's channel listener.
	transportStart := time.Now()
	relayTransport, err := transport.NewServer(&transport.Config{
		Type:        transport.TypeReality,
		Listen:      transportAddr,
		ServerName:  "example.com",
		Dest:        dest,
		PrivateKey:  priv,
		ShortID:     shortID,
		Fingerprint: "chrome",
		UUID:        uuid,
	}, proxy.addr)
	if err != nil {
		t.Fatalf("start the relay transport: %v", err)
	}
	t.Cleanup(func() { _ = relayTransport.Close() })
	t.Logf("relay transport ready in %s", time.Since(transportStart))

	srvCfg := &config.Server{
		ChannelListen:          channelAddr,
		Token:                  token,
		PoolSize:               1,
		ProbeBytes:             65536,
		ProbeTimeoutSeconds:    5,
		ProbeThresholdMbps:     1,
		QuickRejectMS:          2000,
		QueueTimeoutSeconds:    5,
		ReprobeIntervalSeconds: 0,
		MetricsListen:          fmt.Sprintf("127.0.0.1:%d", metricsPort),
		Listeners:              []config.Listener{{Name: "target", Listen: fmt.Sprintf("127.0.0.1:%d", listenerPort)}},
		// The transport section of a real configuration file. The relay
		// itself never looks at it: the command layer starts the
		// transport and hands it the channel listener.
		Transport: config.Transport{
			Type:        "reality",
			Listen:      transportAddr,
			ServerName:  "example.com",
			Dest:        dest,
			PrivateKey:  priv,
			ShortID:     shortID,
			Fingerprint: "chrome",
		},
	}
	metricsURL := startRelay(t, srvCfg, logger)

	// The bridge side of the transport: a SOCKS5 listener on the loopback
	// interface that tunnels everything to the relay.
	bridgeTransport, err := transport.NewClient(&transport.Config{
		Type:        transport.TypeReality,
		Address:     transportAddr,
		ServerName:  "example.com",
		PublicKey:   pub,
		ShortID:     shortID,
		Fingerprint: "chrome",
		UUID:        uuid,
	}, channelAddr)
	if err != nil {
		t.Fatalf("start the bridge transport: %v", err)
	}
	t.Cleanup(func() { _ = bridgeTransport.Close() })

	cliCfg := &config.Client{
		// The public address of the relay: with a transport in the way
		// that is the transport's listener, not the channel listener.
		ServerAddr: transportAddr,
		Token:      token,
		// The bridge speaks SOCKS5 to itself, exactly as it did with an
		// externally installed Xray. The address is the one the embedded
		// transport hands out.
		Socks5:             bridgeTransport.Addr(),
		PoolSize:           1,
		ReconnectBackoffMS: 100,
		DialTimeoutSeconds: 5,
		Proxies:            []config.Proxy{{Name: "target", Local: target.Listener.Addr().String()}},
		Transport: config.Transport{
			Type:        "reality",
			ServerName:  "example.com",
			PublicKey:   pub,
			ShortID:     shortID,
			Fingerprint: "chrome",
			// Inside the tunnel the bridge asks for the relay's channel
			// listener. The relay's transport redirects every connection
			// to that listener anyway.
			Target: channelAddr,
		},
		TunnelTarget: channelAddr,
	}

	// The transport on its own: a plain TCP connection that enters on the
	// bridge side comes out on the relay side. The measurement is what the
	// REALITY handshake costs, without the mptp protocol in the way.
	handshake := measureTransportHandshake(t, dest, priv, pub, shortID, uuid)
	t.Logf("transport handshake: %s", handshake)

	// The tunnel has to come up and carry the payload unchanged.
	bridgeStart := time.Now()
	startBridge(t, cliCfg, logger)

	base := fmt.Sprintf("http://127.0.0.1:%d/", listenerPort)
	tunnelUp := fetchThroughTunnel(t, bridgeStart, base, payload)
	t.Logf("tunnel up: %s", tunnelUp)

	// A channel was really accepted, not just a request that somehow got
	// through.
	if accepted := waitAccepted(t, metricsURL); accepted < 1 {
		t.Fatalf("mptp_channel_accepted_total = %v, want >= 1", accepted)
	}

	// The channel was delivered by the transport: the proxy between the
	// transport and the channel listener has seen it.
	conns := proxy.Connections()
	if conns < 1 {
		t.Fatalf("the transport delivered %d connections to the channel listener, want >= 1", conns)
	}
	t.Logf("the transport delivered %d connection(s) to the channel listener", conns)

	// The bridge has to dial the transport, not the relay: the two
	// addresses are different ports on the loopback interface.
	if bridgeTransport.Addr() == transportAddr {
		t.Fatal("the bridge transport exposes the relay's public address")
	}
}

// A configuration without a transport section has to behave exactly as
// before: the channels are plain TCP connections to the relay.
func TestWithoutTransportPlainChannelsStillWork(t *testing.T) {
	const token = "e2e-plain-token"

	payload := stripePayload(64 << 10)
	target := transportTarget(t, payload)

	channelPort := freePort(t)
	listenerPort := freePort(t)
	metricsPort := freePort(t)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	srvCfg := &config.Server{
		ChannelListen:          fmt.Sprintf("127.0.0.1:%d", channelPort),
		Token:                  token,
		PoolSize:               1,
		ProbeBytes:             65536,
		ProbeTimeoutSeconds:    5,
		ProbeThresholdMbps:     1,
		QuickRejectMS:          2000,
		QueueTimeoutSeconds:    5,
		ReprobeIntervalSeconds: 0,
		MetricsListen:          fmt.Sprintf("127.0.0.1:%d", metricsPort),
		Listeners:              []config.Listener{{Name: "target", Listen: fmt.Sprintf("127.0.0.1:%d", listenerPort)}},
	}
	cliCfg := &config.Client{
		ServerAddr:         fmt.Sprintf("127.0.0.1:%d", channelPort),
		Token:              token,
		PoolSize:           1,
		ReconnectBackoffMS: 100,
		DialTimeoutSeconds: 5,
		Proxies:            []config.Proxy{{Name: "target", Local: target.Listener.Addr().String()}},
	}

	metricsURL := startRelay(t, srvCfg, logger)

	bridgeStart := time.Now()
	startBridge(t, cliCfg, logger)

	base := fmt.Sprintf("http://127.0.0.1:%d/", listenerPort)
	fetchThroughTunnel(t, bridgeStart, base, payload)

	if accepted := waitAccepted(t, metricsURL); accepted < 1 {
		t.Fatalf("mptp_channel_accepted_total = %v, want >= 1", accepted)
	}
}

// A transport section that cannot work has to be rejected when the
// configuration is loaded, not when the first handshake fails.
func TestClientConfigRejectsBrokenTransportKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.toml")
	body := `
server_addr = "127.0.0.1:19201"
token = "e2e-token"
socks5 = "127.0.0.1:1080"

[transport]
type = "reality"
server_name = "example.com"
public_key = "not-a-real-key"
short_id = "0123abcd"
fingerprint = "chrome"
target = "127.0.0.1:19201"

[[proxies]]
name = "target"
local = "127.0.0.1:8080"
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write the config file: %v", err)
	}
	if _, err := config.LoadClient(path); err == nil {
		t.Fatal("LoadClient accepted a transport with a broken public key")
	}
}

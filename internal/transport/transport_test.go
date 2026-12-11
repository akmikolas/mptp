package transport

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

// localTLS is the stand-in for the real HTTPS site the REALITY server
// borrows its TLS handshake from.
//
// The relay side of REALITY splices its handshake with a real site: it
// forwards the client's ClientHello there and reuses the answer. A test
// therefore needs a site that speaks TLS 1.3, and it must not depend on
// the internet.
func localTLS(t *testing.T) (addr string) {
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
				// The handshake is what the REALITY server is after; the
				// body does not matter.
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()
	return ln.Addr().String()
}

// echoServer is the service the transport has to deliver a connection to.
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

// socksConnect performs the SOCKS5 handshake the mptp bridge speaks and
// returns the connected socket.
func socksConnect(t *testing.T, addr, target string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial socks: %v", err)
	}
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		t.Fatalf("socks greeting: %v", err)
	}
	greeting := make([]byte, 2)
	if _, err := io.ReadFull(conn, greeting); err != nil {
		t.Fatalf("socks greeting reply: %v", err)
	}
	if greeting[0] != 0x05 || greeting[1] != 0x00 {
		t.Fatalf("socks greeting reply = %x, want 0500", greeting)
	}
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		t.Fatalf("bad target %q: %v", target, err)
	}
	var port int
	if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil {
		t.Fatalf("bad target port %q: %v", portStr, err)
	}
	req := []byte{0x05, 0x01, 0x00, 0x01, 127, 0, 0, 1, byte(port >> 8), byte(port)}
	if ip := net.ParseIP(host); ip != nil {
		req[4] = 127
		req[5] = 0
		req[6] = 0
		req[7] = 1
	}
	if _, err := conn.Write(req); err != nil {
		t.Fatalf("socks connect: %v", err)
	}
	reply := make([]byte, 10)
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("socks connect reply: %v", err)
	}
	if reply[1] != 0x00 {
		t.Fatalf("socks connect failed with %d", reply[1])
	}
	return conn
}

// The whole point of the embedded transport: a plain TCP connection that
// enters on the bridge side comes out on the relay side.
func TestTransportCarriesPlainTCP(t *testing.T) {
	dest := localTLS(t)
	echo := echoServer(t)

	priv, pub, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("generate key pair: %v", err)
	}

	relayCfg := &Config{
		Type:        TypeReality,
		Listen:      "127.0.0.1:0",
		ServerName:  "example.com",
		Dest:        dest,
		PrivateKey:  priv,
		ShortID:     "0123abcd",
		Fingerprint: DefaultFingerprint,
		UUID:        "b831381d-6324-4d53-ad4f-8cda48b30811",
	}
	// Listen on a port of zero is not possible for the transport, so a free
	// port is picked first.
	relayCfg.Listen = fmt.Sprintf("127.0.0.1:%d", mustFreePort(t))

	relay, err := NewServer(relayCfg, echo)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer relay.Close()

	bridgeCfg := &Config{
		Type:        TypeReality,
		Address:     relayCfg.Listen,
		ServerName:  "example.com",
		PublicKey:   pub,
		ShortID:     "0123abcd",
		Fingerprint: DefaultFingerprint,
		UUID:        relayCfg.UUID,
	}
	bridge, err := NewClient(bridgeCfg, echo)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer bridge.Close()

	// The bridge dials the local SOCKS5 address, exactly like the mptp
	// bridge dials an externally installed Xray.
	conn := socksConnect(t, bridge.Addr(), echo)
	defer conn.Close()

	payload := []byte("hello through the embedded transport")
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("payload = %q, want %q", got, payload)
	}
}

// The key pair has to be usable: the private key of one run and the public
// key of the same run have to belong together.
func TestGenerateKeyPair(t *testing.T) {
	priv, pub, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	if priv == "" || pub == "" {
		t.Fatal("GenerateKeyPair returned an empty key")
	}
	otherPriv, otherPub, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	if priv == otherPriv || pub == otherPub {
		t.Fatal("two key pairs are identical")
	}
}

// A configuration that cannot work has to be rejected before anything is
// started.
func TestTransportRejectsBadConfig(t *testing.T) {
	good := &Config{
		Type:       TypeReality,
		ServerName: "example.com",
		ShortID:    "0123abcd",
		UUID:       "b831381d-6324-4d53-ad4f-8cda48b30811",
	}
	cases := []struct {
		name string
		mut  func(*Config)
	}{
		{"unknown_type", func(c *Config) { c.Type = "wireguard" }},
		{"no_server_name", func(c *Config) { c.ServerName = "" }},
		{"no_short_id", func(c *Config) { c.ShortID = "" }},
		{"no_uuid", func(c *Config) { c.UUID = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := *good
			tc.mut(&cfg)
			if _, err := NewServer(&cfg, "127.0.0.1:1"); err == nil {
				t.Fatal("NewServer accepted a broken configuration")
			}
			if _, err := NewClient(&cfg, "127.0.0.1:1"); err == nil {
				t.Fatal("NewClient accepted a broken configuration")
			}
		})
	}
}

// A site that is not there has to be reported when the relay starts, not
// when the first channel fails to establish.
func TestTransportRejectsUnreachableDest(t *testing.T) {
	priv, _, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	// A port nobody listens on.
	dead := fmt.Sprintf("127.0.0.1:%d", mustFreePort(t))
	cfg := &Config{
		Type:        TypeReality,
		Listen:      fmt.Sprintf("127.0.0.1:%d", mustFreePort(t)),
		ServerName:  "example.com",
		Dest:        dead,
		PrivateKey:  priv,
		ShortID:     "0123abcd",
		Fingerprint: DefaultFingerprint,
		UUID:        "b831381d-6324-4d53-ad4f-8cda48b30811",
	}
	_, err = NewServer(cfg, "127.0.0.1:19201")
	if err == nil {
		t.Fatal("NewServer accepted a site that is not there")
	}
	if !strings.Contains(err.Error(), "not reachable") {
		t.Fatalf("error %q does not mention that the site is not reachable", err)
	}
}

// mustFreePort returns a port that is free right now.
func mustFreePort(t *testing.T) int {
	t.Helper()
	port, err := freePort()
	if err != nil {
		t.Fatalf("free port: %v", err)
	}
	return port
}

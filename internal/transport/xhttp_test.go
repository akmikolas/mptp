package transport

import (
	"fmt"
	"io"
	"testing"
)

// The "xhttp" transport has to carry a plain TCP connection just like the
// other ones: the bridge dials the local SOCKS5 address, the relay hands the
// connection to its channel listener.
//
// The relay serves the XHTTP endpoint with a certificate here, so the test
// also covers the case where the relay terminates the TLS itself. The bridge
// pins the certificate, because the test certificate is not signed by a
// public CA.
func TestXHTTPTransportCarriesPlainTCP(t *testing.T) {
	certFile, keyFile, certHash := writeSelfSignedCert(t)
	echo := echoServer(t)

	relay, err := NewServer(&Config{
		Type:            TypeXHTTP,
		Listen:          fmt.Sprintf("127.0.0.1:%d", mustFreePort(t)),
		ServerName:      "test.example.com",
		Path:            "/tunnel",
		CertificateFile: certFile,
		KeyFile:         keyFile,
		UUID:            "33333333-3333-4333-8333-333333333333",
	}, echo)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(func() { _ = relay.Close() })

	bridge, err := NewClient(&Config{
		Type:                 TypeXHTTP,
		Address:              relay.Addr(),
		ServerName:           "test.example.com",
		Path:                 "/tunnel",
		PinnedPeerCertSha256: certHash,
		UUID:                 "33333333-3333-4333-8333-333333333333",
	}, echo)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	t.Cleanup(func() { _ = bridge.Close() })

	conn := socksConnect(t, bridge.Addr(), echo)
	defer conn.Close()

	payload := []byte("mptp xhttp transport payload")
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("payload = %q, want %q", got, payload)
	}
}

// The "xhttp" transport needs a path: it is what tells the tunnel apart
// from the rest of the site.
func TestXHTTPTransportRequiresPath(t *testing.T) {
	if _, err := NewServer(&Config{
		Type:       TypeXHTTP,
		Listen:     fmt.Sprintf("127.0.0.1:%d", mustFreePort(t)),
		ServerName: "test.example.com",
		UUID:       "33333333-3333-4333-8333-333333333333",
	}, "127.0.0.1:1"); err == nil {
		t.Fatal("server without path: want an error")
	}
	if _, err := NewClient(&Config{
		Type:       TypeXHTTP,
		Address:    "127.0.0.1:1",
		ServerName: "test.example.com",
		UUID:       "33333333-3333-4333-8333-333333333333",
	}, "127.0.0.1:1"); err == nil {
		t.Fatal("client without path: want an error")
	}
}

// The mode is optional, but a name Xray does not know has to be refused at
// startup rather than turning every channel into a handshake that never
// finishes.
func TestXHTTPTransportRejectsUnknownMode(t *testing.T) {
	if _, err := NewServer(&Config{
		Type:       TypeXHTTP,
		Listen:     fmt.Sprintf("127.0.0.1:%d", mustFreePort(t)),
		ServerName: "test.example.com",
		Path:       "/tunnel",
		XHTTPMode:  "stream-down",
		UUID:       "33333333-3333-4333-8333-333333333333",
	}, "127.0.0.1:1"); err == nil {
		t.Fatal("server with unknown mode: want an error")
	}
	if _, err := NewClient(&Config{
		Type:       TypeXHTTP,
		Address:    "127.0.0.1:1",
		ServerName: "test.example.com",
		Path:       "/tunnel",
		XHTTPMode:  "stream-down",
		UUID:       "33333333-3333-4333-8333-333333333333",
	}, "127.0.0.1:1"); err == nil {
		t.Fatal("client with unknown mode: want an error")
	}
}

// The "stream-up" mode carries the uplink in the body of one POST and the
// downlink in a separate GET. It has to work the same way as the default
// mode, or the choice of mode would be a choice between working and not.
func TestXHTTPTransportStreamUpMode(t *testing.T) {
	certFile, keyFile, certHash := writeSelfSignedCert(t)
	echo := echoServer(t)

	relay, err := NewServer(&Config{
		Type:            TypeXHTTP,
		Listen:          fmt.Sprintf("127.0.0.1:%d", mustFreePort(t)),
		ServerName:      "test.example.com",
		Path:            "/tunnel",
		XHTTPMode:       "stream-up",
		CertificateFile: certFile,
		KeyFile:         keyFile,
		UUID:            "44444444-4444-4444-8444-444444444444",
	}, echo)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(func() { _ = relay.Close() })

	bridge, err := NewClient(&Config{
		Type:                 TypeXHTTP,
		Address:              relay.Addr(),
		ServerName:           "test.example.com",
		Path:                 "/tunnel",
		XHTTPMode:            "stream-up",
		PinnedPeerCertSha256: certHash,
		UUID:                 "44444444-4444-4444-8444-444444444444",
	}, echo)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	t.Cleanup(func() { _ = bridge.Close() })

	conn := socksConnect(t, bridge.Addr(), echo)
	defer conn.Close()

	payload := []byte("mptp xhttp stream-up payload")
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("payload = %q, want %q", got, payload)
	}
}

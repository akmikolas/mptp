package transport

import (
	"fmt"
	"io"
	"testing"
)

// The "ws" transport has to carry a plain TCP connection just like the
// other two: the bridge dials the local SOCKS5 address, the relay hands the
// connection to its channel listener.
//
// The relay serves the WebSocket with a certificate here, so the test also
// covers the case where the relay terminates the TLS itself. The bridge
// pins the certificate, because the test certificate is not signed by a
// public CA.
func TestWSTransportCarriesPlainTCP(t *testing.T) {
	certFile, keyFile, certHash := writeSelfSignedCert(t)
	echo := echoServer(t)

	relay, err := NewServer(&Config{
		Type:            TypeWS,
		Listen:          fmt.Sprintf("127.0.0.1:%d", mustFreePort(t)),
		ServerName:      "test.example.com",
		Path:            "/tunnel",
		CertificateFile: certFile,
		KeyFile:         keyFile,
		UUID:            "22222222-2222-4222-8222-222222222222",
	}, echo)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(func() { _ = relay.Close() })

	bridge, err := NewClient(&Config{
		Type:                 TypeWS,
		Address:              relay.Addr(),
		ServerName:           "test.example.com",
		Path:                 "/tunnel",
		PinnedPeerCertSha256: certHash,
		UUID:                 "22222222-2222-4222-8222-222222222222",
	}, echo)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	t.Cleanup(func() { _ = bridge.Close() })

	conn := socksConnect(t, bridge.Addr(), echo)
	defer conn.Close()

	payload := []byte("mptp websocket transport payload")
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

// The "ws" transport needs a path: it is what tells the tunnel apart from
// the rest of the site.
func TestWSTransportRequiresPath(t *testing.T) {
	if _, err := NewServer(&Config{
		Type:       TypeWS,
		Listen:     fmt.Sprintf("127.0.0.1:%d", mustFreePort(t)),
		ServerName: "test.example.com",
		UUID:       "22222222-2222-4222-8222-222222222222",
	}, "127.0.0.1:1"); err == nil {
		t.Fatal("server without path: want an error")
	}
	if _, err := NewClient(&Config{
		Type:       TypeWS,
		Address:    "127.0.0.1:1",
		ServerName: "test.example.com",
		UUID:       "22222222-2222-4222-8222-222222222222",
	}, "127.0.0.1:1"); err == nil {
		t.Fatal("client without path: want an error")
	}
}

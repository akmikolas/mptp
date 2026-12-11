package transport

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeSelfSignedCert writes a certificate and its key to a directory and
// returns their paths together with the SHA-256 of the certificate.
//
// The "tls" transport serves a certificate of the operator's own domain, so
// the test needs real files on disk: the transport hands the paths to the
// Xray core, which reads them itself.
func writeSelfSignedCert(t *testing.T) (certFile, keyFile, certHash string) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "test.example.com"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		DNSNames:              []string{"test.example.com"},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	sum := sha256.Sum256(der)
	certHash = hex.EncodeToString(sum[:])

	dir := t.TempDir()
	certFile = filepath.Join(dir, "cert.pem")
	keyFile = filepath.Join(dir, "key.pem")

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		t.Fatalf("write certificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return certFile, keyFile, certHash
}

// The "tls" transport has to carry a plain TCP connection just like the
// REALITY one does: the bridge dials the local SOCKS5 address, the relay
// hands the connection to its channel listener.
func TestTLSTransportCarriesPlainTCP(t *testing.T) {
	certFile, keyFile, certHash := writeSelfSignedCert(t)
	echo := echoServer(t)

	relay, err := NewServer(&Config{
		Type:            TypeTLS,
		Listen:          fmt.Sprintf("127.0.0.1:%d", mustFreePort(t)),
		ServerName:      "test.example.com",
		CertificateFile: certFile,
		KeyFile:         keyFile,
		UUID:            "11111111-1111-4111-8111-111111111111",
	}, echo)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(func() { _ = relay.Close() })

	bridge, err := NewClient(&Config{
		Type:                 TypeTLS,
		Address:              relay.Addr(),
		ServerName:           "test.example.com",
		PinnedPeerCertSha256: certHash,
		UUID:                 "11111111-1111-4111-8111-111111111111",
	}, echo)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	t.Cleanup(func() { _ = bridge.Close() })

	conn := socksConnect(t, bridge.Addr(), echo)
	defer conn.Close()

	payload := []byte("mptp tls transport payload")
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

// The "tls" transport needs a certificate to serve and a name to serve it
// under. A config without them has to be rejected, not silently accepted.
func TestTLSTransportRejectsMissingCertificate(t *testing.T) {
	if _, err := NewServer(&Config{
		Type:       TypeTLS,
		Listen:     fmt.Sprintf("127.0.0.1:%d", mustFreePort(t)),
		ServerName: "test.example.com",
		UUID:       "11111111-1111-4111-8111-111111111111",
	}, "127.0.0.1:1"); err == nil {
		t.Fatal("server without certificate file: want an error")
	}
	if _, err := NewClient(&Config{
		Type:       TypeTLS,
		Address:    "127.0.0.1:1",
		ServerName: "",
		UUID:       "11111111-1111-4111-8111-111111111111",
	}, "127.0.0.1:1"); err == nil {
		t.Fatal("client without server name: want an error")
	}
}

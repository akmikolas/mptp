package config

import "testing"

// The "tls" transport needs a certificate to serve. A config without one
// has to be rejected at load time: the relay would otherwise start and
// every channel would fail with a handshake error.
func TestTLSTransportRequiresCertificate(t *testing.T) {
	base := Transport{
		Type:       "tls",
		Listen:     "127.0.0.1:7003",
		ServerName: "mptp.example.com",
	}

	noCert := base
	if err := validateServerTransport(noCert); err == nil {
		t.Fatal("server transport without certificate_file: want an error")
	}

	noKey := base
	noKey.CertificateFile = "/etc/letsencrypt/live/example/fullchain.pem"
	if err := validateServerTransport(noKey); err == nil {
		t.Fatal("server transport without key_file: want an error")
	}

	full := base
	full.CertificateFile = "/etc/letsencrypt/live/example/fullchain.pem"
	full.KeyFile = "/etc/letsencrypt/live/example/privkey.pem"
	if err := validateServerTransport(full); err != nil {
		t.Fatalf("server transport with certificate: %v", err)
	}
}

// The bridge side of the "tls" transport only needs the name to expect the
// certificate under: the chain itself is verified against the system roots.
func TestTLSTransportClientNeedsNoKeyPair(t *testing.T) {
	cfg := Transport{
		Type:       "tls",
		ServerName: "mptp.example.com",
	}
	if err := validateClientTransport(cfg); err != nil {
		t.Fatalf("client transport without key pair: %v", err)
	}

	noName := Transport{Type: "tls"}
	if err := validateClientTransport(noName); err == nil {
		t.Fatal("client transport without server_name: want an error")
	}
}

// The REALITY transport keeps its own requirements: a borrowed site, a key
// pair and a short id.
func TestRealityTransportStillNeedsItsOwnFields(t *testing.T) {
	cfg := Transport{
		Type:       "reality",
		Listen:     "0.0.0.0:443",
		ServerName: "www.bing.com",
		Dest:       "www.bing.com:443",
	}
	if err := validateServerTransport(cfg); err == nil {
		t.Fatal("reality transport without key pair: want an error")
	}
}

// An unknown transport type must be rejected instead of falling back to
// something else: the fallback would look like a working setup while the
// traffic takes a path nobody asked for.
func TestUnknownTransportTypeIsRejected(t *testing.T) {
	if err := validateTransportType("server", "quic"); err == nil {
		t.Fatal("unknown transport type: want an error")
	}
	for _, typ := range []string{"reality", "tls"} {
		if err := validateTransportType("server", typ); err != nil {
			t.Fatalf("transport type %q: %v", typ, err)
		}
	}
}

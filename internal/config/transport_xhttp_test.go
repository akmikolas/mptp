package config

import "testing"

// The "xhttp" transport needs a path: it is what tells the tunnel apart
// from the rest of the site.
func TestXHTTPTransportRequiresPath(t *testing.T) {
	cfg := Transport{
		Type:       transportTypeXHTTP,
		Listen:     "127.0.0.1:7003",
		ServerName: "mptp.example.com",
	}
	if err := validateServerTransport(cfg); err == nil {
		t.Fatal("server transport without path: want an error")
	}

	cfg = Transport{
		Type:       transportTypeXHTTP,
		ServerName: "mptp.example.com",
	}
	if err := validateClientTransport(cfg); err == nil {
		t.Fatal("client transport without path: want an error")
	}
}

// The certificate and its key belong together: one without the other is a
// configuration mistake, not a setup.
func TestXHTTPTransportNeedsCertificateAndKeyTogether(t *testing.T) {
	cfg := Transport{
		Type:            transportTypeXHTTP,
		Listen:          "127.0.0.1:7003",
		ServerName:      "mptp.example.com",
		Path:            "/mptp-tunnel",
		CertificateFile: "/tmp/cert.pem",
	}
	if err := validateServerTransport(cfg); err == nil {
		t.Fatal("certificate without key: want an error")
	}

	cfg.KeyFile = "/tmp/key.pem"
	if err := validateServerTransport(cfg); err != nil {
		t.Fatalf("certificate and key together: %v", err)
	}
}

// The mode is optional, but a name Xray does not know has to be refused at
// load time.
func TestXHTTPTransportModeIsChecked(t *testing.T) {
	for _, mode := range []string{"", "packet-up", "stream-up", "stream-one"} {
		cfg := Transport{
			Type:       transportTypeXHTTP,
			Listen:     "127.0.0.1:7003",
			ServerName: "mptp.example.com",
			Path:       "/mptp-tunnel",
			XHTTPMode:  mode,
		}
		if err := validateServerTransport(cfg); err != nil {
			t.Fatalf("server mode %q: %v", mode, err)
		}
		if err := validateClientTransport(cfg); err != nil {
			t.Fatalf("client mode %q: %v", mode, err)
		}
	}

	cfg := Transport{
		Type:       transportTypeXHTTP,
		Listen:     "127.0.0.1:7003",
		ServerName: "mptp.example.com",
		Path:       "/mptp-tunnel",
		XHTTPMode:  "stream-down",
	}
	if err := validateServerTransport(cfg); err == nil {
		t.Fatal("unknown mode: want an error")
	}
	if err := validateClientTransport(cfg); err == nil {
		t.Fatal("unknown mode: want an error")
	}
}

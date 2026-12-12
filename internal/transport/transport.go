// Package transport embeds the Xray core so that mptp can offer the same
// deployment shape as frp: one binary plus one config file per side.
//
// The transport carries the channels between the relay and the bridge. It is
// a REALITY tunnel, so the traffic looks like ordinary HTTPS to a CDN and
// survives the DPI that the home ISP applies to recognisable encrypted long
// connections.
//
// Without the embedded transport the operator has to run a second program
// (Xray) on both sides and keep a second configuration file in sync with
// mptp's. That is exactly the split this package removes.
//
// How the two sides are wired:
//
//	relay:   REALITY inbound  ->  freedom (redirect)  ->  mptp channel listener
//	bridge:  SOCKS5 inbound   ->  REALITY outbound     ->  relay
//
// The bridge side keeps speaking SOCKS5 to itself, so the mptp bridge code
// does not change at all: it dials the local SOCKS5 address the embedded
// transport hands out, exactly as it used to dial the address of an
// externally installed Xray.
//
// The relay side hands every accepted connection to the mptp channel
// listener. The "redirect" of the freedom outbound is what makes that work:
// the address the bridge asks for inside the tunnel is replaced by the
// channel listener, so the bridge cannot reach anything else.
//
// REALITY needs a real HTTPS site to borrow the TLS handshake from. That
// site is the "dest" of the relay and it has to speak TLS 1.3 with an
// X25519 family key share; not every site qualifies, which is a property of
// REALITY itself and not of this package.
package transport

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	goreality "github.com/xtls/reality"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf/serial"

	// The handlers and the application plumbing have to be linked in: Xray
	// finds them through registrations that happen in the init functions of
	// these packages.
	_ "github.com/xtls/xray-core/app/dispatcher"
	_ "github.com/xtls/xray-core/app/policy"
	_ "github.com/xtls/xray-core/app/proxyman/inbound"
	_ "github.com/xtls/xray-core/app/proxyman/outbound"
)

// TypeReality borrows the TLS handshake of a real site.
//
// The certificate the client sees is signed by the REALITY auth key and
// cannot be verified against a public CA. A home ISP that validates the
// chain treats such a connection as unrecognisable and throttles it hard,
// which is why TypeTLS exists.
const TypeReality = "reality"

// TypeWS runs the channel over a WebSocket.
//
// The web server in front of the relay terminates the TLS and forwards the
// WebSocket, so the traffic is an ordinary visit to the operator's own site:
// the certificate verifies, and the path is what tells the tunnel apart
// from the rest of the site.
const TypeWS = "ws"

// TypeTLS serves a certificate of the operator's own domain.
//
// The chain verifies, so the connection looks like an ordinary visit to
// that domain and keeps the bandwidth the ISP allows.
const TypeTLS = "tls"

// TypeXHTTP runs the channel over XHTTP, the successor of the WebSocket
// transport.
//
// The traffic is a series of ordinary HTTP requests rather than one
// connection that stays open for hours, which is what makes it harder for
// a middlebox to recognise. The web server in front of the relay
// terminates the TLS and forwards the requests, so the tunnel looks like
// ordinary browsing of the operator's own site.
const TypeXHTTP = "xhttp"

const (
	// detectionTimeout is how long the relay waits for the REALITY server
	// to learn the handshake shape of the site it borrows from.
	detectionTimeout = 15 * time.Second

	// destTimeout is how long the preflight check of the site waits.
	destTimeout = 10 * time.Second
)

// DefaultFingerprint is the TLS fingerprint the bridge impersonates when the
// configuration does not say otherwise. It is the one a current Chrome
// sends, so the traffic looks like a browser.
const DefaultFingerprint = "chrome"

// logLevel is how much the embedded Xray says. The default is quiet, but
// the level can be raised with MPTP_XRAY_LOGLEVEL to see what the
// transport is doing.
var logLevel = "warning"

func init() {
	if v := os.Getenv("MPTP_XRAY_LOGLEVEL"); v != "" {
		logLevel = v
	}
}

// Config describes a REALITY transport.
type Config struct {
	// Type selects the transport. Only TypeReality exists today.
	Type string

	// Listen is the public address the relay's transport listens on.
	Listen string

	// Address is the public address of the relay, the transport dials it.
	Address string

	// ServerName is the SNI both sides use. It has to be one of the
	// relay's serverNames.
	ServerName string

	// Dest is the site the relay borrows the TLS handshake from.
	Dest string

	// PrivateKey is the relay's REALITY private key.
	PrivateKey string

	// PublicKey is the relay's REALITY public key.
	PublicKey string

	// ShortID is the REALITY short id. Both sides use the same one.
	ShortID string

	// Fingerprint is the TLS fingerprint the bridge impersonates.
	Fingerprint string

	// UUID is the VLESS user id. Both ends have to use the same one.
	UUID string

	// CertificateFile is the certificate chain the relay serves for the
	// TypeTLS transport.
	CertificateFile string

	// KeyFile is the private key that belongs to CertificateFile.
	KeyFile string

	// Path is the HTTP path the WebSocket is opened on.
	Path string

	// XHTTPMode is the mode the TypeXHTTP transport runs in. An empty
	// mode leaves the choice to Xray.
	XHTTPMode string

	// XHTTPMaxPostBytes is the largest amount of data the TypeXHTTP
	// transport puts in one HTTP request. Zero leaves Xray's own value
	// (one megabyte) in place.
	XHTTPMaxPostBytes int

	// XHTTPMinPostIntervalMS is the shortest time between two HTTP
	// requests of the TypeXHTTP transport. A negative value leaves
	// Xray's own behaviour in place.
	XHTTPMinPostIntervalMS *int

	// PinnedPeerCertSha256 pins the relay's certificate by the SHA-256 of
	// its DER bytes. It is empty when the chain has to verify against the
	// system roots.
	PinnedPeerCertSha256 string
}

// Transport is a running embedded transport.
type Transport struct {
	instance *core.Instance

	// socksAddr is the local SOCKS5 address of the bridge side. It is the
	// address the mptp bridge dials to reach the relay.
	socksAddr string

	// listen is the public address of the relay side.
	listen string
}

// Addr returns the address the bridge dials to reach the relay through the
// transport. On the relay side it is the public address the transport
// listens on.
func (t *Transport) Addr() string {
	if t.socksAddr != "" {
		return t.socksAddr
	}
	return t.listen
}

// Close shuts the transport down.
func (t *Transport) Close() error {
	if t == nil || t.instance == nil {
		return nil
	}
	// Closing the instance closes its listeners, so the public port of the
	// relay is released as well.
	if err := t.instance.Close(); err != nil {
		return fmt.Errorf("transport: close: %w", err)
	}
	t.instance = nil
	return nil
}

// NewServer starts the relay side of the transport.
//
// Every connection the transport accepts is handed to channelTarget, which
// is the address of the mptp channel listener. The address the bridge asks
// for inside the tunnel is ignored on purpose: the relay must not be able
// to be used to reach anything but its own channel listener.
func NewServer(cfg *Config, channelTarget string) (*Transport, error) {
	if err := checkCommon(cfg); err != nil {
		return nil, err
	}
	if cfg.Listen == "" {
		return nil, fmt.Errorf("transport: listen address must not be empty")
	}
	if cfg.Type == TypeTLS {
		if cfg.CertificateFile == "" {
			return nil, fmt.Errorf("transport: certificate file must not be empty")
		}
		if cfg.KeyFile == "" {
			return nil, fmt.Errorf("transport: key file must not be empty")
		}
	} else if cfg.Type == TypeWS {
		if cfg.Path == "" {
			return nil, fmt.Errorf("transport: path must not be empty")
		}
	} else if cfg.Type == TypeXHTTP {
		if cfg.Path == "" {
			return nil, fmt.Errorf("transport: path must not be empty")
		}
		if (cfg.CertificateFile == "") != (cfg.KeyFile == "") {
			return nil, fmt.Errorf("transport: certificate file and key file must be set together")
		}
	} else {
		if cfg.Dest == "" {
			return nil, fmt.Errorf("transport: dest must not be empty")
		}
		if cfg.PrivateKey == "" {
			return nil, fmt.Errorf("transport: private key must not be empty")
		}
	}
	if _, _, err := net.SplitHostPort(channelTarget); err != nil {
		return nil, fmt.Errorf("transport: bad channel target %q: %w", channelTarget, err)
	}

	host, port, err := splitHostPort(cfg.Listen)
	if err != nil {
		return nil, fmt.Errorf("transport: bad listen address %q: %w", cfg.Listen, err)
	}

	// Check the site before starting anything. REALITY forwards the
	// client's ClientHello to the site and splices the answer into its own
	// handshake, so a site that is not there or does not speak TLS breaks
	// every channel. Without this check the relay would start happily and
	// the failure would only show up as a handshake that never finishes.
	//
	// The "tls" transport serves a certificate of its own and borrows
	// nothing, so there is no site to check.
	if cfg.Type == TypeReality {
		if err := checkDest(cfg.Dest, cfg.ServerName, destTimeout); err != nil {
			return nil, err
		}
	}

	doc := map[string]any{
		// The access log would print one line per accepted connection and
		// drown the log of the process that embeds it. The errors still go
		// to stderr, where they belong.
		"log": map[string]any{"loglevel": logLevel, "access": "none"},
		"inbounds": []any{map[string]any{
			"tag":      "transport-in",
			"listen":   host,
			"port":     port,
			"protocol": "vless",
			"settings": map[string]any{
				"clients":    []any{map[string]any{"id": cfg.UUID}},
				"decryption": "none",
			},
			"streamSettings": serverStreamSettings(cfg),
		}},
		"outbounds": []any{map[string]any{
			"tag":      "direct",
			"protocol": "freedom",
			"settings": map[string]any{"redirect": dialable(channelTarget)},
		}},
	}

	instance, err := start(doc)
	if err != nil {
		return nil, fmt.Errorf("transport: start relay transport: %w", err)
	}
	// The relay side of REALITY borrows the TLS handshake of a real site
	// and has to learn its shape before it can serve a connection. That
	// learning happens in the background, and a connection that arrives
	// before it is done waits for it in five second steps. Waiting here
	// moves that cost to the startup of the relay instead of the first
	// channel that wants to use it.
	if cfg.Type == TypeReality {
		if err := waitForDetection(cfg.Dest, cfg.ServerName, detectionTimeout); err != nil {
			_ = instance.Close()
			return nil, fmt.Errorf("transport: %w", err)
		}
	}
	return &Transport{instance: instance, listen: cfg.Listen}, nil
}

// NewClient starts the bridge side of the transport.
//
// The transport runs a SOCKS5 listener on the loopback interface; its
// address is what the mptp bridge has to dial to reach the relay. Every
// connection it accepts is tunnelled to tunnelTarget inside the relay.
func NewClient(cfg *Config, tunnelTarget string) (*Transport, error) {
	if err := checkCommon(cfg); err != nil {
		return nil, err
	}
	if cfg.Address == "" {
		return nil, fmt.Errorf("transport: relay address must not be empty")
	}
	if cfg.Type == TypeReality && cfg.PublicKey == "" {
		return nil, fmt.Errorf("transport: public key must not be empty")
	}
	if _, _, err := net.SplitHostPort(tunnelTarget); err != nil {
		return nil, fmt.Errorf("transport: bad tunnel target %q: %w", tunnelTarget, err)
	}

	host, port, err := splitHostPort(cfg.Address)
	if err != nil {
		return nil, fmt.Errorf("transport: bad relay address %q: %w", cfg.Address, err)
	}

	// The SOCKS5 listener lives on an ephemeral loopback port: nothing
	// outside the process can reach it, and the bridge is the only user.
	socksPort, err := freePort()
	if err != nil {
		return nil, fmt.Errorf("transport: pick socks port: %w", err)
	}

	doc := map[string]any{
		// The access log would print one line per accepted connection and
		// drown the log of the process that embeds it. The errors still go
		// to stderr, where they belong.
		"log": map[string]any{"loglevel": logLevel, "access": "none"},
		"inbounds": []any{map[string]any{
			"tag":      "socks-in",
			"listen":   "127.0.0.1",
			"port":     socksPort,
			"protocol": "socks",
			"settings": map[string]any{"udp": false, "auth": "noauth"},
		}},
		"outbounds": []any{map[string]any{
			"tag":      "reality-out",
			"protocol": "vless",
			"settings": map[string]any{
				"vnext": []any{map[string]any{
					"address": host,
					"port":    port,
					"users":   []any{map[string]any{"id": cfg.UUID, "encryption": "none"}},
				}},
			},
			"streamSettings": clientStreamSettings(cfg),
		}},
	}

	instance, err := start(doc)
	if err != nil {
		return nil, fmt.Errorf("transport: start bridge transport: %w", err)
	}
	return &Transport{
		instance:  instance,
		socksAddr: net.JoinHostPort("127.0.0.1", strconv.Itoa(socksPort)),
	}, nil
}

// checkCommon validates the settings both sides need.
func checkCommon(cfg *Config) error {
	if cfg.Type != TypeReality && cfg.Type != TypeTLS && cfg.Type != TypeWS && cfg.Type != TypeXHTTP {
		return fmt.Errorf("transport: unsupported type %q", cfg.Type)
	}
	if cfg.ServerName == "" {
		return fmt.Errorf("transport: server name must not be empty")
	}
	if cfg.UUID == "" {
		return fmt.Errorf("transport: uuid must not be empty")
	}
	// The short id and the REALITY key pair only exist for REALITY.
	if cfg.Type == TypeReality {
		if cfg.ShortID == "" {
			return fmt.Errorf("transport: short id must not be empty")
		}
	}
	if cfg.Type == TypeWS && cfg.Path == "" {
		return fmt.Errorf("transport: path must not be empty")
	}
	if cfg.Type == TypeXHTTP {
		if cfg.Path == "" {
			return fmt.Errorf("transport: path must not be empty")
		}
		switch cfg.XHTTPMode {
		case "", "packet-up", "stream-up", "stream-one":
		default:
			return fmt.Errorf("transport: unsupported xhttp mode %q", cfg.XHTTPMode)
		}
	}
	return nil
}

// serverStreamSettings builds the stream settings of the relay's inbound.
func serverStreamSettings(cfg *Config) map[string]any {
	if cfg.Type == TypeWS {
		// The web server in front of the relay usually terminates the TLS,
		// and the relay only speaks plain WebSocket on the loopback
		// interface. When the operator prefers to terminate the TLS
		// here, the certificate is given and the relay serves it.
		settings := map[string]any{
			"network":  "ws",
			"security": "none",
			"wsSettings": map[string]any{
				"path": cfg.Path,
			},
		}
		if cfg.CertificateFile != "" && cfg.KeyFile != "" {
			settings["security"] = "tls"
			settings["tlsSettings"] = map[string]any{
				"certificates": []any{map[string]any{
					"certificateFile": cfg.CertificateFile,
					"keyFile":         cfg.KeyFile,
					"oneTimeLoading":  true,
				}},
				"alpn":       []string{"h2", "http/1.1"},
				"minVersion": "1.2",
			}
		}
		return settings
	}
	if cfg.Type == TypeXHTTP {
		// The relay answers plain HTTP requests when it sits behind a
		// web server that owns the certificate. Xray's HTTP server
		// speaks both HTTP/1.1 and cleartext HTTP/2, so the web server
		// in front can talk either way.
		settings := map[string]any{
			"network":  "xhttp",
			"security": "none",
			"xhttpSettings": map[string]any{
				"path": cfg.Path,
			},
		}
		if cfg.XHTTPMode != "" {
			settings["xhttpSettings"].(map[string]any)["mode"] = cfg.XHTTPMode
		}
		if cfg.CertificateFile != "" && cfg.KeyFile != "" {
			settings["security"] = "tls"
			settings["tlsSettings"] = map[string]any{
				"certificates": []any{map[string]any{
					"certificateFile": cfg.CertificateFile,
					"keyFile":         cfg.KeyFile,
					"oneTimeLoading":  true,
				}},
				"alpn":       []string{"h2", "http/1.1"},
				"minVersion": "1.2",
			}
		}
		return settings
	}
	if cfg.Type == TypeTLS {
		return map[string]any{
			"network":  "tcp",
			"security": "tls",
			"tlsSettings": map[string]any{
				"certificates": []any{map[string]any{
					"certificateFile": cfg.CertificateFile,
					"keyFile":         cfg.KeyFile,
					// The certificate is read once at startup. Xray's
					// hot reload ticker rewrites the certificate while a
					// handshake reads it, which is a data race in the
					// core; a renewed certificate needs a restart of the
					// relay instead.
					"oneTimeLoading": true,
				}},
				"alpn":       []string{"h2", "http/1.1"},
				"minVersion": "1.2",
			},
		}
	}
	return map[string]any{
		"network":  "tcp",
		"security": "reality",
		"realitySettings": map[string]any{
			"show":        false,
			"dest":        cfg.Dest,
			"xver":        0,
			"serverNames": []string{cfg.ServerName},
			"privateKey":  cfg.PrivateKey,
			"shortIds":    []string{cfg.ShortID},
		},
	}
}

// clientStreamSettings builds the stream settings of the bridge's outbound.
func clientStreamSettings(cfg *Config) map[string]any {
	if cfg.Type == TypeWS {
		// The client talks TLS to the web server, with the certificate
		// of the domain the web server serves.
		//
		// A fingerprint and a pinned certificate cannot be used together
		// here: the WebSocket dialer verifies the hostname a second time,
		// on its own, when it impersonates a browser. That second check
		// goes to the system trust store and ignores the pin, so a
		// certificate that only the pin vouches for would be rejected.
		//
		// A certificate of a public CA needs neither of the two: the
		// hostname check alone vouches for it.
		tlsSettings := map[string]any{
			"serverName": cfg.ServerName,
			// A WebSocket upgrade is an HTTP/1.1 thing. Offering h2
			// as well makes the web server pick h2, and the upgrade
			// then never happens.
			"alpn":                 []string{"http/1.1"},
			"pinnedPeerCertSha256": cfg.PinnedPeerCertSha256,
		}
		if cfg.PinnedPeerCertSha256 == "" {
			tlsSettings["fingerprint"] = cfg.Fingerprint
		}
		return map[string]any{
			"network":      "ws",
			"security":     "tls",
			"tlsSettings":  tlsSettings,
			"socketConfig": noDelaySocket(),
			"wsSettings": map[string]any{
				"path": cfg.Path,
				// The Host header has to name the domain the web
				// server serves, so that it picks the right virtual
				// host.
				"host": cfg.ServerName,
			},
		}
	}
	if cfg.Type == TypeXHTTP {
		// The client talks TLS to the web server, with the certificate
		// of the domain the web server serves.
		//
		// The ALPN has to be exactly "h2": Xray picks the HTTP version
		// from it, and an "http/1.1" in the list would make it use
		// HTTP/1.1, which the XHTTP modes are not built around.
		//
		// A fingerprint and a pinned certificate cannot be used together
		// here, for the same reason as with the WebSocket: the dialer
		// verifies the hostname a second time, on its own, when it
		// impersonates a browser, and that second check goes to the
		// system trust store and ignores the pin.
		tlsSettings := map[string]any{
			"serverName": cfg.ServerName,
			"alpn":       []string{"h2"},
		}
		if cfg.PinnedPeerCertSha256 != "" {
			tlsSettings["pinnedPeerCertSha256"] = cfg.PinnedPeerCertSha256
		} else {
			tlsSettings["fingerprint"] = cfg.Fingerprint
		}
		settings := map[string]any{
			"network":      "xhttp",
			"security":     "tls",
			"tlsSettings":  tlsSettings,
			"socketConfig": noDelaySocket(),
			"xhttpSettings": map[string]any{
				"path": cfg.Path,
				// The Host header has to name the domain the web
				// server serves, so that it picks the right virtual
				// host.
				"host": cfg.ServerName,
			},
		}
		if cfg.XHTTPMode != "" {
			settings["xhttpSettings"].(map[string]any)["mode"] = cfg.XHTTPMode
		}
		// The two knobs below decide how the bandwidth is spent: bigger
		// requests mean fewer round trips, and a shorter interval means
		// the requests are not spread out.
		if cfg.XHTTPMaxPostBytes > 0 {
			settings["xhttpSettings"].(map[string]any)["scMaxEachPostBytes"] = cfg.XHTTPMaxPostBytes
		}
		if cfg.XHTTPMinPostIntervalMS != nil {
			settings["xhttpSettings"].(map[string]any)["scMinPostsIntervalMs"] = *cfg.XHTTPMinPostIntervalMS
		}
		return settings
	}
	if cfg.Type == TypeTLS {
		return map[string]any{
			"network":  "tcp",
			"security": "tls",
			"tlsSettings": map[string]any{
				"serverName":           cfg.ServerName,
				"pinnedPeerCertSha256": cfg.PinnedPeerCertSha256,
				"fingerprint":          cfg.Fingerprint,
				"alpn":                 []string{"h2", "http/1.1"},
			},
			"socketConfig": noDelaySocket(),
		}
	}
	return map[string]any{
		"network":  "tcp",
		"security": "reality",
		"realitySettings": map[string]any{
			"serverName":  cfg.ServerName,
			"fingerprint": cfg.Fingerprint,
			"publicKey":   cfg.PublicKey,
			"shortId":     cfg.ShortID,
			"spiderX":     "/",
		},
		"socketConfig": noDelaySocket(),
	}
}

// noDelaySocket returns the socket settings that turn Nagle's algorithm off.
//
// Nagle holds a small write back until the previous one is acknowledged. On
// a link with a round-trip time worth measuring, that turns every small
// message into a round trip of its own. The traffic mptp carries is small
// and frequent, so this is exactly the case where the delay hurts.
//
// Xray has no switch for it, but it does let the socket options be set by
// hand: level 6 is the TCP level, option 1 is TCP_NODELAY.
func noDelaySocket() map[string]any {
	return map[string]any{
		"customSockopt": []any{map[string]any{
			"system":  "linux",
			"network": "tcp",
			"level":   "6",
			"opt":     "1",
			"value":   "1",
			"type":    "int",
		}},
	}
}

// checkDest makes sure the site the relay borrows the handshake from is
// there and answers with TLS 1.3.
//
// REALITY forwards the client's ClientHello to the site and splices the
// answer into its own handshake, so a site that is unreachable or that does
// not speak TLS breaks every channel. The check turns that into a clear
// error at startup instead of a handshake that never finishes.
func checkDest(dest, serverName string, timeout time.Duration) error {
	conn, err := net.DialTimeout("tcp", dest, timeout)
	if err != nil {
		return fmt.Errorf("transport: the site %q is not reachable: %w", dest, err)
	}
	defer conn.Close()

	tlsConn := tls.Client(conn, &tls.Config{
		// The site is not ours, so its certificate is not verified here.
		// REALITY does not use the certificate either, it only borrows the
		// shape of the handshake.
		InsecureSkipVerify: true,
		ServerName:         serverName,
		MinVersion:         tls.VersionTLS13,
	})
	_ = tlsConn.SetDeadline(time.Now().Add(timeout))
	if err := tlsConn.Handshake(); err != nil {
		return fmt.Errorf("transport: the site %q does not answer with TLS 1.3: %w", dest, err)
	}
	return nil
}

// waitForDetection waits until the REALITY server has learned the handshake
// shape of the site it borrows from.
//
// The learning runs in the background when the listener is created. A
// connection that arrives before it is done is held back in five second
// steps, so the relay waits here at startup instead of making the first
// channel pay for it.
//
// The site is probed with the three ALPN variants a browser may use, so all
// three have to be known before a connection can pick one of them.
func waitForDetection(dest, serverName string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		ready := true
		for alpn := 0; alpn < 3; alpn++ {
			key := dest + " " + serverName + " " + strconv.Itoa(alpn)
			val, ok := goreality.GlobalPostHandshakeRecordsLens.Load(key)
			if !ok {
				ready = false
				break
			}
			// The entry starts as a boolean, which marks "the detection is
			// still running". It is replaced by the measured lengths once
			// the detection is done.
			if _, running := val.(bool); running {
				ready = false
				break
			}
		}
		if ready {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the site %q did not answer the handshake probe", dest)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// start builds an Xray instance from a configuration document.
func start(doc map[string]any) (*core.Instance, error) {
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("transport: encode config: %w", err)
	}
	cfg, err := serial.LoadJSONConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("transport: parse config: %w", err)
	}
	instance, err := core.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("transport: create instance: %w", err)
	}
	if err := instance.Start(); err != nil {
		return nil, fmt.Errorf("transport: start instance: %w", err)
	}
	return instance, nil
}

// GenerateKeyPair returns a REALITY key pair.
//
// The private key is what the relay keeps, the public key is what the
// bridge is told. Both are base64 RawURL encoded, the same way the xray
// command line tool prints them.
func GenerateKeyPair() (privateKey, publicKey string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("transport: read random: %w", err)
	}
	// Clamp the key the way the X25519 implementation expects, see
	// https://cr.yp.to/ecdh.html.
	b[0] &= 248
	b[31] &= 127
	b[31] |= 64

	key, err := ecdh.X25519().NewPrivateKey(b)
	if err != nil {
		return "", "", fmt.Errorf("transport: build key: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b),
		base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()), nil
}

// dialable turns a listen address into one that can be dialled.
//
// The channel listener of the relay is often configured to listen on every
// interface ("0.0.0.0:19201"), and the transport has to connect to it
// rather than to it.
func dialable(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	switch host {
	case "", "0.0.0.0", "::":
		return net.JoinHostPort("127.0.0.1", port)
	}
	return addr
}

// GenerateShortID returns a random REALITY short id.
//
// The short id has to be the same on both ends, so it cannot be derived
// from anything one side knows alone. It is generated once and copied into
// the two configurations.
func GenerateShortID() (string, error) {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("transport: read random: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// splitHostPort splits an address into its host and its numeric port.
func splitHostPort(addr string) (string, int, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", 0, fmt.Errorf("bad port %q: %w", portStr, err)
	}
	if port < 1 || port > 65535 {
		return "", 0, fmt.Errorf("port %d out of range", port)
	}
	return host, port, nil
}

// freePort returns a port that is free at the moment.
//
// The port is released before it is used, so there is a small window in
// which somebody else could take it. The window is short and the port is
// only reachable from the loopback interface.
func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

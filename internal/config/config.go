// Package config loads and validates mptp TOML configuration.
package config

import (
	"fmt"
	"os"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/akmikolas/mptp/internal/protocol"
)

// MaxStripeWidth is the largest number of channels one business connection
// may be spread over.
const MaxStripeWidth = 16

// Listener is a server-side entry point (nginx upstream points at it).
type Listener struct {
	Name   string `toml:"name"`
	Listen string `toml:"listen"`
}

// Proxy is a client-side declaration of a local service.
type Proxy struct {
	Name  string `toml:"name"`
	Local string `toml:"local"`
}

// Transport is the [transport] section of a config file.
//
// It describes the REALITY transport that carries the channels between the
// relay and the bridge.
type Transport struct {
	// Type selects the transport: "reality" or "tls".
	Type string `toml:"type"`

	// Listen is the public address the relay's transport listens on
	// (server side only).
	Listen string `toml:"listen"`

	// ServerName is the SNI both sides use.
	ServerName string `toml:"server_name"`

	// Dest is the site the relay borrows the certificate from
	// (server side only).
	Dest string `toml:"dest"`

	// PrivateKey is the relay's REALITY private key (server side only).
	PrivateKey string `toml:"private_key"`

	// PublicKey is the relay's REALITY public key (client side only).
	PublicKey string `toml:"public_key"`

	// ShortID is the REALITY short id, hex, even length, at most 16 chars.
	ShortID string `toml:"short_id"`

	// Fingerprint is the TLS fingerprint the bridge impersonates
	// (client side only).
	Fingerprint string `toml:"fingerprint"`

	// CertificateFile is the certificate the relay serves for the "tls"
	// transport (server side only). It has to be a certificate chain that
	// a client can verify against a public CA, otherwise the home ISP
	// treats the connection as unrecognisable and throttles it.
	CertificateFile string `toml:"certificate_file"`

	// KeyFile is the private key that belongs to CertificateFile
	// (server side only).
	KeyFile string `toml:"key_file"`

	// Path is the HTTP path the "ws" and "xhttp" transports use (client
	// side only).
	//
	// The relay usually sits behind a web server that terminates the TLS
	// and forwards the request to the relay, so the path is what tells
	// the two apart.
	Path string `toml:"path"`

	// XHTTPMode is the mode the "xhttp" transport runs in (client side
	// only). It is empty by default, which leaves the choice to Xray.
	//
	// The three modes differ in how the two directions travel:
	//
	// The three modes differ in how the two directions travel:
	//
	//   "packet-up"  the uplink is a series of POST requests, each
	//                 carrying a piece of the data, and the downlink is a
	//                 long lived GET whose response carries the data
	//                 back. Every request is a complete HTTP request,
	//                 which is what makes the traffic look like ordinary
	//                 browsing.
	//   "stream-up"  the uplink is one POST whose body is the data, and
	//                 the downlink is a long lived GET.
	//   "stream-one" one POST carries the whole uplink and its response
	//                 carries the whole downlink.
	//
	// Xray picks "packet-up" when the transport is plain TLS, and
	// "stream-one" when it is REALITY.
	XHTTPMode string `toml:"xhttp_mode"`

	// XHTTPMaxPostBytes is the largest amount of data the "xhttp"
	// transport puts in one HTTP request (client side only).
	//
	// Every request costs a round trip, so bigger requests mean fewer
	// round trips and more throughput. It is empty by default, which
	// leaves Xray's own value (one megabyte) in place.
	XHTTPMaxPostBytes int `toml:"xhttp_max_post_bytes"`

	// XHTTPMinPostIntervalMS is the shortest time between two HTTP
	// requests of the "xhttp" transport (client side only).
	//
	// It exists to keep the request rate low enough not to look like a
	// flood. A tunnel that needs the bandwidth pays for it in latency
	// per request, so a fast link wants this small.
	//
	// It is a pointer so that "not mentioned" and "explicitly zero" are
	// different: not mentioned leaves Xray's own value (thirty
	// milliseconds) in place, zero removes the limit altogether.
	XHTTPMinPostIntervalMS *int `toml:"xhttp_min_post_interval_ms"`

	// PinnedPeerCertSha256 pins the relay's certificate by the SHA-256 of
	// its DER bytes (client side only).
	//
	// It is the way to use a certificate that the public CAs do not
	// vouch for, without giving up the check altogether. Leaving it empty
	// makes the bridge verify the chain against the system roots, which
	// is what a relay with a Let's Encrypt certificate needs.
	PinnedPeerCertSha256 string `toml:"pinned_peer_cert_sha256"`

	// Target is the address the bridge asks for inside the tunnel
	// (client side only). The relay's transport redirects every connection
	// to its own channel listener, so this only matters when the relay
	// runs an external Xray instead of the embedded one.
	Target string `toml:"target"`
}

// Server is the HK-side configuration.
type Server struct {
	ChannelListen          string     `toml:"channel_listen"`
	Token                  string     `toml:"token"`
	PoolSize               int        `toml:"pool_size"`
	ProbeBytes             int        `toml:"probe_bytes"`
	ProbeTimeoutSeconds    int        `toml:"probe_timeout_seconds"`
	ProbeThresholdMbps     float64    `toml:"probe_threshold_mbps"`
	QueueTimeoutSeconds    int        `toml:"queue_timeout_seconds"`
	ReprobeIntervalSeconds int        `toml:"reprobe_interval_seconds"`
	QuickRejectMS          int        `toml:"quick_reject_ms"`
	MetricsListen          string     `toml:"metrics_listen"`
	Listeners              []Listener `toml:"listeners"`

	// Transport describes the embedded REALITY transport that carries the
	// channels. An empty type means no transport section at all: the
	// relay keeps serving plain TCP channels.
	Transport Transport `toml:"transport"`

	// StripeWidth is the number of channels one business connection is
	// spread over.
	//
	// A value of 1 keeps the plain behaviour: every connection rides a
	// single channel. A larger value splits the local service's response
	// into blocks and spreads them over that many channels, which lets a
	// single transfer use more than the rate of its fastest channel. The
	// price is that the fastest channel no longer bounds the transfer, the
	// slowest one does.
	StripeWidth int `toml:"stripe_width"`

	// ReprobeDisabled turns the periodic re-probe off. It exists because
	// "reprobe_interval_seconds = 0" and "the key is absent" mean different
	// things (disabled versus default), and a plain int cannot tell them
	// apart once the defaults have been applied. The loader sets this flag
	// when the file explicitly asks for 0.
	ReprobeDisabled bool `toml:"-"`
}

// Client is the home-side configuration.
type Client struct {
	ServerAddr         string  `toml:"server_addr"`
	Token              string  `toml:"token"`
	Socks5             string  `toml:"socks5"`
	PoolSize           int     `toml:"pool_size"`
	ReconnectBackoffMS int     `toml:"reconnect_backoff_ms"`
	DialTimeoutSeconds int     `toml:"dial_timeout_seconds"`
	StaggerMS          int     `toml:"stagger_ms"`
	Proxies            []Proxy `toml:"proxies"`

	// Transport describes the embedded REALITY transport that carries the
	// channels. An empty type means no transport section at all: the
	// bridge keeps dialing the relay directly.
	Transport Transport `toml:"transport"`

	// TunnelTarget is the address the bridge asks for inside the tunnel.
	//
	// It is not part of the file: the transport section carries it, and the
	// command layer copies it over. Without a transport the bridge asks
	// for ServerAddr directly.
	TunnelTarget string `toml:"-"`
}

// ApplyDefaults fills in zero-value server options.
func (c *Server) ApplyDefaults() {
	if c.ChannelListen == "" {
		if c.Transport.Type == transportTypeReality {
			// The embedded transport hands the channels over from the same
			// machine, so the channel listener does not have to be reachable
			// from the outside. Binding it to the loopback interface keeps
			// traffic from bypassing the transport: a channel that arrives
			// in the clear is exactly the traffic the home ISP throttles.
			c.ChannelListen = "127.0.0.1:19201"
		} else {
			c.ChannelListen = "0.0.0.0:19201"
		}
	}
	if c.PoolSize <= 0 {
		c.PoolSize = 8
	}
	if c.ProbeBytes <= 0 {
		c.ProbeBytes = 1 << 20
	}
	if c.ProbeTimeoutSeconds <= 0 {
		c.ProbeTimeoutSeconds = 6
	}
	if c.ProbeThresholdMbps <= 0 {
		c.ProbeThresholdMbps = 16
	}
	if c.QueueTimeoutSeconds <= 0 {
		c.QueueTimeoutSeconds = 3
	}
	// A zero interval means "no periodic re-probe" when the file asked for it
	// explicitly, so the default must not overwrite that request.
	if c.ReprobeIntervalSeconds <= 0 && !c.ReprobeDisabled {
		c.ReprobeIntervalSeconds = 60
	}
	if c.QuickRejectMS <= 0 {
		c.QuickRejectMS = 500
	}
	// Only an unset value is defaulted here. A negative width has to stay
	// negative until validate() sees it, otherwise the default would hide a
	// typo in the config file.
	if c.StripeWidth == 0 {
		c.StripeWidth = 1
	}
	// The transport section is optional: an absent one means the relay
	// keeps plain TCP channels. Only a REALITY transport has defaults.
	if c.Transport.Type == transportTypeReality {
		if c.Transport.Fingerprint == "" {
			c.Transport.Fingerprint = defaultFingerprint
		}
		// The short id is deliberately left alone. Both ends have to
		// agree on it, so a generated value here would only break the
		// handshake; an empty one is reported by validate() instead.
	}
}

func (c *Server) validate() error {
	if c.Token == "" {
		return fmt.Errorf("server.token must not be empty")
	}
	// The bridge rejects any probe size that is not a whole number of
	// protocol chunks, so an illegal value here would silently keep every
	// channel from ever being established. Fail at load time instead.
	if normalized, _ := protocol.NormalizeProbeSize(c.ProbeBytes); normalized != c.ProbeBytes {
		return fmt.Errorf(
			"server.probe_bytes must be a positive multiple of %d and at most %d (got %d)",
			protocol.ProbeChunkSize, protocol.MaxPayload, c.ProbeBytes)
	}
	if len(c.Listeners) == 0 {
		return fmt.Errorf("server: at least one [[listeners]] entry is required")
	}
	// Striping spreads one connection over several channels. A width that is
	// too large would need more channels than the pool holds, and the
	// transfer would never start.
	if c.StripeWidth < 1 || c.StripeWidth > MaxStripeWidth {
		return fmt.Errorf("server.stripe_width must be between 1 and %d (got %d)",
			MaxStripeWidth, c.StripeWidth)
	}
	seen := map[string]bool{}
	for i := range c.Listeners {
		l := &c.Listeners[i]
		if l.Name == "" || l.Listen == "" {
			return fmt.Errorf("server.listeners[%d]: name and listen are required", i)
		}
		if seen[l.Name] {
			return fmt.Errorf("server.listeners: duplicate name %q", l.Name)
		}
		seen[l.Name] = true
	}
	// An absent transport section is fine: the relay then serves plain
	// TCP channels. A present one has to be complete, because a half
	// filled transport would only fail much later, in the handshake.
	if c.Transport.Type != "" {
		if err := validateServerTransport(c.Transport); err != nil {
			return err
		}
		// The transport delivers the channels to the channel listener over
		// the loopback interface. A listener that is reachable from the
		// outside would let anyone open a channel without the transport,
		// in the clear: the exact traffic the home ISP throttles.
		if err := validateLoopback("server.channel_listen", c.ChannelListen); err != nil {
			return err
		}
	}
	return nil
}

// ApplyDefaults fills in zero-value client options.
func (c *Client) ApplyDefaults() {
	if c.PoolSize <= 0 {
		c.PoolSize = 8
	}
	if c.ReconnectBackoffMS <= 0 {
		c.ReconnectBackoffMS = 500
	}
	if c.DialTimeoutSeconds <= 0 {
		// The handshake has to outlast the queue of the throughput probes
		// that the relay runs one after the other: with a pool of eight
		// channels that queue is around ten seconds. Ten seconds was
		// just enough to make the last channels of a pool give up and
		// reconnect, which never filled the pool.
		c.DialTimeoutSeconds = 30
	}
	if c.StaggerMS < 0 {
		c.StaggerMS = 0
	}
	// The transport section is optional: an absent one means the bridge
	// keeps dialing the relay directly.
	if c.Transport.Type == transportTypeReality {
		if c.Transport.Fingerprint == "" {
			c.Transport.Fingerprint = defaultFingerprint
		}
		// The target is the address the bridge asks for inside the
		// tunnel. It only matters when the relay runs an external
		// Xray; the embedded transport redirects everything to the
		// relay's own channel listener.
		if c.Transport.Target == "" {
			c.Transport.Target = defaultTransportTarget
		}
	}
}

func (c *Client) validate() error {
	if c.ServerAddr == "" {
		return fmt.Errorf("client.server_addr is required")
	}
	if c.Token == "" {
		return fmt.Errorf("client.token must not be empty")
	}
	if len(c.Proxies) == 0 {
		return fmt.Errorf("client: at least one [[proxies]] entry is required")
	}
	seen := map[string]bool{}
	for i := range c.Proxies {
		p := &c.Proxies[i]
		if p.Name == "" || p.Local == "" {
			return fmt.Errorf("client.proxies[%d]: name and local are required", i)
		}
		if seen[p.Name] {
			return fmt.Errorf("client.proxies: duplicate name %q", p.Name)
		}
		seen[p.Name] = true
	}
	// An absent transport section is fine: the bridge then dials the
	// relay directly. A present one has to be complete.
	if c.Transport.Type != "" {
		if err := validateClientTransport(c.Transport); err != nil {
			return err
		}
	}
	return nil
}

// LoadServer reads, defaults and validates a server config file.
func LoadServer(path string) (*Server, error) {
	var c Server
	md, err := toml.DecodeFile(path, &c)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	// "reprobe_interval_seconds = 0" disables the periodic re-probe, while an
	// absent key keeps the default. The two are only distinguishable through
	// the decoded metadata, so it has to be inspected before ApplyDefaults
	// fills the default in.
	if md.IsDefined("reprobe_interval_seconds") {
		if c.ReprobeIntervalSeconds < 0 {
			return nil, fmt.Errorf(
				"server.reprobe_interval_seconds must be >= 0 (0 disables re-probing), got %d",
				c.ReprobeIntervalSeconds)
		}
		if c.ReprobeIntervalSeconds == 0 {
			c.ReprobeDisabled = true
		}
	}
	c.ApplyDefaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// LoadClient reads, defaults and validates a client config file.
func LoadClient(path string) (*Client, error) {
	var c Client
	if _, err := toml.DecodeFile(path, &c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	c.ApplyDefaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// FileExists reports whether path exists (used by config check).
func FileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Durations converted from seconds/ms for convenience.
func (c *Server) ProbeTimeout() time.Duration {
	return time.Duration(c.ProbeTimeoutSeconds) * time.Second
}
func (c *Server) QueueTimeout() time.Duration {
	return time.Duration(c.QueueTimeoutSeconds) * time.Second
}
func (c *Server) ReprobeInterval() time.Duration {
	if c.ReprobeDisabled {
		return 0
	}
	return time.Duration(c.ReprobeIntervalSeconds) * time.Second
}
func (c *Server) QuickReject() time.Duration {
	return time.Duration(c.QuickRejectMS) * time.Millisecond
}
func (c *Client) Stagger() time.Duration {
	return time.Duration(c.StaggerMS) * time.Millisecond
}
func (c *Client) ReconnectBackoff() time.Duration {
	return time.Duration(c.ReconnectBackoffMS) * time.Millisecond
}
func (c *Client) DialTimeout() time.Duration {
	return time.Duration(c.DialTimeoutSeconds) * time.Second
}

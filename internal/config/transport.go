package config

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
)

const (
	// transportTypeReality borrows the TLS handshake of a real site. The
	// certificate it presents to the client cannot be verified against a
	// public CA, so a home ISP that checks the chain throttles it.
	transportTypeReality = "reality"

	// transportTypeWS runs the channel over a WebSocket. The web server in
	// front of the relay terminates the TLS and forwards the WebSocket, so
	// the traffic is an ordinary visit to the operator's own site.
	transportTypeWS = "ws"

	// transportTypeTLS serves a certificate of the operator's own domain.
	// The chain verifies, so the traffic looks like an ordinary visit to
	// that domain and keeps the bandwidth the ISP allows.
	transportTypeTLS = "tls"

	// transportTypeXHTTP runs the channel over XHTTP, the successor of
	// the WebSocket transport. The traffic is a series of ordinary HTTP
	// requests, which is harder for a middlebox to recognise than a
	// WebSocket that stays open for hours.
	transportTypeXHTTP = "xhttp"

	// defaultFingerprint is the TLS fingerprint the bridge impersonates
	// when the config does not name one. Chrome is the most common one
	// in the wild, so it is the least surprising default.
	defaultFingerprint = "chrome"

	// defaultTransportTarget is the address the bridge asks for inside
	// the tunnel when the config does not name one. It is the relay's
	// channel listener, which is where every channel has to end up.
	defaultTransportTarget = "127.0.0.1:19201"

	// maxRealityShortIDLen is the longest short id REALITY accepts.
	maxRealityShortIDLen = 16

	// realityKeyLen is the length of a REALITY key: an X25519 key is
	// 32 bytes, encoded as base64 raw-url without padding.
	realityKeyLen = 32
)

// validateServerTransport checks the transport section of a relay config.
//
// Every field that only the relay uses is checked here: the bridge never
// looks at them, so a broken value would only surface as a failed handshake
// on the first channel.
func validateServerTransport(t Transport) error {
	if err := validateTransportType("server", t.Type); err != nil {
		return err
	}
	if t.Listen == "" {
		return fmt.Errorf("server.transport.listen must not be empty")
	}
	if err := validateHostPort("server.transport.listen", t.Listen); err != nil {
		return err
	}
	if t.ServerName == "" {
		return fmt.Errorf("server.transport.server_name must not be empty")
	}
	if t.Type == transportTypeWS {
		// The "ws" transport is usually served behind a web server that
		// owns the certificate, so the relay only needs the path. When
		// the relay terminates the TLS itself, it needs the certificate
		// as well, and then it needs both halves of it.
		if t.Path == "" {
			return fmt.Errorf("server.transport.path must not be empty")
		}
		if (t.CertificateFile == "") != (t.KeyFile == "") {
			return fmt.Errorf("server.transport.certificate_file and key_file must be set together")
		}
		return nil
	}
	if t.Type == transportTypeXHTTP {
		// The "xhttp" transport is served the same way as the "ws" one:
		// behind a web server that owns the certificate, or with the
		// relay terminating the TLS itself.
		if t.Path == "" {
			return fmt.Errorf("server.transport.path must not be empty")
		}
		if (t.CertificateFile == "") != (t.KeyFile == "") {
			return fmt.Errorf("server.transport.certificate_file and key_file must be set together")
		}
		if err := validateXHTTPMode("server.transport.xhttp_mode", t.XHTTPMode); err != nil {
			return err
		}
		return nil
	}
	if t.Type == transportTypeTLS {
		// The "tls" transport serves the operator's own certificate, so
		// it needs the certificate and its key instead of a borrowed
		// site and a REALITY key pair.
		if t.CertificateFile == "" {
			return fmt.Errorf("server.transport.certificate_file must not be empty")
		}
		if t.KeyFile == "" {
			return fmt.Errorf("server.transport.key_file must not be empty")
		}
		return nil
	}
	if t.Dest == "" {
		return fmt.Errorf("server.transport.dest must not be empty")
	}
	// The relay borrows the certificate of a real HTTPS site, so the
	// destination has to be given as host:port.
	if err := validateHostPort("server.transport.dest", t.Dest); err != nil {
		return err
	}
	if err := validateRealityKey("server.transport.private_key", t.PrivateKey); err != nil {
		return err
	}
	if err := validateShortID("server.transport.short_id", t.ShortID); err != nil {
		return err
	}
	if t.Fingerprint == "" {
		return fmt.Errorf("server.transport.fingerprint must not be empty")
	}
	return nil
}

// validateClientTransport checks the transport section of a bridge config.
func validateClientTransport(t Transport) error {
	if err := validateTransportType("client", t.Type); err != nil {
		return err
	}
	if t.ServerName == "" {
		return fmt.Errorf("client.transport.server_name must not be empty")
	}
	if t.Type == transportTypeWS {
		// The client verifies the relay's certificate against the public
		// CAs, so it needs nothing but the name to expect it under.
		if t.Path == "" {
			return fmt.Errorf("client.transport.path must not be empty")
		}
		return nil
	}
	if t.Type == transportTypeXHTTP {
		// The client verifies the relay's certificate against the public
		// CAs, so it needs nothing but the name to expect it under.
		if t.Path == "" {
			return fmt.Errorf("client.transport.path must not be empty")
		}
		if err := validateXHTTPMode("client.transport.xhttp_mode", t.XHTTPMode); err != nil {
			return err
		}
		return nil
	}
	if t.Type == transportTypeTLS {
		// The client verifies the relay's certificate against the public
		// CAs, so it needs nothing but the name to expect it under.
		return nil
	}
	if err := validateRealityKey("client.transport.public_key", t.PublicKey); err != nil {
		return err
	}
	if err := validateShortID("client.transport.short_id", t.ShortID); err != nil {
		return err
	}
	if t.Fingerprint == "" {
		return fmt.Errorf("client.transport.fingerprint must not be empty")
	}
	return nil
}

// validateLoopback checks that an address only listens on the loopback
// interface.
//
// The embedded transport hands the channels over from the same machine, so
// the channel listener has no reason to be reachable from the outside. A
// listener that is would accept channels that never went through the
// transport, in the clear.
func validateLoopback(field, addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%s must be host:port (got %q)", field, addr)
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("%s must listen on the loopback interface when a transport is configured (got %q)", field, addr)
	}
	return nil
}

// validateTransportType rejects a transport the binary cannot speak.
//
// The check is deliberately strict: a typo in the type must not fall back
// to some other transport, because the fallback would look like a working
// setup while the traffic takes a path nobody asked for.
func validateTransportType(prefix, transportType string) error {
	if transportType != transportTypeReality && transportType != transportTypeTLS &&
		transportType != transportTypeWS && transportType != transportTypeXHTTP {
		return fmt.Errorf("%s.transport.type: unsupported transport type %q", prefix, transportType)
	}
	return nil
}

// validateXHTTPMode checks the mode of the "xhttp" transport.
//
// An empty mode is allowed and means "let Xray decide". The names are the
// ones Xray uses; anything else would be rejected by Xray at startup with a
// much less helpful message.
func validateXHTTPMode(field, mode string) error {
	switch mode {
	case "", "packet-up", "stream-up", "stream-one":
		return nil
	}
	return fmt.Errorf("%s: unsupported mode %q (want packet-up, stream-up or stream-one)", field, mode)
}

// validateHostPort checks that an address has the host:port shape.
func validateHostPort(field, addr string) error {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return fmt.Errorf("%s must be host:port (got %q)", field, addr)
	}
	return nil
}

// validateRealityKey checks that a key is a base64 raw-url encoded 32 byte
// X25519 key, the format REALITY uses for both the private and the public
// key.
func validateRealityKey(field, key string) error {
	if key == "" {
		return fmt.Errorf("%s must not be empty", field)
	}
	raw, err := base64.RawURLEncoding.DecodeString(key)
	if err != nil {
		return fmt.Errorf("%s must be base64 raw-url encoded (got %q)", field, key)
	}
	if len(raw) != realityKeyLen {
		return fmt.Errorf("%s must decode to %d bytes (got %d)", field, realityKeyLen, len(raw))
	}
	return nil
}

// validateShortID checks a REALITY short id.
//
// The short id has to match on both ends, so it cannot be generated on one
// side. Its shape is checked here so a typo is reported at load time
// instead of turning every channel into a handshake that never finishes.
func validateShortID(field, shortID string) error {
	if shortID == "" {
		return fmt.Errorf("%s must not be empty", field)
	}
	if len(shortID) > maxRealityShortIDLen {
		return fmt.Errorf("%s must be at most %d characters (got %d)",
			field, maxRealityShortIDLen, len(shortID))
	}
	if len(shortID)%2 != 0 {
		return fmt.Errorf("%s must have an even length (got %d)", field, len(shortID))
	}
	for i := 0; i < len(shortID); i++ {
		if !isHexDigit(shortID[i]) {
			return fmt.Errorf("%s must be a hex string (got %q)", field, shortID)
		}
	}
	return nil
}

// isHexDigit reports whether c is a hexadecimal digit.
func isHexDigit(c byte) bool {
	switch {
	case c >= '0' && c <= '9':
		return true
	case c >= 'a' && c <= 'f':
		return true
	case c >= 'A' && c <= 'F':
		return true
	}
	return false
}

// UUIDFromToken derives the VLESS user id that the embedded REALITY
// transport uses on both ends.
//
// The transport needs an id that matches on the relay and on the bridge.
// The mptp token already is a shared secret, so the id is derived from it
// instead of asking the operator for one more value to keep in sync: one
// secret to rotate, not two.
//
// The derivation is SHA-256 over the token, so the same token always yields
// the same id on both ends and on every restart.
func UUIDFromToken(token string) string {
	// An empty token is not a usable configuration, but the function must
	// still return a well defined value: the all zero id makes it obvious
	// that nothing was derived.
	if token == "" {
		return "00000000-0000-0000-0000-000000000000"
	}
	sum := sha256.Sum256([]byte(token))
	var id [16]byte
	copy(id[:], sum[:16])
	// RFC 4122 leaves the version and variant fields to the generator.
	// SHA-256 has no version of its own, so the shape of a version 4 id
	// is used: it is accepted by every UUID parser, and the value stays
	// a pure function of the token.
	id[6] = (id[6] & 0x0f) | 0x40
	id[8] = (id[8] & 0x3f) | 0x80
	return formatUUID(id)
}

// formatUUID renders 16 bytes as the canonical RFC 4122 text form:
// eight groups of lowercase hex digits joined by hyphens.
func formatUUID(id [16]byte) string {
	var out [36]byte
	hex.Encode(out[0:8], id[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], id[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], id[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], id[8:10])
	out[23] = '-'
	hex.Encode(out[24:36], id[10:16])
	return string(out[:])
}

package config

import (
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// realityKey returns a base64 raw-url encoded key of the given length.
// A real key is 32 bytes, so anything else has to be rejected.
func realityKey(length int, fill byte) string {
	raw := make([]byte, length)
	for i := range raw {
		raw[i] = fill
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// validKey is a well formed REALITY key: 32 bytes, base64 raw-url encoded.
const validKey = "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA"

func writeFile(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// serverConfigWithTransport builds a relay config whose transport section is
// the given body.
func serverConfigWithTransport(transport string) string {
	return `channel_listen = "127.0.0.1:19201"
token = "test-token"

[[listeners]]
name = "svc"
listen = "127.0.0.1:19200"

[transport]
` + transport
}

// clientConfigWithTransport builds a bridge config whose transport section is
// the given body.
func clientConfigWithTransport(transport string) string {
	return `server_addr = "203.0.113.7:19201"
token = "test-token"

[[proxies]]
name = "svc"
local = "127.0.0.1:8000"

[transport]
` + transport
}

// A complete transport section has to load, and the defaults have to fill in
// what the file left out.
func TestLoadServerTransport(t *testing.T) {
	body := serverConfigWithTransport(`type = "reality"
listen = "0.0.0.0:443"
server_name = "www.example.com"
dest = "www.example.com:443"
private_key = "` + validKey + `"
short_id = "0123456789abcdef"
`)
	cfg, err := LoadServer(writeFile(t, "server.toml", body))
	if err != nil {
		t.Fatalf("LoadServer = %v, want success", err)
	}
	if cfg.Transport.Type != "reality" {
		t.Fatalf("Transport.Type = %q, want %q", cfg.Transport.Type, "reality")
	}
	if cfg.Transport.Listen != "0.0.0.0:443" {
		t.Fatalf("Transport.Listen = %q, want %q", cfg.Transport.Listen, "0.0.0.0:443")
	}
	if cfg.Transport.ServerName != "www.example.com" {
		t.Fatalf("Transport.ServerName = %q, want %q", cfg.Transport.ServerName, "www.example.com")
	}
	if cfg.Transport.Dest != "www.example.com:443" {
		t.Fatalf("Transport.Dest = %q, want %q", cfg.Transport.Dest, "www.example.com:443")
	}
	if cfg.Transport.PrivateKey != validKey {
		t.Fatalf("Transport.PrivateKey = %q, want %q", cfg.Transport.PrivateKey, validKey)
	}
	if cfg.Transport.ShortID != "0123456789abcdef" {
		t.Fatalf("Transport.ShortID = %q, want %q", cfg.Transport.ShortID, "0123456789abcdef")
	}
	// The fingerprint is a client side setting, but the shared transport
	// type means both sides default it the same way.
	if cfg.Transport.Fingerprint != "chrome" {
		t.Fatalf("Transport.Fingerprint = %q, want %q", cfg.Transport.Fingerprint, "chrome")
	}
}

// A complete transport section has to load on the bridge side too, and the
// target has to fall back to the relay's channel listener.
func TestLoadClientTransport(t *testing.T) {
	body := clientConfigWithTransport(`type = "reality"
server_name = "www.example.com"
public_key = "` + validKey + `"
short_id = "0123456789abcdef"
`)
	cfg, err := LoadClient(writeFile(t, "client.toml", body))
	if err != nil {
		t.Fatalf("LoadClient = %v, want success", err)
	}
	if cfg.Transport.Type != "reality" {
		t.Fatalf("Transport.Type = %q, want %q", cfg.Transport.Type, "reality")
	}
	if cfg.Transport.Target != "127.0.0.1:19201" {
		t.Fatalf("Transport.Target = %q, want %q", cfg.Transport.Target, "127.0.0.1:19201")
	}
	if cfg.Transport.ServerName != "www.example.com" {
		t.Fatalf("Transport.ServerName = %q, want %q", cfg.Transport.ServerName, "www.example.com")
	}
	if cfg.Transport.PublicKey != validKey {
		t.Fatalf("Transport.PublicKey = %q, want %q", cfg.Transport.PublicKey, validKey)
	}
	if cfg.Transport.ShortID != "0123456789abcdef" {
		t.Fatalf("Transport.ShortID = %q, want %q", cfg.Transport.ShortID, "0123456789abcdef")
	}
	if cfg.Transport.Fingerprint != "chrome" {
		t.Fatalf("Transport.Fingerprint = %q, want %q", cfg.Transport.Fingerprint, "chrome")
	}
	if cfg.Transport.Target != "127.0.0.1:19201" {
		t.Fatalf("Transport.Target = %q, want %q", cfg.Transport.Target, "127.0.0.1:19201")
	}
}

// A config without a transport section keeps working: the transport is
// optional, not mandatory.
func TestLoadWithoutTransportSection(t *testing.T) {
	server := `channel_listen = "127.0.0.1:19201"
token = "test-token"

[[listeners]]
name = "svc"
listen = "127.0.0.1:19200"
`
	cfg, err := LoadServer(writeFile(t, "server.toml", server))
	if err != nil {
		t.Fatalf("LoadServer = %v, want success", err)
	}
	if cfg.Transport.Type != "" {
		t.Fatalf("Transport.Type = %q, want empty", cfg.Transport.Type)
	}
	if cfg.Transport.Fingerprint != "" {
		t.Fatalf("Transport.Fingerprint = %q, want empty", cfg.Transport.Fingerprint)
	}

	client := `server_addr = "203.0.113.7:19201"
token = "test-token"

[[proxies]]
name = "svc"
local = "127.0.0.1:8000"
`
	ccfg, err := LoadClient(writeFile(t, "client.toml", client))
	if err != nil {
		t.Fatalf("LoadClient = %v, want success", err)
	}
	if ccfg.Transport.Type != "" {
		t.Fatalf("Transport.Type = %q, want empty", ccfg.Transport.Type)
	}
	if ccfg.Transport.Target != "" {
		t.Fatalf("Transport.Target = %q, want empty", ccfg.Transport.Target)
	}
}

// An explicit fingerprint and target have to survive the defaults.
func TestLoadClientTransportKeepsExplicitValues(t *testing.T) {
	body := clientConfigWithTransport(`type = "reality"
server_name = "www.example.com"
public_key = "` + validKey + `"
short_id = "0123456789abcdef"
fingerprint = "firefox"
target = "127.0.0.1:19202"
`)
	cfg, err := LoadClient(writeFile(t, "client.toml", body))
	if err != nil {
		t.Fatalf("LoadClient = %v, want success", err)
	}
	if cfg.Transport.Fingerprint != "firefox" {
		t.Fatalf("Transport.Fingerprint = %q, want %q", cfg.Transport.Fingerprint, "firefox")
	}
	if cfg.Transport.Target != "127.0.0.1:19202" {
		t.Fatalf("Transport.Target = %q, want %q", cfg.Transport.Target, "127.0.0.1:19202")
	}
}

// Every missing or broken relay transport field has to be reported, with the
// field name in the message.
func TestLoadServerTransportRejectsBadValues(t *testing.T) {
	cases := []struct {
		name      string
		transport string
		wantField string
		wantText  string
	}{
		{
			name: "unsupported_type",
			transport: `type = "wireguard"
listen = "0.0.0.0:443"
server_name = "www.example.com"
dest = "www.example.com:443"
private_key = "` + validKey + `"
short_id = "0123456789abcdef"
`,
			wantField: "server.transport.type",
			wantText:  "unsupported transport type",
		},
		{
			name: "type_typo",
			transport: `type = "realityy"
listen = "0.0.0.0:443"
server_name = "www.example.com"
dest = "www.example.com:443"
private_key = "` + validKey + `"
short_id = "0123456789abcdef"
`,
			wantField: "server.transport.type",
			wantText:  "unsupported transport type",
		},
		{
			name: "missing_listen",
			transport: `type = "reality"
server_name = "www.example.com"
dest = "www.example.com:443"
private_key = "` + validKey + `"
short_id = "0123456789abcdef"
`,
			wantField: "server.transport.listen",
		},
		{
			name: "listen_without_port",
			transport: `type = "reality"
listen = "0.0.0.0"
server_name = "www.example.com"
dest = "www.example.com:443"
private_key = "` + validKey + `"
short_id = "0123456789abcdef"
`,
			wantField: "server.transport.listen",
			wantText:  "host:port",
		},
		{
			name: "missing_server_name",
			transport: `type = "reality"
listen = "0.0.0.0:443"
dest = "www.example.com:443"
private_key = "` + validKey + `"
short_id = "0123456789abcdef"
`,
			wantField: "server.transport.server_name",
		},
		{
			name: "missing_dest",
			transport: `type = "reality"
listen = "0.0.0.0:443"
server_name = "www.example.com"
private_key = "` + validKey + `"
short_id = "0123456789abcdef"
`,
			wantField: "server.transport.dest",
		},
		{
			name: "dest_without_port",
			transport: `type = "reality"
listen = "0.0.0.0:443"
server_name = "www.example.com"
dest = "www.example.com"
private_key = "` + validKey + `"
short_id = "0123456789abcdef"
`,
			wantField: "server.transport.dest",
			wantText:  "host:port",
		},
		{
			name: "missing_private_key",
			transport: `type = "reality"
listen = "0.0.0.0:443"
server_name = "www.example.com"
dest = "www.example.com:443"
short_id = "0123456789abcdef"
`,
			wantField: "server.transport.private_key",
		},
		{
			name: "private_key_too_short",
			transport: `type = "reality"
listen = "0.0.0.0:443"
server_name = "www.example.com"
dest = "www.example.com:443"
private_key = "` + realityKey(16, 1) + `"
short_id = "0123456789abcdef"
`,
			wantField: "server.transport.private_key",
			wantText:  "32 bytes",
		},
		{
			name: "private_key_too_long",
			transport: `type = "reality"
listen = "0.0.0.0:443"
server_name = "www.example.com"
dest = "www.example.com:443"
private_key = "` + realityKey(48, 1) + `"
short_id = "0123456789abcdef"
`,
			wantField: "server.transport.private_key",
			wantText:  "32 bytes",
		},
		{
			name: "private_key_not_base64",
			transport: `type = "reality"
listen = "0.0.0.0:443"
server_name = "www.example.com"
dest = "www.example.com:443"
private_key = "not base64 at all!"
short_id = "0123456789abcdef"
`,
			wantField: "server.transport.private_key",
			wantText:  "base64",
		},
		{
			name: "missing_short_id",
			transport: `type = "reality"
listen = "0.0.0.0:443"
server_name = "www.example.com"
dest = "www.example.com:443"
private_key = "` + validKey + `"
`,
			wantField: "server.transport.short_id",
		},
		{
			name: "short_id_odd_length",
			transport: `type = "reality"
listen = "0.0.0.0:443"
server_name = "www.example.com"
dest = "www.example.com:443"
private_key = "` + validKey + `"
short_id = "0123456789abcde"
`,
			wantField: "server.transport.short_id",
			wantText:  "even length",
		},
		{
			name: "short_id_not_hex",
			transport: `type = "reality"
listen = "0.0.0.0:443"
server_name = "www.example.com"
dest = "www.example.com:443"
private_key = "` + validKey + `"
short_id = "zzzzzzzzzzzzzzzz"
`,
			wantField: "server.transport.short_id",
			wantText:  "hex",
		},
		{
			name: "short_id_too_long",
			transport: `type = "reality"
listen = "0.0.0.0:443"
server_name = "www.example.com"
dest = "www.example.com:443"
private_key = "` + validKey + `"
short_id = "0123456789abcdef00"
`,
			wantField: "server.transport.short_id",
			wantText:  "at most 16",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeFile(t, "server.toml", serverConfigWithTransport(tc.transport))
			_, err := LoadServer(path)
			if err == nil {
				t.Fatalf("LoadServer accepted a broken transport section")
			}
			if !strings.Contains(err.Error(), tc.wantField) {
				t.Fatalf("error %q does not mention %q", err, tc.wantField)
			}
			if tc.wantText != "" && !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("error %q does not mention %q", err, tc.wantText)
			}
		})
	}
}

// The same set of checks applies to the bridge side.
func TestLoadClientTransportRejectsBadValues(t *testing.T) {
	cases := []struct {
		name      string
		transport string
		wantField string
		wantText  string
	}{
		{
			name: "unsupported_type",
			transport: `type = "wireguard"
server_name = "www.example.com"
public_key = "` + validKey + `"
short_id = "0123456789abcdef"
`,
			wantField: "client.transport.type",
			wantText:  "unsupported transport type",
		},
		{
			name: "missing_server_name",
			transport: `type = "reality"
public_key = "` + validKey + `"
short_id = "0123456789abcdef"
`,
			wantField: "client.transport.server_name",
		},
		{
			name: "missing_public_key",
			transport: `type = "reality"
server_name = "www.example.com"
short_id = "0123456789abcdef"
`,
			wantField: "client.transport.public_key",
		},
		{
			name: "public_key_too_short",
			transport: `type = "reality"
server_name = "www.example.com"
public_key = "` + realityKey(16, 1) + `"
short_id = "0123456789abcdef"
`,
			wantField: "client.transport.public_key",
			wantText:  "32 bytes",
		},
		{
			name: "public_key_not_base64",
			transport: `type = "reality"
server_name = "www.example.com"
public_key = "not base64 at all!"
short_id = "0123456789abcdef"
`,
			wantField: "client.transport.public_key",
			wantText:  "base64",
		},
		{
			name: "missing_short_id",
			transport: `type = "reality"
server_name = "www.example.com"
public_key = "` + validKey + `"
`,
			wantField: "client.transport.short_id",
		},
		{
			name: "short_id_odd_length",
			transport: `type = "reality"
server_name = "www.example.com"
public_key = "` + validKey + `"
short_id = "abc"
`,
			wantField: "client.transport.short_id",
			wantText:  "even length",
		},
		{
			name: "short_id_not_hex",
			transport: `type = "reality"
server_name = "www.example.com"
public_key = "` + validKey + `"
short_id = "gg"
`,
			wantField: "client.transport.short_id",
			wantText:  "hex",
		},
		{
			name: "short_id_too_long",
			transport: `type = "reality"
server_name = "www.example.com"
public_key = "` + validKey + `"
short_id = "0123456789abcdef00"
`,
			wantField: "client.transport.short_id",
			wantText:  "at most 16",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeFile(t, "client.toml", clientConfigWithTransport(tc.transport))
			_, err := LoadClient(path)
			if err == nil {
				t.Fatalf("LoadClient accepted a broken transport section")
			}
			if !strings.Contains(err.Error(), tc.wantField) {
				t.Fatalf("error %q does not mention %q", err, tc.wantField)
			}
			if tc.wantText != "" && !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("error %q does not mention %q", err, tc.wantText)
			}
		})
	}
}

// A broken transport value must be reported, never quietly replaced by a
// default. The stripe_width bug was exactly that: a typo in the file was
// overwritten by the default and only showed up much later.
func TestTransportBadValuesAreNotSilentlyDefaulted(t *testing.T) {
	cases := []struct {
		name      string
		transport string
	}{
		{
			name: "type_typo",
			transport: `type = "reailty"
listen = "0.0.0.0:443"
server_name = "www.example.com"
dest = "www.example.com:443"
private_key = "` + validKey + `"
short_id = "0123456789abcdef"
`,
		},
		{
			name: "short_id_typo",
			transport: `type = "reality"
listen = "0.0.0.0:443"
server_name = "www.example.com"
dest = "www.example.com:443"
private_key = "` + validKey + `"
short_id = "not-hex!"
`,
		},
		{
			name: "key_truncated",
			transport: `type = "reality"
listen = "0.0.0.0:443"
server_name = "www.example.com"
dest = "www.example.com:443"
private_key = "` + validKey[:10] + `"
short_id = "0123456789abcdef"
`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeFile(t, "server.toml", serverConfigWithTransport(tc.transport))
			cfg, err := LoadServer(path)
			if err == nil {
				t.Fatalf("LoadServer accepted %q", tc.transport)
			}
			if cfg != nil {
				t.Fatalf("LoadServer returned a config together with an error")
			}
		})
	}
}

// The short id has to be the same on both ends, so it is never generated on
// one side. An absent short id is an error, not a default.
func TestShortIDIsNeverDefaulted(t *testing.T) {
	body := serverConfigWithTransport(`type = "reality"
listen = "0.0.0.0:443"
server_name = "www.example.com"
dest = "www.example.com:443"
private_key = "` + validKey + `"
`)
	_, err := LoadServer(writeFile(t, "server.toml", body))
	if err == nil {
		t.Fatal("LoadServer accepted a transport without a short id")
	}
	if !strings.Contains(err.Error(), "server.transport.short_id") {
		t.Fatalf("error %q does not mention server.transport.short_id", err)
	}
}

// The same rules the relay applies to its short id have to hold on the
// bridge side, otherwise one end would accept a pair the other rejects.
func TestShortIDRulesMatchOnBothSides(t *testing.T) {
	ids := []string{
		"",
		"a",
		"abc",
		"zzzz",
		"0123456789abcdef00",
		"0123456789abcdef",
		"0",
		"00",
		"0123456789abcdeF",
	}
	for _, id := range ids {
		t.Run("id_"+id, func(t *testing.T) {
			server := serverConfigWithTransport(`type = "reality"
listen = "0.0.0.0:443"
server_name = "www.example.com"
dest = "www.example.com:443"
private_key = "` + validKey + `"
short_id = "` + id + `"
`)
			client := clientConfigWithTransport(`type = "reality"
server_name = "www.example.com"
public_key = "` + validKey + `"
short_id = "` + id + `"
`)
			_, serverErr := LoadServer(writeFile(t, "server.toml", server))
			_, clientErr := LoadClient(writeFile(t, "client.toml", client))
			if (serverErr == nil) != (clientErr == nil) {
				t.Fatalf("short id %q: server error %v, client error %v", id, serverErr, clientErr)
			}
		})
	}
}

// parseUUID reads the canonical text form of a UUID back into its 16 bytes.
// It fails when the string is not in the 8-4-4-4-12 lowercase hex layout.
func parseUUID(t *testing.T, s string) [16]byte {
	t.Helper()
	if len(s) != 36 {
		t.Fatalf("UUID %q has %d characters, want 36", s, len(s))
	}
	for _, i := range []int{8, 13, 18, 23} {
		if s[i] != '-' {
			t.Fatalf("UUID %q has no hyphen at position %d", s, i)
		}
	}
	digits := s[0:8] + s[9:13] + s[14:18] + s[19:23] + s[24:36]
	raw, err := hex.DecodeString(digits)
	if err != nil {
		t.Fatalf("UUID %q is not hex: %v", s, err)
	}
	var id [16]byte
	copy(id[:], raw)
	return id
}

// The derived id has to be a pure function of the token: the relay and the
// bridge derive it independently and still have to end up with the same
// value.
func TestUUIDFromTokenIsDeterministic(t *testing.T) {
	tokens := []string{
		"",
		"test-token",
		"change-me-to-a-long-random-string",
		"a token with spaces and = signs",
	}
	for _, token := range tokens {
		t.Run(token, func(t *testing.T) {
			first := UUIDFromToken(token)
			second := UUIDFromToken(token)
			if first != second {
				t.Fatalf("UUIDFromToken(%q) is not deterministic: %q then %q",
					token, first, second)
			}
		})
	}
}

// The derived id has to look like a UUID, because it is handed to the
// embedded Xray as a VLESS user id.
func TestUUIDFromTokenFormat(t *testing.T) {
	id := UUIDFromToken("test-token")
	if id != strings.ToLower(id) {
		t.Fatalf("UUIDFromToken = %q, want lowercase", id)
	}
	if strings.Count(id, "-") != 4 {
		t.Fatalf("UUIDFromToken = %q has %d hyphens, want 4", id, strings.Count(id, "-"))
	}
	parsed := parseUUID(t, id)
	if formatUUID(parsed) != id {
		t.Fatalf("UUID %q does not round trip: %q", id, formatUUID(parsed))
	}
	// The version and variant fields have to be set, otherwise strict
	// UUID parsers reject the value.
	if parsed[6]>>4 != 4 {
		t.Fatalf("UUID %q has version %d, want 4", id, parsed[6]>>4)
	}
	if variant := parsed[8] >> 6; variant != 2 {
		t.Fatalf("UUID %q has variant %d, want 2", id, variant)
	}
}

// Two different tokens must not end up with the same id, otherwise a
// rotated token would still open the old tunnel.
func TestUUIDFromTokenDistinguishesTokens(t *testing.T) {
	if UUIDFromToken("token-a") == UUIDFromToken("token-b") {
		t.Fatal("different tokens produced the same UUID")
	}
}

// An empty token has no secret to derive from, so the id is the all zero
// one: obviously not a real id, and stable.
func TestUUIDFromTokenEmpty(t *testing.T) {
	want := "00000000-0000-0000-0000-000000000000"
	if got := UUIDFromToken(""); got != want {
		t.Fatalf("UUIDFromToken(\"\") = %q, want %q", got, want)
	}
}

// With a transport the channel listener is only reached from the same
// machine. A listener that is reachable from the outside would let anyone
// open a channel without the transport, in the clear.
func TestTransportRequiresLoopbackChannelListener(t *testing.T) {
	body := serverConfigWithTransport(`type = "reality"
listen = "127.0.0.1:18443"
server_name = "www.example.com"
dest = "www.example.com:443"
private_key = "` + validKey + `"
short_id = "0123456789abcdef"
`)
	// The default binds to the loopback interface.
	cfg, err := LoadServer(writeFile(t, "server.toml", body))
	if err != nil {
		t.Fatalf("LoadServer = %v, want success", err)
	}
	if cfg.ChannelListen != "127.0.0.1:19201" {
		t.Fatalf("ChannelListen = %q, want %q", cfg.ChannelListen, "127.0.0.1:19201")
	}

	// An explicit public listener is refused.
	public := strings.Replace(body, `channel_listen = "127.0.0.1:19201"`,
		`channel_listen = "0.0.0.0:19201"`, 1)
	_, err = LoadServer(writeFile(t, "server.toml", public))
	if err == nil {
		t.Fatal("LoadServer accepted a channel listener that is reachable from the outside")
	}
	if !strings.Contains(err.Error(), "server.channel_listen") {
		t.Fatalf("error %q does not mention server.channel_listen", err)
	}
}

// Without a transport the channel listener is the public entry point and
// stays on every interface.
func TestNoTransportKeepsPublicChannelListener(t *testing.T) {
	body := `token = "x"

[[listeners]]
name = "svc"
listen = "127.0.0.1:19200"
`
	cfg, err := LoadServer(writeFile(t, "server.toml", body))
	if err != nil {
		t.Fatalf("LoadServer = %v, want success", err)
	}
	if cfg.ChannelListen != "0.0.0.0:19201" {
		t.Fatalf("ChannelListen = %q, want %q", cfg.ChannelListen, "0.0.0.0:19201")
	}
}

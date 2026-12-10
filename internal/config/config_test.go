package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/akmikolas/mptp/internal/protocol"
)

func writeServerConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "server.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func serverConfigBody(probeBytes string) string {
	return `channel_listen = "127.0.0.1:19201"
token = "test-token"
` + probeBytes + `
[[listeners]]
name = "svc"
listen = "127.0.0.1:19200"
`
}

// An illegal probe size makes the bridge abort the handshake, which would
// leave every channel permanently unestablished. It must be rejected when the
// config is loaded, not discovered at runtime.
func TestLoadServerRejectsIllegalProbeBytes(t *testing.T) {
	cases := []struct {
		name       string
		probeBytes int
		wantErr    bool
	}{
		{"valid_512KiB", 512 * 1024, false},
		{"valid_768KiB", 768 * 1024, false},
		{"valid_1MiB", 1024 * 1024, false},
		{"not_a_chunk_multiple", 700000, true},
		{"smaller_than_two_chunks", 65536, true},
		{"larger_than_max_payload", 2 * 1024 * 1024, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeServerConfig(t, serverConfigBody("probe_bytes = "+strconv.Itoa(tc.probeBytes)))
			cfg, err := LoadServer(path)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("LoadServer(probe_bytes=%d) succeeded, want error", tc.probeBytes)
				}
				if !strings.Contains(err.Error(), "probe_bytes") {
					t.Fatalf("error %q does not mention probe_bytes", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadServer(probe_bytes=%d) = %v, want success", tc.probeBytes, err)
			}
			if cfg.ProbeBytes != tc.probeBytes {
				t.Fatalf("ProbeBytes = %d, want %d", cfg.ProbeBytes, tc.probeBytes)
			}
		})
	}
}

// An omitted probe size falls back to the default, which must be valid.
func TestLoadServerDefaultProbeBytes(t *testing.T) {
	path := writeServerConfig(t, serverConfigBody(""))
	cfg, err := LoadServer(path)
	if err != nil {
		t.Fatalf("LoadServer = %v, want success", err)
	}
	if normalized, _ := protocol.NormalizeProbeSize(cfg.ProbeBytes); normalized != cfg.ProbeBytes {
		t.Fatalf("default ProbeBytes = %d is not a valid probe size", cfg.ProbeBytes)
	}
}

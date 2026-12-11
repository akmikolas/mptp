package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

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

// "reprobe_interval_seconds = 0" must switch the periodic re-probe off,
// while an absent key must keep the default. The two cases are only
// distinguishable through the decoded metadata, because a plain int cannot
// tell an explicit zero from an unset value once defaults are applied.
func TestLoadServerReprobeInterval(t *testing.T) {
	cases := []struct {
		name         string
		body         string
		wantInterval time.Duration
		wantDisabled bool
	}{
		{"absent", "", 60 * time.Second, false},
		{"explicit_zero", "reprobe_interval_seconds = 0\n", 0, true},
		{"explicit_positive", "reprobe_interval_seconds = 15\n", 15 * time.Second, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeServerConfig(t, serverConfigBody(tc.body))
			cfg, err := LoadServer(path)
			if err != nil {
				t.Fatalf("LoadServer = %v, want success", err)
			}
			if got := cfg.ReprobeInterval(); got != tc.wantInterval {
				t.Fatalf("ReprobeInterval = %v, want %v", got, tc.wantInterval)
			}
			if cfg.ReprobeDisabled != tc.wantDisabled {
				t.Fatalf("ReprobeDisabled = %v, want %v", cfg.ReprobeDisabled, tc.wantDisabled)
			}
		})
	}
}

// A negative interval is meaningless and must be rejected instead of being
// silently turned into the default.
func TestLoadServerRejectsNegativeReprobeInterval(t *testing.T) {
	path := writeServerConfig(t, serverConfigBody("reprobe_interval_seconds = -5\n"))
	_, err := LoadServer(path)
	if err == nil {
		t.Fatal("LoadServer accepted a negative re-probe interval")
	}
	if !strings.Contains(err.Error(), "reprobe_interval_seconds") {
		t.Fatalf("error %q does not mention reprobe_interval_seconds", err)
	}
}

// Striping is off by default and its width has to stay within the range the
// relay can actually serve.
func TestLoadServerStripeWidth(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		want    int
		wantErr bool
	}{
		{"absent", "", 1, false},
		{"one", "stripe_width = 1\n", 1, false},
		{"four", "stripe_width = 4\n", 4, false},
		{"max", "stripe_width = 16\n", 16, false},
		{"too_large", "stripe_width = 17\n", 0, true},
		{"negative", "stripe_width = -2\n", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeServerConfig(t, serverConfigBody(tc.body))
			cfg, err := LoadServer(path)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("LoadServer(%q) succeeded, want error", tc.body)
				}
				if !strings.Contains(err.Error(), "stripe_width") {
					t.Fatalf("error %q does not mention stripe_width", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadServer(%q) = %v, want success", tc.body, err)
			}
			if cfg.StripeWidth != tc.want {
				t.Fatalf("StripeWidth = %d, want %d", cfg.StripeWidth, tc.want)
			}
		})
	}
}

package e2e_test

// End-to-end coverage for the latency aware path selection:
//
//   - the relay measures the round-trip time of a channel during the handshake
//     and exposes it as a metric
//   - the periodic re-check refreshes that measurement and keeps the tunnel
//     alive
//
// The metrics are the only way to tell a slow path from a fast one from the
// outside, so they have to be present and plausible.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"log/slog"

	"github.com/akmikolas/mptp/internal/client"
	"github.com/akmikolas/mptp/internal/config"
	"github.com/akmikolas/mptp/internal/server"
)

// metricFamily scrapes every sample of one metric family and returns the
// values keyed by their label set, e.g. `id="1"`.
func metricFamily(t *testing.T, url, name string) map[string]float64 {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("fetch metrics: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	out := map[string]float64{}
	for _, line := range strings.Split(string(body), "\n") {
		if !strings.HasPrefix(line, name+"{") {
			continue
		}
		open := strings.Index(line, "{")
		close := strings.LastIndex(line, "}")
		if open < 0 || close < open {
			continue
		}
		labels := line[open+1 : close]
		value, err := strconv.ParseFloat(strings.TrimSpace(line[close+1:]), 64)
		if err != nil {
			t.Fatalf("parse metric %s: %v", line, err)
		}
		out[labels] = value
	}
	return out
}

func TestChannelRTTIsMeasuredAndExposed(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer target.Close()

	channelPort := freePort(t)
	listenerPort := freePort(t)
	metricsPort := freePort(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	srvCfg := &config.Server{
		ChannelListen:          fmt.Sprintf("127.0.0.1:%d", channelPort),
		Token:                  "e2e-token",
		PoolSize:               1,
		ProbeBytes:             1 << 20,
		ProbeTimeoutSeconds:    8,
		ProbeThresholdMbps:     1,
		QuickRejectMS:          2000,
		QueueTimeoutSeconds:    5,
		ReprobeIntervalSeconds: 1,
		MetricsListen:          fmt.Sprintf("127.0.0.1:%d", metricsPort),
		Listeners:              []config.Listener{{Name: "target", Listen: fmt.Sprintf("127.0.0.1:%d", listenerPort)}},
	}
	cliCfg := &config.Client{
		ServerAddr:         fmt.Sprintf("127.0.0.1:%d", channelPort),
		Token:              "e2e-token",
		PoolSize:           1,
		ReconnectBackoffMS: 100,
		DialTimeoutSeconds: 5,
		Proxies:            []config.Proxy{{Name: "target", Local: target.Listener.Addr().String()}},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go server.New(srvCfg, logger).Run(ctx)
	time.Sleep(100 * time.Millisecond)
	go client.New(cliCfg, logger).Run(ctx)

	base := fmt.Sprintf("http://127.0.0.1:%d/", listenerPort)
	deadline := time.Now().Add(10 * time.Second)
	up := false
	for time.Now().Before(deadline) {
		resp, err := http.Get(base)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				up = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !up {
		t.Fatal("tunnel did not come up")
	}

	metricsURL := fmt.Sprintf("http://127.0.0.1:%d/metrics", metricsPort)

	// The round-trip time must be measured, not guessed. A channel whose RTT
	// could not be measured is scored with the 200ms fallback, so a value
	// well below that proves the ping/pong exchange worked.
	var rtt float64
	found := false
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, v := range metricFamily(t, metricsURL, "mptp_channel_rtt_ms") {
			rtt = v
			found = true
		}
		if found && rtt < 100 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !found {
		t.Fatalf("metric mptp_channel_rtt_ms is missing:\n%s", scrape(t, metricsURL))
	}
	if rtt <= 0 {
		t.Fatalf("mptp_channel_rtt_ms = %v, want a positive round-trip time", rtt)
	}
	if rtt >= 100 {
		t.Fatalf("mptp_channel_rtt_ms = %v ms, want < 100ms: the round-trip time was not measured", rtt)
	}

	// The stream count must be exposed as well, otherwise the relay's load
	// distribution cannot be observed.
	streams := metricFamily(t, metricsURL, "mptp_channel_streams")
	if len(streams) == 0 {
		t.Fatalf("metric mptp_channel_streams is missing:\n%s", scrape(t, metricsURL))
	}
	for labels, v := range streams {
		if v < 0 {
			t.Fatalf("mptp_channel_streams{%s} = %v, want >= 0", labels, v)
		}
	}

	// The periodic re-check refreshes the round-trip time over a dedicated
	// smux stream. It has to succeed without breaking the tunnel.
	deadline = time.Now().Add(10 * time.Second)
	reprobes := 0.0
	for time.Now().Before(deadline) {
		reprobes = metricValue(t, metricsURL, "mptp_channel_reprobe_ok_total")
		if reprobes >= 1 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if reprobes < 1 {
		t.Fatalf("mptp_channel_reprobe_ok_total = %v, want >= 1: the re-check did not run", reprobes)
	}

	resp, err := http.Get(base)
	if err != nil {
		t.Fatalf("request after re-check: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status after re-check = %d, want 200", resp.StatusCode)
	}
}

// scrape returns the raw metrics body, used to report what was missing.
func scrape(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("fetch metrics: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

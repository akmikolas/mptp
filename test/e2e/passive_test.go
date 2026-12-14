package e2e_test

// Regression coverage for the passive rate measurement:
//
//   - a re-probe runs over the same raw conn as business traffic, so its
//     bytes have to be subtracted from the passive counter
//   - an idle channel must report its probe reading, not
//     probe_bytes / sample_window (0.84 Mbps for 1 MiB / 10 s)
//
// Without the subtraction the rate decays towards the probe floor while the
// channel sits idle. pickScore then prefers a channel that is actually busy
// (its rate comes from real traffic) over an idle one, which is the opposite
// of spreading concurrent streams over the pool.

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/akmikolas/mptp/internal/client"
	"github.com/akmikolas/mptp/internal/config"
	"github.com/akmikolas/mptp/internal/server"
)

func TestIdleChannelRateSurvivesReprobes(t *testing.T) {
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

	// Wait until the tunnel carries a request, so the channel exists and has
	// been admitted by its probe.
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

	// Let at least a couple of re-probes run (their interval is 1 s), then
	// take the reference reading. It is the probe rate of the channel.
	deadline = time.Now().Add(10 * time.Second)
	reprobes := 0.0
	for time.Now().Before(deadline) {
		reprobes = metricValue(t, metricsURL, "mptp_channel_reprobe_ok_total")
		if reprobes >= 3 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if reprobes < 3 {
		t.Fatalf("mptp_channel_reprobe_ok_total = %v, want >= 3", reprobes)
	}

	rateOf := func() float64 {
		t.Helper()
		rates := metricFamily(t, metricsURL, "mptp_channel_rate_mbps")
		if len(rates) == 0 {
			t.Fatalf("metric mptp_channel_rate_mbps is missing:\n%s", scrape(t, metricsURL))
		}
		for _, v := range rates {
			return v
		}
		return 0
	}

	initial := rateOf()
	if initial <= 0 {
		t.Fatalf("initial mptp_channel_rate_mbps = %v, want > 0", initial)
	}

	// The passive sampler ticks every 10 s. Wait for two ticks so the leaky
	// version would have decayed to 0.4^2 of the reading (plus the probe
	// floor), while the fixed one keeps the probe reading.
	time.Sleep(24 * time.Second)

	after := rateOf()
	if after < 0.5*initial {
		t.Fatalf("idle channel rate decayed from %.1f to %.1f Mbps over 24 s "+
			"without business traffic: re-probe bytes are counted as business traffic "+
			"(probe floor = probe_bytes / 10 s)", initial, after)
	}
}

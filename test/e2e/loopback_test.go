// Package e2e contains an end-to-end loopback test for mptp.
package e2e_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"log/slog"

	"github.com/akmikolas/mptp/internal/client"
	"github.com/akmikolas/mptp/internal/config"
	"github.com/akmikolas/mptp/internal/server"
)

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("freePort: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func waitHTTP(t *testing.T, url string) *http.Response {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			return resp
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", url)
	return nil
}

func TestLoopback(t *testing.T) {
	// Target service reachable from the client side.
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello from mptp target")
	}))
	defer target.Close()

	channelPort := freePort(t)
	listenerPort := freePort(t)
	metricsPort := freePort(t)
	token := "e2e-token"

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	srvCfg := &config.Server{
		ChannelListen:          fmt.Sprintf("127.0.0.1:%d", channelPort),
		Token:                  token,
		PoolSize:               2,
		ProbeBytes:             65536,
		ProbeTimeoutSeconds:    3,
		ProbeThresholdMbps:     1,
		QueueTimeoutSeconds:    5,
		ReprobeIntervalSeconds: 1,
		MetricsListen:          fmt.Sprintf("127.0.0.1:%d", metricsPort),
		Listeners:              []config.Listener{{Name: "target", Listen: fmt.Sprintf("127.0.0.1:%d", listenerPort)}},
	}
	cliCfg := &config.Client{
		ServerAddr:         fmt.Sprintf("127.0.0.1:%d", channelPort),
		Token:              token,
		PoolSize:           2,
		ReconnectBackoffMS: 100,
		DialTimeoutSeconds: 5,
		Proxies:            []config.Proxy{{Name: "target", Local: target.Listener.Addr().String()}},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := server.New(srvCfg, logger).Run(ctx); err != nil {
			t.Logf("server: %v", err)
		}
	}()
	time.Sleep(100 * time.Millisecond)
	go func() {
		defer wg.Done()
		if err := client.New(cliCfg, logger).Run(ctx); err != nil {
			t.Logf("client: %v", err)
		}
	}()

	base := fmt.Sprintf("http://127.0.0.1:%d/", listenerPort)
	resp := waitHTTP(t, base)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if string(body) != "hello from mptp target" {
		t.Fatalf("body = %q", body)
	}

	// Metrics endpoint must expose channel gauges and counters.
	metricsURL := fmt.Sprintf("http://127.0.0.1:%d/metrics", metricsPort)
	var metricsBody []byte
	var lastErr error
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(metricsURL)
		if err == nil {
			metricsBody, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
			if strings.Contains(string(metricsBody), "mptp_channels_healthy 2") {
				lastErr = nil
				break
			}
			lastErr = fmt.Errorf("body missing gauge: %q", string(metricsBody))
		} else {
			lastErr = err
		}
		time.Sleep(50 * time.Millisecond)
	}
	if lastErr != nil {
		t.Logf("metrics fetch error: %v", lastErr)
	}
	if !strings.Contains(string(metricsBody), "mptp_channels_healthy 2") {
		t.Fatalf("metrics missing channels gauge:\n%s", metricsBody)
	}
	for _, want := range []string{"mptp_channel_rate_mbps", "mptp_channel_accepted_total", "mptp_streams_active"} {
		if !strings.Contains(string(metricsBody), want) {
			t.Fatalf("metrics missing %s", want)
		}
	}

	// Let the periodic re-probe run at least once and ensure the tunnel still works.
	time.Sleep(2500 * time.Millisecond)
	resp2, err := http.Get(base)
	if err != nil {
		t.Fatalf("request after re-probe: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("status after re-probe = %d", resp2.StatusCode)
	}

	// Parallel requests exercise several smux streams.
	var pw sync.WaitGroup
	for i := 0; i < 8; i++ {
		pw.Add(1)
		go func() {
			defer pw.Done()
			r, err := http.Get(base)
			if err != nil {
				t.Errorf("parallel get: %v", err)
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			r.Body.Close()
			if r.StatusCode != http.StatusOK {
				t.Errorf("parallel status = %d", r.StatusCode)
			}
		}()
	}
	pw.Wait()

	cancel()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("server/client did not shut down in time")
	}
}

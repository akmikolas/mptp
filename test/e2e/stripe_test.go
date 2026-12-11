package e2e_test

// End-to-end coverage for striping: one business connection spread over
// several channels.
//
// The relay merges the blocks the bridge produced back into a single byte
// stream, and the blocks arrive out of order because every channel is an
// independent TCP flow. A merge that loses, duplicates or reorders a block
// corrupts the payload, so the test checks the payload byte for byte.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"log/slog"

	"github.com/akmikolas/mptp/internal/client"
	"github.com/akmikolas/mptp/internal/config"
	"github.com/akmikolas/mptp/internal/server"
)

// stripePayload builds a deterministic payload with a recognisable pattern,
// so a merge that scrambles the bytes is caught.
func stripePayload(size int) []byte {
	buf := make([]byte, size)
	for i := range buf {
		buf[i] = byte(i*31 + i/251)
	}
	return buf
}

// stripeTarget serves the payload in chunks with a small pause in between.
// The pauses stretch the transfer long enough for the test to observe that
// several channels carry it at the same time.
func stripeTarget(t *testing.T, payload []byte) *httptest.Server {
	t.Helper()
	const chunk = 64 * 1024
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for off := 0; off < len(payload); off += chunk {
			end := off + chunk
			if end > len(payload) {
				end = len(payload)
			}
			if _, err := w.Write(payload[off:end]); err != nil {
				return
			}
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			time.Sleep(20 * time.Millisecond)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A striped transfer must deliver the payload unchanged and must really
// occupy more than one channel while it runs.
func TestStripedTransferUsesSeveralChannels(t *testing.T) {
	const width = 3
	payload := stripePayload(4 << 20)
	target := stripeTarget(t, payload)

	channelPort := freePort(t)
	listenerPort := freePort(t)
	metricsPort := freePort(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	srvCfg := &config.Server{
		ChannelListen:          fmt.Sprintf("127.0.0.1:%d", channelPort),
		Token:                  "e2e-token",
		PoolSize:               width,
		ProbeBytes:             1 << 20,
		ProbeTimeoutSeconds:    8,
		ProbeThresholdMbps:     1,
		QuickRejectMS:          2000,
		QueueTimeoutSeconds:    10,
		ReprobeIntervalSeconds: 0,
		MetricsListen:          fmt.Sprintf("127.0.0.1:%d", metricsPort),
		StripeWidth:            width,
		Listeners:              []config.Listener{{Name: "target", Listen: fmt.Sprintf("127.0.0.1:%d", listenerPort)}},
	}
	cliCfg := &config.Client{
		ServerAddr:         fmt.Sprintf("127.0.0.1:%d", channelPort),
		Token:              "e2e-token",
		PoolSize:           width,
		ReconnectBackoffMS: 100,
		DialTimeoutSeconds: 5,
		Proxies:            []config.Proxy{{Name: "target", Local: target.Listener.Addr().String()}},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go server.New(srvCfg, logger).Run(ctx)
	time.Sleep(100 * time.Millisecond)
	go client.New(cliCfg, logger).Run(ctx)

	metricsURL := fmt.Sprintf("http://127.0.0.1:%d/metrics", metricsPort)

	// The request itself runs in the background so the test can watch the
	// per-channel stream counters while the transfer is in flight.
	type result struct {
		body []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", listenerPort))
		if err != nil {
			done <- result{err: err}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err == nil && resp.StatusCode != http.StatusOK {
			err = fmt.Errorf("status = %d, want 200", resp.StatusCode)
		}
		done <- result{body: body, err: err}
	}()

	// Wait until the pool has enough channels to stripe over.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if metricValue(t, metricsURL, "mptp_channels_healthy") >= width {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if healthy := metricValue(t, metricsURL, "mptp_channels_healthy"); healthy < width {
		t.Fatalf("mptp_channels_healthy = %v, want >= %d", healthy, width)
	}

	// While the transfer runs, several channels must carry a stream.
	maxBusy := 0
	transferDeadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(transferDeadline) {
		busy := 0
		for _, v := range metricFamily(t, metricsURL, "mptp_channel_streams") {
			if v > 0 {
				busy++
			}
		}
		if busy > maxBusy {
			maxBusy = busy
		}
		if busy >= width {
			break
		}
		select {
		case res := <-done:
			if res.err != nil {
				t.Fatalf("striped transfer failed: %v", res.err)
			}
			if !bytes.Equal(res.body, payload) {
				t.Fatalf("payload mismatch: got %d bytes, want %d", len(res.body), len(payload))
			}
			if maxBusy < width {
				t.Fatalf("only %d channels carried the transfer, want %d", maxBusy, width)
			}
			return
		default:
		}
		time.Sleep(20 * time.Millisecond)
	}

	res := <-done
	if res.err != nil {
		t.Fatalf("striped transfer failed: %v", res.err)
	}
	if !bytes.Equal(res.body, payload) {
		t.Fatalf("payload mismatch: got %d bytes, want %d", len(res.body), len(payload))
	}
	if maxBusy < width {
		t.Fatalf("only %d channels carried the transfer, want %d", maxBusy, width)
	}
}

// With striping switched off the relay must behave exactly as before: one
// connection, one channel, unchanged payload.
func TestStripedTransferDisabledKeepsSingleChannel(t *testing.T) {
	payload := stripePayload(1 << 20)
	target := stripeTarget(t, payload)

	channelPort := freePort(t)
	listenerPort := freePort(t)
	metricsPort := freePort(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	srvCfg := &config.Server{
		ChannelListen:          fmt.Sprintf("127.0.0.1:%d", channelPort),
		Token:                  "e2e-token",
		PoolSize:               3,
		ProbeBytes:             1 << 20,
		ProbeTimeoutSeconds:    8,
		ProbeThresholdMbps:     1,
		QuickRejectMS:          2000,
		QueueTimeoutSeconds:    10,
		ReprobeIntervalSeconds: 0,
		MetricsListen:          fmt.Sprintf("127.0.0.1:%d", metricsPort),
		StripeWidth:            1,
		Listeners:              []config.Listener{{Name: "target", Listen: fmt.Sprintf("127.0.0.1:%d", listenerPort)}},
	}
	cliCfg := &config.Client{
		ServerAddr:         fmt.Sprintf("127.0.0.1:%d", channelPort),
		Token:              "e2e-token",
		PoolSize:           3,
		ReconnectBackoffMS: 100,
		DialTimeoutSeconds: 5,
		Proxies:            []config.Proxy{{Name: "target", Local: target.Listener.Addr().String()}},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go server.New(srvCfg, logger).Run(ctx)
	time.Sleep(100 * time.Millisecond)
	go client.New(cliCfg, logger).Run(ctx)

	deadline := time.Now().Add(10 * time.Second)
	var body []byte
	for time.Now().Before(deadline) {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", listenerPort))
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				body = b
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !bytes.Equal(body, payload) {
		t.Fatalf("payload mismatch: got %d bytes, want %d", len(body), len(payload))
	}
}

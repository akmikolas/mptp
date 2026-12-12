package e2e_test

// Regression coverage for the probe handshake:
//   - a probe size the bridge cannot frame must never reach the wire
//   - a slow first chunk must drop the channel instead of admitting it

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"log/slog"

	"github.com/akmikolas/mptp/internal/client"
	"github.com/akmikolas/mptp/internal/config"
	"github.com/akmikolas/mptp/internal/protocol"
	"github.com/akmikolas/mptp/internal/server"
)

func metricValue(t *testing.T, url, name string) float64 {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("fetch metrics: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(line, name+" ") {
			v, err := strconv.ParseFloat(strings.TrimPrefix(line, name+" "), 64)
			if err != nil {
				t.Fatalf("parse metric %s: %v", name, err)
			}
			return v
		}
	}
	return 0
}

// A config assembled in code bypasses config.LoadServer and can therefore
// carry a probe size the bridge cannot frame. The relay must normalize it
// rather than hand the bridge a size that aborts the handshake.
func TestServerNormalizesIllegalProbeBytes(t *testing.T) {
	for _, probeBytes := range []int{700000, 2 * 1024 * 1024, 65536} {
		t.Run(fmt.Sprintf("%d", probeBytes), func(t *testing.T) {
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
				ProbeBytes:             probeBytes,
				ProbeTimeoutSeconds:    5,
				ProbeThresholdMbps:     1,
				QueueTimeoutSeconds:    5,
				ReprobeIntervalSeconds: 0,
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
			var body string
			for time.Now().Before(deadline) {
				resp, err := http.Get(base)
				if err == nil {
					b, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					if resp.StatusCode == http.StatusOK {
						body = string(b)
						break
					}
				}
				time.Sleep(50 * time.Millisecond)
			}
			if body != "ok" {
				t.Fatalf("tunnel did not come up for probe_bytes=%d (body=%q)", probeBytes, body)
			}

			accepted := metricValue(t, fmt.Sprintf("http://127.0.0.1:%d/metrics", metricsPort),
				"mptp_channel_accepted_total")
			if accepted < 1 {
				t.Fatalf("probe_bytes=%d: mptp_channel_accepted_total = %v, want >= 1", probeBytes, accepted)
			}
		})
	}
}

// A channel whose first probe chunk is slower than quick_reject_ms must be
// dropped. Admitting it would leave the bridge's remaining probe chunks in
// the stream, and those bytes would be parsed as smux frames once the
// connection is upgraded, poisoning the session.
//
// The threshold is deliberately low so that the rate derived from the single
// slow chunk would still clear it: the speed gate has to reject the channel
// on its own.
func TestSlowFirstChunkDropsChannel(t *testing.T) {
	const token = "e2e-token"
	channelPort := freePort(t)
	metricsPort := freePort(t)
	listenerPort := freePort(t)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srvCfg := &config.Server{
		ChannelListen:          fmt.Sprintf("127.0.0.1:%d", channelPort),
		Token:                  token,
		PoolSize:               2,
		ProbeBytes:             1 << 20,
		ProbeTimeoutSeconds:    8,
		ProbeThresholdMbps:     1,
		QuickRejectMS:          100,
		QueueTimeoutSeconds:    2,
		ReprobeIntervalSeconds: 0,
		MetricsListen:          fmt.Sprintf("127.0.0.1:%d", metricsPort),
		Listeners:              []config.Listener{{Name: "target", Listen: fmt.Sprintf("127.0.0.1:%d", listenerPort)}},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go server.New(srvCfg, logger).Run(ctx)
	time.Sleep(150 * time.Millisecond)

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", channelPort))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	nonce, err := protocol.NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.WriteFrame(conn, protocol.TypeHello, protocol.BuildHello(token, "", nonce)); err != nil {
		t.Fatal(err)
	}
	typ, _, err := protocol.ReadFrame(conn)
	if err != nil {
		t.Fatal(err)
	}
	if typ != protocol.TypeHelloOK {
		t.Fatalf("auth reply type = %d, want %d", typ, protocol.TypeHelloOK)
	}

	// The relay measures this channel's round-trip time before it probes the
	// throughput, so it sends a PING first and expects a PONG with the very
	// same payload. Answer it, then the PROBE frame follows.
	typ, pingPayload, err := protocol.ReadFrame(conn)
	if err != nil {
		t.Fatal(err)
	}
	if typ != protocol.TypePing {
		t.Fatalf("expected PING, got type %d", typ)
	}
	if len(pingPayload) == 0 {
		t.Fatal("relay sent an empty PING payload")
	}
	if err := protocol.WriteFrame(conn, protocol.TypePong, pingPayload); err != nil {
		t.Fatalf("write pong: %v", err)
	}

	typ, payload, err := protocol.ReadFrame(conn)
	if err != nil {
		t.Fatal(err)
	}
	if typ != protocol.TypeProbe {
		t.Fatalf("expected PROBE, got type %d", typ)
	}
	n := int(payload[0]) | int(payload[1])<<8 | int(payload[2])<<16 | int(payload[3])<<24
	if normalized, _ := protocol.NormalizeProbeSize(n); normalized != n {
		t.Fatalf("relay sent a probe size the bridge cannot frame: %d", n)
	}

	chunk := protocol.ProbeChunkSize
	chunkData := make([]byte, chunk)
	for i := range chunkData {
		chunkData[i] = 'P'
	}

	// Stall past quick_reject_ms before the first chunk.
	time.Sleep(400 * time.Millisecond)
	if err := protocol.WriteFrame(conn, protocol.TypeProbeAck, chunkData); err != nil {
		t.Fatalf("write probe ack: %v", err)
	}

	// The relay must close the connection. If it stays open, the channel was
	// admitted and the leftover probe chunks would corrupt the smux session.
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _, err = protocol.ReadFrame(conn)
	if err == nil {
		t.Fatal("relay kept the channel after a slow first chunk")
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		t.Fatalf("relay kept the connection open after a slow first chunk: %v", err)
	}

	// The channel must be counted as slow-dropped, never as accepted.
	metricsURL := fmt.Sprintf("http://127.0.0.1:%d/metrics", metricsPort)
	deadline := time.Now().Add(3 * time.Second)
	var slowDropped, accepted float64
	for time.Now().Before(deadline) {
		slowDropped = metricValue(t, metricsURL, "mptp_channel_slow_dropped_total")
		accepted = metricValue(t, metricsURL, "mptp_channel_accepted_total")
		if slowDropped >= 1 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if slowDropped < 1 {
		t.Fatalf("mptp_channel_slow_dropped_total = %v, want >= 1", slowDropped)
	}
	if accepted != 0 {
		t.Fatalf("mptp_channel_accepted_total = %v, want 0: a slow channel must not be admitted", accepted)
	}
}

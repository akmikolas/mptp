// Command bench reproduces the situation mptp exists for.
//
// The home ISP does not limit the link, it limits every identifiable
// long-lived flow: one encrypted connection is squeezed to a few megabits no
// matter how fast the line is. A tunnel that rides a single connection
// therefore stays slow, while a tunnel that spreads the traffic over several
// connections collects several allowances.
//
// The benchmark reproduces that with a proxy that throttles every connection
// on its own, and measures what the different shapes of mptp achieve over it:
//
//	one connection       the frp shape: one flow, one allowance
//	one connection + transport   the same, but the channel is REALITY encrypted
//	many channels        the pool is bigger, but one user connection still
//	                     rides a single channel, so it still gets one allowance
//	striped              one user connection is spread over many channels, so
//	                     it collects many allowances
//
// The last two differ only in stripe_width, and the gap between them is what
// the striping buys.
//
//	go run ./test/bench
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/akmikolas/mptp/internal/client"
	"github.com/akmikolas/mptp/internal/config"
	"github.com/akmikolas/mptp/internal/server"
	"github.com/akmikolas/mptp/internal/transport"
)

var (
	throttleMbps = flag.Float64("throttle", 3, "megabits per second that every connection is limited to")
	payloadMB    = flag.Int("mb", 4, "size of the transferred payload in megabytes")
	poolSize     = flag.Int("pool", 8, "number of channels in the pool")
	rounds       = flag.Int("rounds", 2, "how often a scenario is measured")
)

func main() {
	flag.Parse()

	scenarios := []scenario{
		{name: "single connection (frp style, no transport)", pool: 1, stripe: 1},
		{name: "single connection + embedded REALITY transport", pool: 1, stripe: 1, transport: true},
		{name: "many channels + embedded transport (no striping)", pool: *poolSize, stripe: 1, transport: true},
		{name: "striping + embedded transport", pool: *poolSize, stripe: *poolSize, transport: true},
		{name: "many channels + embedded transport (8 concurrent)", pool: *poolSize, stripe: 1, transport: true, concurrent: *poolSize},
	}

	fmt.Printf("per-connection limit %.1f Mbps, payload %d MB, channel pool %d\n\n",
		*throttleMbps, *payloadMB, *poolSize)
	fmt.Printf("%-32s %10s %12s %10s\n", "scenario", "throughput", "channel RTT", "setup s")
	fmt.Println(strings.Repeat("-", 68))

	for _, sc := range scenarios {
		res := sc.run()
		fmt.Printf("%-32s %10.1f %12s %10.1f\n", sc.name, res.mbps, res.rtt, res.setup)
	}
}

// scenario is one shape of the tunnel.
type scenario struct {
	name      string
	pool      int
	stripe    int
	transport bool

	// concurrent is how many user connections run at the same time. One
	// connection rides one channel, so several of them spread over the pool
	// and collect several allowances without any striping.
	concurrent int
}

type result struct {
	mbps  float64
	rtt   string
	setup float64
}

func (s scenario) run() result {
	// The site the relay borrows its TLS handshake from. A local server
	// keeps the benchmark independent of the internet.
	dest := localTLS()

	payload := make([]byte, *payloadMB*1024*1024)
	if _, err := rand.Read(payload); err != nil {
		log.Fatal(err)
	}
	target := startTarget(payload)

	channelPort := freePort()
	metricsPort := freePort()
	listenerPort := freePort()

	srvCfg := &config.Server{
		ChannelListen:       fmt.Sprintf("127.0.0.1:%d", channelPort),
		Token:               "bench-token",
		PoolSize:            s.pool,
		ProbeBytes:          1 << 20,
		ProbeTimeoutSeconds: 30,
		// The throttled channels must not be discarded as slow: the whole
		// point is to measure what a slow channel can carry.
		ProbeThresholdMbps:     0.5,
		QuickRejectMS:          5000,
		QueueTimeoutSeconds:    60,
		ReprobeIntervalSeconds: 0,
		ReprobeDisabled:        true,
		MetricsListen:          fmt.Sprintf("127.0.0.1:%d", metricsPort),
		StripeWidth:            s.stripe,
		Listeners: []config.Listener{{
			Name:   "bench",
			Listen: fmt.Sprintf("127.0.0.1:%d", listenerPort),
		}},
	}
	cliCfg := &config.Client{
		Token:              "bench-token",
		PoolSize:           s.pool,
		DialTimeoutSeconds: 10,
		ReconnectBackoffMS: 200,
		StaggerMS:          50,
		Proxies: []config.Proxy{{
			Name:  "bench",
			Local: target,
		}},
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The throttling proxy stands between the bridge and the relay. Every
	// connection it carries gets its own allowance, the way the home ISP
	// treats every identifiable long-lived flow.
	if s.transport {
		priv, pub, err := transport.GenerateKeyPair()
		if err != nil {
			log.Fatal(err)
		}
		shortID, err := transport.GenerateShortID()
		if err != nil {
			log.Fatal(err)
		}
		uuid := config.UUIDFromToken(srvCfg.Token)

		relayTransport, err := transport.NewServer(&transport.Config{
			Type:        transport.TypeReality,
			Listen:      fmt.Sprintf("127.0.0.1:%d", freePort()),
			ServerName:  "example.com",
			Dest:        dest,
			PrivateKey:  priv,
			ShortID:     shortID,
			Fingerprint: transport.DefaultFingerprint,
			UUID:        uuid,
		}, srvCfg.ChannelListen)
		if err != nil {
			log.Fatalf("%s: relay transport: %v", s.name, err)
		}
		defer relayTransport.Close()

		proxyAddr := startThrottleProxy(relayTransport.Addr(), *throttleMbps)

		cliCfg.ServerAddr = proxyAddr
		cliCfg.Transport = config.Transport{
			Type:        transport.TypeReality,
			ServerName:  "example.com",
			PublicKey:   pub,
			ShortID:     shortID,
			Fingerprint: transport.DefaultFingerprint,
			Target:      srvCfg.ChannelListen,
		}

		bridgeTransport, err := transport.NewClient(&transport.Config{
			Type:        transport.TypeReality,
			Address:     proxyAddr,
			ServerName:  "example.com",
			PublicKey:   pub,
			ShortID:     shortID,
			Fingerprint: transport.DefaultFingerprint,
			UUID:        uuid,
		}, cliCfg.Transport.Target)
		if err != nil {
			log.Fatalf("%s: bridge transport: %v", s.name, err)
		}
		defer bridgeTransport.Close()
		cliCfg.Socks5 = bridgeTransport.Addr()
		cliCfg.TunnelTarget = cliCfg.Transport.Target
	} else {
		// Without a transport the bridge dials the relay's channel listener
		// directly, so the proxy sits in front of that.
		proxyAddr := startThrottleProxy(srvCfg.ChannelListen, *throttleMbps)
		cliCfg.ServerAddr = proxyAddr
	}

	go func() {
		if err := server.New(srvCfg, logger).Run(ctx); err != nil && ctx.Err() == nil {
			log.Printf("relay: %v", err)
		}
	}()
	go func() {
		if err := client.New(cliCfg, logger).Run(ctx); err != nil && ctx.Err() == nil {
			log.Printf("bridge: %v", err)
		}
	}()

	url := fmt.Sprintf("http://127.0.0.1:%d/bench", listenerPort)

	// The first request has to establish the channels, so the time it takes
	// is reported separately from the throughput.
	setupStart := time.Now()
	var setup float64
	deadline := time.Now().Add(120 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && len(body) == len(payload) {
				setup = time.Since(setupStart).Seconds()
				ready = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		log.Fatalf("%s: the tunnel did not come up", s.name)
	}

	// The measurement itself. The best round is reported: the others carry
	// the noise of the machine.
	best := 0.0
	for i := 0; i < *rounds; i++ {
		n, secs := s.transfer(url)
		if mbps := float64(n) * 8 / 1e6 / secs; mbps > best {
			best = mbps
		}
	}

	return result{
		mbps:  best,
		rtt:   readRTT(fmt.Sprintf("http://127.0.0.1:%d/metrics", metricsPort)),
		setup: setup,
	}
}

// transfer moves the payload through the tunnel and returns how many bytes
// arrived and how long that took.
//
// With several connections at the same time they spread over the channel
// pool, so the numbers are the aggregate of the pool.
func (s scenario) transfer(url string) (int64, float64) {
	workers := s.concurrent
	if workers < 1 {
		workers = 1
	}
	var wg sync.WaitGroup
	var total int64
	var mu sync.Mutex
	start := time.Now()
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Get(url)
			if err != nil {
				return
			}
			n, _ := io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			mu.Lock()
			total += n
			mu.Unlock()
		}()
	}
	wg.Wait()
	return total, time.Since(start).Seconds()
}

// startThrottleProxy forwards TCP connections and limits each of them on its
// own.
//
// This is what the home ISP does to an encrypted long-lived flow: the line is
// fast, but the flow is not, and every flow gets its own allowance.
func startThrottleProxy(target string, mbps float64) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	bytesPerSec := int64(mbps * 1e6 / 8)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer up.Close()
				lim := newLimiter(bytesPerSec)
				var wg sync.WaitGroup
				wg.Add(2)
				go func() { defer wg.Done(); copyLimited(up, conn, lim) }()
				go func() { defer wg.Done(); copyLimited(conn, up, lim) }()
				wg.Wait()
			}()
		}
	}()
	return ln.Addr().String()
}

// copyLimited copies from src to dst, letting no more than the limiter's
// rate through.
func copyLimited(dst io.Writer, src io.Reader, l *limiter) {
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if wait := l.reserve(n); wait > 0 {
				time.Sleep(wait)
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// limiter is a token bucket over one connection.
type limiter struct {
	mu       sync.Mutex
	tokens   float64
	capacity float64
	rate     float64
	last     time.Time
}

func newLimiter(bytesPerSec int64) *limiter {
	rate := float64(bytesPerSec)
	return &limiter{
		tokens:   rate,
		capacity: rate / 2,
		rate:     rate,
		last:     time.Now(),
	}
}

// reserve takes n bytes from the bucket and returns how long the caller has
// to wait for them.
func (l *limiter) reserve(n int) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	l.tokens += now.Sub(l.last).Seconds() * l.rate
	l.last = now
	if l.tokens > l.capacity {
		l.tokens = l.capacity
	}
	l.tokens -= float64(n)
	if l.tokens >= 0 {
		return 0
	}
	return time.Duration(-l.tokens / l.rate * float64(time.Second))
}

// startTarget serves the payload.
func startTarget(payload []byte) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/bench", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	return ln.Addr().String()
}

// localTLS is the site the relay borrows its handshake from.
func localTLS() string {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		log.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "example.com"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		DNSNames:              []string{"example.com"},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		log.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	})
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()
	return ln.Addr().String()
}

// readRTT reads the median per channel round trip time from the metrics.
func readRTT(metricsURL string) string {
	resp, err := http.Get(metricsURL)
	if err != nil {
		return "-"
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "-"
	}
	var values []float64
	for _, line := range strings.Split(string(body), "\n") {
		if !strings.HasPrefix(line, "mptp_channel_rtt_ms{") {
			continue
		}
		idx := strings.LastIndex(line, " ")
		if idx < 0 {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(line[idx+1:]), 64)
		if err == nil {
			values = append(values, v)
		}
	}
	if len(values) == 0 {
		return "-"
	}
	sort.Float64s(values)
	return fmt.Sprintf("%.1f ms", values[len(values)/2])
}

// freePort returns a port that is free right now.
func freePort() int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

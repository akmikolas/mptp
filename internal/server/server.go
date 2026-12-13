// Package server implements the mptp HK-side relay.
//
// It accepts channel connections from home bridges, probes each channel's
// throughput, keeps the fast ones in a pool, periodically re-probes idle
// channels, and forwards user connections arriving on its listeners to the
// home side over the least-loaded healthy channel.
package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xtaci/smux"

	"github.com/akmikolas/mptp/internal/config"
	"github.com/akmikolas/mptp/internal/metrics"
	"github.com/akmikolas/mptp/internal/protocol"
)

// ErrNoChannel is returned when no healthy channel is available in time.
var ErrNoChannel = errors.New("mptp: no healthy channel available")

// errProbeQuickReject marks a channel that failed the first-chunk speed gate.
//
// Such a channel is never reused. The bridge keeps sending the remaining
// probe chunks after the relay stops reading, and those leftover bytes would
// be parsed as smux frames once the connection is upgraded, poisoning the
// session. The connection has to be closed instead.
var errProbeQuickReject = errors.New("mptp: probe rejected on first chunk")

// errBadPong marks a latency answer that does not belong to the ping the
// relay sent: a pong with a foreign payload, or a stream command that was
// not answered with "PONG". The channel is dropped in that case, the relay
// cannot tell whether the stream is still in sync.
var errBadPong = errors.New("mptp: bad pong")

const (
	channelHandshakeTimeout = 10 * time.Second

	// pingNonceLen is the length of the random payload carried by a PING
	// frame. The bridge has to echo it verbatim, which lets the relay tell
	// the answer to its own ping apart from a stale or forged one.
	pingNonceLen = 8
)

// Channel is one accepted bridge connection carrying an smux session.
type Channel struct {
	id    uint64

	// clientID 是这条通道属于哪台 bridge。
	//
	// 一个 relay 可以同时服务多个 bridge，每条业务的流量必须落到
	// "提供这个 proxy 的那台机器"的通道上，所以选路时先按它过滤。
	clientID string

	conn  net.Conn
	sess  *smux.Session
	rates atomic.Uint64 // math.Float64bits of the last measured Mbps
	rtt   atomic.Int64  // last measured round-trip time in nanoseconds

	streams atomic.Int32
	closed  atomic.Bool
	probing atomic.Bool

	// 被动测速：统计真实业务流量。
	//
	// 合成探测在小探测包上不可信——整个包能被 smux 的接收缓冲区吞掉
	// （MaxStreamBuffer 4 MiB vs 探测 1 MiB），tailRate() 算出的
	// tailElapsed 趋近 0，速率虚高且无规律。被动测速统计的是真实负载的
	// 字节数除以真实耗时，没有这个问题。
	//
	// 计数放在 smux 之下的原始 conn 上（见 countingConn），这样 plain 和
	// striped 两条数据路径都覆盖得到，不用在两个地方各加一次。
	counter     *byteCounter
	passiveMbps atomic.Uint64 // math.Float64bits，最近一次被动算出的 Mbps
	passiveAt   atomic.Int64  // 最近一次被动更新的 unix nano
}

// byteCounter 统计一条通道上真实经过的字节数。
type byteCounter struct {
	rx atomic.Uint64 // 从隧道读出（桥侧 → 用户）
	tx atomic.Uint64 // 写入隧道（用户 → 桥侧）
}

// countingConn 在 smux 之下统计字节数。
//
// 放在这一层而不是 io.Copy 那一层，是因为条带化把一条业务连接拆到了多条
// 通道上，如果按 stream 计数，每条通道只能看到自己那一份，算出来的不是
// 通道的真实吞吐。原始 conn 上的字节数才是。
type countingConn struct {
	net.Conn
	c *byteCounter
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.c.rx.Add(uint64(n))
	return n, err
}

func (c *countingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.c.tx.Add(uint64(n))
	return n, err
}
// passiveTTL 是被动速率的最长有效期。
//
// 超过这个时间没有业务流量，被动速率就不能代表通道当前的能力了
// （通道可能已经退化），此时退回合成探测的读数。
const passiveTTL = 90 * time.Second

// SetRateMbps stores the last measured throughput.
func (c *Channel) SetRateMbps(v float64) { c.rates.Store(math.Float64bits(v)) }

// RateMbps returns the throughput used for routing.
//
// 优先用被动测速——它统计真实业务流量，不受 smux 接收缓冲区影响。
// 只有在这个通道最近没有业务流量（被动速率过期）时，才退回合成探测的数字。
func (c *Channel) RateMbps() float64 {
	if time.Since(time.Unix(0, c.passiveAt.Load())) < passiveTTL {
		if v := math.Float64frombits(c.passiveMbps.Load()); v > 0 {
			return v
		}
	}
	return math.Float64frombits(c.rates.Load())
}

// SetRTT stores the last measured round-trip time.
func (c *Channel) SetRTT(d time.Duration) { c.rtt.Store(int64(d)) }

// RTT returns the last measured round-trip time.
//
// Zero means "never measured"; pickScore substitutes fallbackRTT for it, so
// an unmeasured channel is still usable, it is just scored with a
// conservative latency.
func (c *Channel) RTT() time.Duration { return time.Duration(c.rtt.Load()) }

// Server is the relay.
type Server struct {
	cfg *config.Server
	log *slog.Logger
	seq atomic.Uint64

	mu        sync.Mutex
	chans     []*Channel
	listeners []net.Listener

	// notify is closed and replaced whenever the channel set changes.
	// pick() waits on it instead of polling, so a channel that shows up is
	// used immediately instead of up to one poll interval later.
	notify chan struct{}

	// probeMu serializes throughput probes so concurrent channels do not
	// compete for the same uplink (which would make every channel look slow).
	probeMu sync.Mutex

	// transferIDs hands out the identifiers of the striped transfers.
	transferIDs *transferIDs

	m *metrics.Registry

	channelAccepted    *atomic.Uint64
	channelSlowDropped *atomic.Uint64
	channelReprobeOK   *atomic.Uint64
	channelReprobeBad  *atomic.Uint64
	userConns          *atomic.Uint64
	userRejected       *atomic.Uint64
	stripedTransfers   *atomic.Uint64
}

// New creates a Server.
func New(cfg *config.Server, log *slog.Logger) *Server {
	cfg.ApplyDefaults()
	s := &Server{cfg: cfg, log: log, notify: make(chan struct{}), transferIDs: newTransferIDs()}
	s.m = metrics.New(s.snapshot)
	s.channelAccepted = s.m.Counter("mptp_channel_accepted_total")
	s.channelSlowDropped = s.m.Counter("mptp_channel_slow_dropped_total")
	s.channelReprobeOK = s.m.Counter("mptp_channel_reprobe_ok_total")
	s.channelReprobeBad = s.m.Counter("mptp_channel_reprobe_slow_dropped_total")
	s.userConns = s.m.Counter("mptp_user_conns_total")
	s.userRejected = s.m.Counter("mptp_user_conns_rejected_total")
	s.stripedTransfers = s.m.Counter("mptp_striped_transfers_total")
	// The configured stripe width is exported so that an operator can see
	// from the metrics alone whether striping is switched on: a width of 1
	// means every connection rides a single channel.
	s.m.Gauge("mptp_stripe_width").Store(int64(cfg.StripeWidth))
	return s
}

// Run starts the channel listener, proxy listeners, metrics endpoint and the
// periodic channel re-probe loop, blocking until ctx is cancelled.
func (s *Server) Run(ctx context.Context) error {
	chLn, err := net.Listen("tcp", s.cfg.ChannelListen)
	if err != nil {
		return fmt.Errorf("listen channel %s: %w", s.cfg.ChannelListen, err)
	}
	s.trackListener(chLn)
	s.log.Info("channel listener ready", "addr", chLn.Addr().String(), "pool_size", s.cfg.PoolSize)

	go func() {
		for {
			conn, err := chLn.Accept()
			if err != nil {
				return
			}
			// Nagle's algorithm would hold back every small write until
			// the previous one is acknowledged, which costs a full
			// round trip on a link that is far away. The frames are
			// small and frequent, so they must go out as they are.
			protocol.SetNoDelay(conn)
			go s.handleChannel(ctx, conn)
		}
	}()

	for _, l := range s.cfg.Listeners {
		ln, err := net.Listen("tcp", l.Listen)
		if err != nil {
			return fmt.Errorf("listen %s (%s): %w", l.Name, l.Listen, err)
		}
		s.trackListener(ln)
		s.log.Info("proxy listener ready", "name", l.Name, "addr", ln.Addr().String())
		name := l.Name
		clientID := l.Client
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go s.handleUserConn(name, clientID, conn)
			}
		}()
	}

	if s.cfg.MetricsListen != "" {
		mux := http.NewServeMux()
		mux.Handle("/metrics", s.m.Handler())
		go func() {
			s.log.Info("metrics listener ready", "addr", s.cfg.MetricsListen)
			if err := http.ListenAndServe(s.cfg.MetricsListen, mux); err != nil {
				s.log.Warn("metrics server stopped", "err", err)
			}
		}()
	}

	go s.reprobeLoop(ctx)
	go s.passiveLoop(ctx)

	<-ctx.Done()
	s.log.Info("shutting down")
	s.closeListeners()
	s.closeAllChannels()
	return nil
}

func (s *Server) trackListener(ln net.Listener) {
	s.mu.Lock()
	s.listeners = append(s.listeners, ln)
	s.mu.Unlock()
}

func (s *Server) closeListeners() {
	s.mu.Lock()
	lns := append([]net.Listener(nil), s.listeners...)
	s.listeners = nil
	s.mu.Unlock()
	for _, ln := range lns {
		_ = ln.Close()
	}
}

// ---------------------------------------------------------------- channels

func (s *Server) handleChannel(ctx context.Context, conn net.Conn) {
	remote := conn.RemoteAddr().String()
	conn.SetDeadline(time.Now().Add(channelHandshakeTimeout))

	typ, payload, err := protocol.ReadFrame(conn)
	if err != nil || typ != protocol.TypeHello {
		conn.Close()
		return
	}
	clientID, _, ok := protocol.VerifyHello(s.cfg.Token, payload)
	if !ok {
		_ = protocol.WriteFrame(conn, protocol.TypeAuthErr, []byte("bad token"))
		conn.Close()
		s.log.Warn("channel auth failed", "peer", remote)
		return
	}
	if err := protocol.WriteFrame(conn, protocol.TypeHelloOK, nil); err != nil {
		conn.Close()
		return
	}

	rateMbps, rtt, err := s.probe(conn)
	if err != nil {
		if errors.Is(err, errProbeQuickReject) {
			s.channelSlowDropped.Add(1)
			s.log.Warn("channel too slow, dropping",
				"peer", remote, "quick_reject_ms", s.cfg.QuickRejectMS)
		}
		conn.Close()
		return
	}
	if rateMbps < s.cfg.ProbeThresholdMbps {
		s.channelSlowDropped.Add(1)
		s.log.Warn("channel too slow, dropping",
			"peer", remote, "rate_mbps", fmt.Sprintf("%.1f", rateMbps),
			"threshold_mbps", s.cfg.ProbeThresholdMbps)
		conn.Close()
		return
	}
	_ = conn.SetDeadline(time.Time{})

	counter := &byteCounter{}
	sess, err := smux.Server(&countingConn{Conn: conn, c: counter}, smuxConfig())
	if err != nil {
		conn.Close()
		return
	}
	ch := &Channel{id: s.seq.Add(1), clientID: clientID, conn: conn, sess: sess, counter: counter}
	ch.SetRateMbps(rateMbps)
	// 被动速率用探测值打底：通道空闲时没有业务流量可以统计，此时
	// RateMbps 应当回到探测的读数，而不是 0（0 会让 pickScore 判成 +Inf，
	// 空闲通道永远选不上）。
	ch.passiveMbps.Store(math.Float64bits(rateMbps))
	ch.passiveAt.Store(time.Now().UnixNano())
	if rtt <= 0 {
		// The bridge did not answer the ping, so the round-trip time is
		// unknown. The channel is still good, it is just scored with the
		// conservative fallback instead of a measured value.
		rtt = fallbackRTT
	}
	ch.SetRTT(rtt)
	s.addChannel(ch)
	s.channelAccepted.Add(1)
	s.log.Info("channel accepted", "id", ch.id, "peer", remote,
		"rate_mbps", fmt.Sprintf("%.1f", rateMbps), "pool", s.poolSize())

	go func() {
		<-sess.CloseChan()
		ch.closed.Store(true)
		s.removeChannel(ch)
		conn.Close()
		s.log.Info("channel closed", "id", ch.id, "pool", s.poolSize())
	}()
}

// probe measures a channel's throughput by asking the bridge to echo
// probe_bytes in 256KB chunks. Only the tail half is measured so that TCP
// slow start does not make every channel look slow. Slow channels are
// rejected as soon as the first chunk takes longer than quick_reject_ms.
//
// The probe also measures the round-trip time of the channel. A PING frame
// carrying a random nonce is written right before the PROBE frame, and both
// frames go out back to back, so the PONG costs no extra round trip. A
// bridge that does not answer the PING is not an error: the returned RTT is
// then zero and the caller falls back to fallbackRTT.
func (s *Server) probe(conn net.Conn) (float64, time.Duration, error) {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()

	n, chunks := protocol.NormalizeProbeSize(s.cfg.ProbeBytes)
	chunk := protocol.ProbeChunkSize
	hdr := make([]byte, 4)
	binary.LittleEndian.PutUint32(hdr, uint32(n))

	// One deadline covers both writes and the whole read-back.
	if err := conn.SetDeadline(time.Now().Add(s.cfg.ProbeTimeout())); err != nil {
		return 0, 0, err
	}

	nonce := make([]byte, pingNonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return 0, 0, err
	}
	// The ping and the probe go out together, in one write. Writing them
	// one after another lets Nagle's algorithm hold the second one back
	// until the first is acknowledged, and that is a whole round trip on
	// a link that is far away: the bridge would not even see the ping
	// until the round trip is over, and the measured round trip would
	// come out twice as high as the link really is.
	pingAt := time.Now()
	start := pingAt
	if err := protocol.WriteFrames(conn,
		protocol.Frame{Type: protocol.TypePing, Payload: nonce},
		protocol.Frame{Type: protocol.TypeProbe, Payload: hdr},
	); err != nil {
		return 0, 0, err
	}

	var rtt time.Duration
	arrivals := make([]time.Time, 0, chunks)
	// The loop counts the chunks that arrived, not the frames that were
	// read: a pong may be interleaved with them and must not eat a chunk
	// slot.
	for len(arrivals) < chunks {
		typ, payload, err := protocol.ReadFrame(conn)
		if err != nil {
			return 0, 0, err
		}
		if typ == protocol.TypePong {
			if !bytes.Equal(payload, nonce) {
				// The answer does not belong to our ping: the stream is
				// out of sync and cannot be trusted any more.
				return 0, 0, fmt.Errorf("%w: payload does not match the ping nonce", errBadPong)
			}
			if len(arrivals) == 0 {
				// Only a pong that arrives before the first chunk is a
				// round-trip measurement. A late pong would measure the
				// probe instead of the round trip.
				rtt = time.Since(pingAt)
			}
			continue
		}
		if typ != protocol.TypeProbeAck && typ != protocol.TypeProbe {
			return 0, 0, fmt.Errorf("unexpected probe reply (type=%d len=%d)", typ, len(payload))
		}
		if len(payload) != chunk {
			return 0, 0, fmt.Errorf("unexpected probe reply (type=%d len=%d)", typ, len(payload))
		}
		arrivals = append(arrivals, time.Now())
		if len(arrivals) == 1 {
			first := arrivals[0].Sub(start).Seconds()
			if first > s.cfg.QuickReject().Seconds() {
				// Clearly too slow: stop reading and drop the channel. We must
				// not fall through to the smux upgrade, because the bridge is
				// still sending the remaining probe chunks and those bytes
				// would be parsed as smux frames.
				return 0, 0, fmt.Errorf("%w: first chunk took %.0fms (limit %dms)",
					errProbeQuickReject, first*1000, s.cfg.QuickRejectMS)
			}
		}
	}
	return tailRate(arrivals, chunk), rtt, nil
}

// tailRate computes the throughput of the second half of the probe.
func tailRate(arrivals []time.Time, chunk int) float64 {
	chunks := len(arrivals)
	if chunks < 2 {
		// A tail needs at least two samples.
		return 0
	}
	mid := chunks / 2
	tailBytes := float64((chunks - mid) * chunk)
	tailElapsed := arrivals[chunks-1].Sub(arrivals[mid-1]).Seconds()
	if tailElapsed <= 0 {
		return 0
	}
	return tailBytes * 8 / tailElapsed / 1e6
}

func (s *Server) addChannel(ch *Channel) {
	s.mu.Lock()
	// The pool has a size limit. A channel that arrives when the pool is
	// full only earns a place if it is faster than the worst channel that
	// is already in it. Without the limit the pool would grow with every
	// reconnect of the bridge, and the channels of the previous round
	// would stay in it: the relay would then hand out channels that are
	// already gone.
	//
	// The limit is per client, not global: one relay serves several
	// bridges, and each of them opens pool_size channels of its own. A
	// global limit would let the first bridge that connects take the
	// whole pool and starve the others.
	if max := s.cfg.PoolSize; max > 0 && s.clientChannelCountLocked(ch.clientID) >= max {
		// The pool is full. The new channel is dropped, not swapped for
		// one that is already in the pool: the channels in the pool carry
		// live traffic, and dropping one of them would make the bridge
		// reconnect, which would bring another channel that is dropped
		// in turn. The bridge opens as many channels as the pool holds,
		// so a full pool means the channels in it are the ones the
		// bridge wants.
		s.mu.Unlock()
		s.dropChannel(ch, "pool is full")
		return
	}
	s.chans = append(s.chans, ch)
	s.broadcastLocked()
	s.mu.Unlock()
}

// clientChannelCountLocked returns how many channels the given client
// currently has in the pool.
//
// The caller must hold s.mu.
func (s *Server) clientChannelCountLocked(clientID string) int {
	n := 0
	for _, ch := range s.chans {
		if ch.clientID == clientID {
			n++
		}
	}
	return n
}

// worstLocked returns the channel with the lowest rate, or nil when the
// pool is empty.
//
// The caller must hold s.mu.
func (s *Server) worstLocked() *Channel {
	var worst *Channel
	for _, ch := range s.chans {
		if ch.closed.Load() {
			continue
		}
		if worst == nil || ch.RateMbps() < worst.RateMbps() {
			worst = ch
		}
	}
	return worst
}

// removeChannelLocked removes a channel from the pool. The caller must hold
// s.mu.
func (s *Server) removeChannelLocked(ch *Channel) {
	out := s.chans[:0]
	for _, c := range s.chans {
		if c != ch {
			out = append(out, c)
		}
	}
	s.chans = out
}

func (s *Server) removeChannel(ch *Channel) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeChannelLocked(ch)
	s.broadcastLocked()
}

func (s *Server) closeAllChannels() {
	s.mu.Lock()
	chans := append([]*Channel(nil), s.chans...)
	s.chans = nil
	s.broadcastLocked()
	s.mu.Unlock()
	for _, ch := range chans {
		ch.closed.Store(true)
		_ = ch.sess.Close()
	}
}

// broadcastLocked wakes up every goroutine waiting in pick().
//
// The current notify channel is closed and replaced: waiters that already
// captured the old channel see the close and rescan the pool, waiters that
// start later capture the fresh channel. The caller must hold s.mu, so the
// wakeup can never be lost: a change that happens after a waiter released
// the lock closes exactly the channel that waiter is waiting on.
func (s *Server) broadcastLocked() {
	close(s.notify)
	s.notify = make(chan struct{})
}

func (s *Server) poolSize() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, ch := range s.chans {
		if !ch.closed.Load() {
			n++
		}
	}
	return n
}

// dropChannel removes a channel from the pool and closes its session so the
// bridge reconnects and re-rolls the dice.
func (s *Server) dropChannel(ch *Channel, reason string) {
	if ch.closed.Swap(true) {
		return
	}
	s.removeChannel(ch)
	if ch.sess != nil {
		_ = ch.sess.Close()
	}
	s.log.Warn("channel dropped", "id", ch.id, "reason", reason, "pool", s.poolSize())
}

// maxChannelAttempts is how often a user connection tries another channel
// when the one it got turns out to be dead.
const maxChannelAttempts = 3

// openStream picks a channel and opens a stream on it.
//
// A channel can die between the pick and the open: the bridge went away,
// the network dropped the connection, the session hit its keepalive
// timeout. The user connection should not fail because of that, so the dead
// channel is dropped and another one is tried.
func (s *Server) openStream(clientID string, timeout time.Duration) (*Channel, *smux.Stream, error) {
	var lastErr error
	for attempt := 0; attempt < maxChannelAttempts; attempt++ {
		ch, err := s.pick(clientID, timeout)
		if err != nil {
			return nil, nil, err
		}
		stream, err := ch.sess.OpenStream()
		if err == nil {
			return ch, stream, nil
		}
		lastErr = err
		// The channel is gone. It is dropped so that it is not picked
		// again, and the stream it was counted for is given back.
		ch.streams.Add(-1)
		s.log.Warn("open stream failed, trying another channel",
			"channel", ch.id, "err", err)
		s.dropChannel(ch, "open stream failed")
	}
	return nil, nil, lastErr
}

// ---------------------------------------------------------------- re-probe

func (s *Server) reprobeLoop(ctx context.Context) {
	interval := s.cfg.ReprobeInterval()
	if interval <= 0 {
		return
	}
	s.log.Info("channel re-probe loop started", "interval_s", int(interval.Seconds()))
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.reprobeAll()
		}
	}
}

// passiveSampleInterval 是被动测速的采样周期。
//
// 10 秒足够让一次大传输体现出稳态速率，又不会让选路用上过期的数字。
const passiveSampleInterval = 10 * time.Second

// passiveMinBytes 是判定"这个周期真的有业务流量"的最小字节数。
//
// smux 每 5 秒发一个 keepalive NOP，那是几十字节的量级。如果把它算进速率，
// 空闲通道会得到一个 ~25 bps 的"速率"，pickScore 的带宽项随即变成天文数字，
// 选路退化成随机挑。只有真正跑过业务流量（>= 64 KiB / 10s = 52 kbps）
// 的通道才更新被动速率；达不到的保留上一次的读数，让它自然过期。
const passiveMinBytes = 64 * 1024

// passiveLoop 周期性把每条通道的字节增量换算成速率。
//
// 这是合成探测的替代品，也是选路真正可用的前提：探测包只有 1 MiB，
// 而 smux 的接收缓冲区有 4 MiB，整个探测会被缓冲区吞掉，tailRate() 的
// tailElapsed 趋近 0，速率虚高且无规律（实测报告 20–310 Mbps，而真实
// 只有 11–34 Mbps）。速率是噪声时，pickScore 也是噪声，「选最快的通道」
// 实际退化成随机挑。
//
// 被动测速统计真实业务流量，不存在被缓冲区欺骗的问题。
func (s *Server) passiveLoop(ctx context.Context) {
	t := time.NewTicker(passiveSampleInterval)
	defer t.Stop()

	prev := make(map[uint64][2]uint64)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}

		s.mu.Lock()
		chans := append([]*Channel(nil), s.chans...)
		s.mu.Unlock()

		alive := make(map[uint64]struct{}, len(chans))
		for _, ch := range chans {
			alive[ch.id] = struct{}{}
			if ch.counter == nil {
				continue
			}
			rx, tx := ch.counter.rx.Load(), ch.counter.tx.Load()
			p, ok := prev[ch.id]
			prev[ch.id] = [2]uint64{rx, tx}
			if !ok {
				// 第一次见到这条通道：只记录基线，下一次才有增量。
				continue
			}
			if rx < p[0] || tx < p[1] {
				// 计数器只增不减；回绕或 id 被复用时丢弃这次样本。
				continue
			}
			delta := (rx - p[0]) + (tx - p[1])
			if delta < passiveMinBytes {
				// keepalive 级别的小流量不算业务流量：保留上一次的读数，
				// 让它自然过期（过期后 RateMbps 退回合成探测的数字）。
				continue
			}
			mbps := float64(delta) * 8 / passiveSampleInterval.Seconds() / 1e6
			// 指数平滑：单次采样有突发，平滑之后才是能用来比较的稳态速率。
			if old := math.Float64frombits(ch.passiveMbps.Load()); old > 0 {
				mbps = 0.6*mbps + 0.4*old
			}
			ch.passiveMbps.Store(math.Float64bits(mbps))
			ch.passiveAt.Store(time.Now().UnixNano())
			s.log.Debug("passive rate", "channel", ch.id, "mbps", mbps)
		}
		// 已经移出池的通道不再保留基线，避免 map 无限增长。
		for id := range prev {
			if _, ok := alive[id]; !ok {
				delete(prev, id)
			}
		}
	}
}

func (s *Server) reprobeAll() {
	s.mu.Lock()
	chans := append([]*Channel(nil), s.chans...)
	s.mu.Unlock()
	for _, ch := range chans {
		if ch.closed.Load() || ch.streams.Load() != 0 {
			continue
		}
		if !ch.probing.CompareAndSwap(false, true) {
			continue
		}
		rate, rtt, err := s.reprobe(ch)
		ch.probing.Store(false)
		if err != nil {
			s.dropChannel(ch, "reprobe error: "+err.Error())
			continue
		}
		ch.SetRateMbps(rate)
		if rtt > 0 {
			ch.SetRTT(rtt)
		}
		if rate < s.cfg.ProbeThresholdMbps {
			s.channelReprobeBad.Add(1)
			s.dropChannel(ch, fmt.Sprintf("degraded to %.1f Mbps", rate))
			continue
		}
		s.channelReprobeOK.Add(1)
		s.log.Debug("channel re-probe ok", "id", ch.id, "rate_mbps", fmt.Sprintf("%.1f", rate))
	}
}

// reprobe measures an existing channel through a dedicated smux stream. The
// bridge answers "PROBE <n>" on a stream by echoing n bytes.
//
// The re-check also refreshes the round-trip time: a "PING" command is sent
// first and the bridge answers it with "PONG" on the same stream. The
// command line and the echoed bytes share one stream, so the whole exchange
// has to be read through a single bufio.Reader - a second reader would drop
// whatever the first one already buffered and the probe length would be
// read from the wrong offset.
func (s *Server) reprobe(ch *Channel) (float64, time.Duration, error) {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()

	n, chunks := protocol.NormalizeProbeSize(s.cfg.ProbeBytes)
	chunk := protocol.ProbeChunkSize
	stream, err := ch.sess.OpenStream()
	if err != nil {
		return 0, 0, err
	}
	defer stream.Close()
	_ = stream.SetDeadline(time.Now().Add(s.cfg.ProbeTimeout()))

	br := bufio.NewReader(stream)

	pingAt := time.Now()
	if _, err := fmt.Fprint(stream, "PING\n"); err != nil {
		return 0, 0, err
	}
	if _, err := fmt.Fprintf(stream, "PROBE %d\n", n); err != nil {
		return 0, 0, err
	}

	line, err := br.ReadString('\n')
	if err != nil {
		return 0, 0, err
	}
	if strings.TrimSpace(line) != "PONG" {
		return 0, 0, fmt.Errorf("%w: unexpected reply %q", errBadPong, strings.TrimSpace(line))
	}
	rtt := time.Since(pingAt)

	buf := make([]byte, chunk)
	arrivals := make([]time.Time, 0, chunks)
	for i := 0; i < chunks; i++ {
		if _, err := io.ReadFull(br, buf); err != nil {
			return 0, 0, err
		}
		arrivals = append(arrivals, time.Now())
	}
	return tailRate(arrivals, chunk), rtt, nil
}

// ---------------------------------------------------------------- listeners

func (s *Server) handleUserConn(name, clientID string, conn net.Conn) {
	s.userConns.Add(1)
	if s.cfg.StripeWidth > 1 {
		// Striped path: the connection is spread over several channels.
		// The plain path below is untouched, a single channel transfer
		// does not need any of the striping machinery.
		s.handleStripedConn(name, clientID, conn)
		return
	}
	ch, stream, err := s.openStream(clientID, s.cfg.QueueTimeout())
	if err != nil {
		s.userRejected.Add(1)
		s.log.Warn("reject user conn: no channel", "listener", name, "peer", conn.RemoteAddr().String())
		conn.Close()
		return
	}
	defer ch.streams.Add(-1)
	if _, err := fmt.Fprint(stream, openCommand(name, 0, 1)); err != nil {
		stream.Close()
		conn.Close()
		return
	}
	br := bufio.NewReader(stream)
	line, err := br.ReadString('\n')
	if err != nil {
		stream.Close()
		conn.Close()
		return
	}
	if strings.TrimSpace(line) != "OK" {
		s.log.Warn("bridge refused", "listener", name, "reply", strings.TrimSpace(line))
		stream.Close()
		conn.Close()
		return
	}

	s.pipe(conn, stream, br)
}

func (s *Server) pipe(userConn net.Conn, stream *smux.Stream, streamReader io.Reader) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(stream, userConn)
		_ = stream.Close()
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(userConn, streamReader)
		_ = userConn.Close()
	}()
	wg.Wait()
}

// ---------------------------------------------------------------- metrics

func (s *Server) snapshot() []metrics.Sample {
	s.mu.Lock()
	defer s.mu.Unlock()
	healthy := 0
	var streams int64
	samples := make([]metrics.Sample, 0, len(s.chans)+2)
	for _, ch := range s.chans {
		if ch.closed.Load() {
			continue
		}
		healthy++
		streams += int64(ch.streams.Load())
		labels := fmt.Sprintf(`id="%d"`, ch.id)
		samples = append(samples, metrics.Sample{
			Name:   "mptp_channel_rate_mbps",
			Labels: labels,
			Value:  ch.RateMbps(),
		})
		samples = append(samples, metrics.Sample{
			Name:   "mptp_channel_rtt_ms",
			Labels: labels,
			Value:  float64(ch.RTT()) / float64(time.Millisecond),
		})
		samples = append(samples, metrics.Sample{
			Name:   "mptp_channel_streams",
			Labels: labels,
			Value:  float64(ch.streams.Load()),
		})
	}
	samples = append(samples,
		metrics.Sample{Name: "mptp_channels_healthy", Value: float64(healthy)},
		metrics.Sample{Name: "mptp_streams_active", Value: float64(streams)},
	)
	return samples
}

func smuxConfig() *smux.Config {
	cfg := smux.DefaultConfig()
	cfg.Version = 2
	// The keepalive has to be well clear of the timeout, and the timeout
	// has to be longer than the time a link may stay quiet. A 20 second
	// interval with a 60 second timeout closed every channel after a
	// minute: the NOP frames that answer the ping did not always get
	// through, and a single missed answer was enough to end the session.
	//
	// The interval also has to be shorter than the time a middlebox on
	// the path lets an idle connection live. On a home link that is
	// about ten seconds, so five keeps the traffic from looking idle.
	cfg.KeepAliveInterval = 5 * time.Second
	cfg.KeepAliveTimeout = 300 * time.Second
	cfg.MaxFrameSize = 65535
	cfg.MaxStreamBuffer = 4 * 1024 * 1024
	cfg.MaxReceiveBuffer = 16 * 1024 * 1024
	return cfg
}

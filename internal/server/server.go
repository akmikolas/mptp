// Package server implements the mptp HK-side relay.
//
// It accepts channel connections from home bridges, probes each channel's
// throughput, keeps the fast ones in a pool, and forwards user connections
// arriving on its listeners to the home side over the best channel.
package server

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xtaci/smux"

	"github.com/akmikolas/mptp/internal/config"
	"github.com/akmikolas/mptp/internal/protocol"
)

// ErrNoChannel is returned when no healthy channel is available in time.
var ErrNoChannel = errors.New("mptp: no healthy channel available")

const (
	channelHandshakeTimeout = 10 * time.Second
	pickPollInterval        = 20 * time.Millisecond
)

// Channel is one accepted bridge connection carrying an smux session.
type Channel struct {
	id       uint64
	conn     net.Conn
	sess     *smux.Session
	rateMbps float64
	streams  atomic.Int32
	closed   atomic.Bool
}

// Server is the relay.
type Server struct {
	cfg *config.Server
	log *slog.Logger
	seq atomic.Uint64

	mu        sync.Mutex
	chans     []*Channel
	listeners []net.Listener

	// probeMu serializes throughput probes so concurrent channels do not
	// compete for the same uplink (which would make every channel look slow).
	probeMu sync.Mutex
}

// New creates a Server.
func New(cfg *config.Server, log *slog.Logger) *Server {
	cfg.ApplyDefaults()
	return &Server{cfg: cfg, log: log}
}

// Run starts the channel listener and all proxy listeners, blocking until ctx
// is cancelled.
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
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go s.handleUserConn(name, conn)
			}
		}()
	}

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

func (s *Server) probe(conn net.Conn) (float64, error) {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()

	n := s.cfg.ProbeBytes
	chunk := protocol.ProbeChunkSize
	chunks := n / chunk
	if chunks < 2 {
		chunks = 2
		n = chunks * chunk
	}
	hdr := make([]byte, 4)
	binary.LittleEndian.PutUint32(hdr, uint32(n))
	if err := protocol.WriteFrame(conn, protocol.TypeProbe, hdr); err != nil {
		return 0, err
	}
	if err := conn.SetDeadline(time.Now().Add(s.cfg.ProbeTimeout())); err != nil {
		return 0, err
	}
	var arrivals []time.Time
	for i := 0; i < chunks; i++ {
		typ, payload, err := protocol.ReadFrame(conn)
		if err != nil {
			return 0, err
		}
		if typ != protocol.TypeProbeAck || len(payload) != chunk {
			return 0, fmt.Errorf("unexpected probe reply (type=%d len=%d)", typ, len(payload))
		}
		arrivals = append(arrivals, time.Now())
	}
	// Measure the tail half only: the first chunks are dominated by TCP slow
	// start and would make every channel look slow.
	mid := chunks / 2
	tailBytes := float64((chunks - mid) * chunk)
	tailElapsed := arrivals[chunks-1].Sub(arrivals[mid-1]).Seconds()
	if tailElapsed <= 0 {
		return 0, fmt.Errorf("probe timing error")
	}
	return tailBytes * 8 / tailElapsed / 1e6, nil
}

func (s *Server) handleChannel(ctx context.Context, conn net.Conn) {
	remote := conn.RemoteAddr().String()
	conn.SetDeadline(time.Now().Add(channelHandshakeTimeout))

	typ, payload, err := protocol.ReadFrame(conn)
	if err != nil || typ != protocol.TypeHello {
		conn.Close()
		return
	}
	if _, ok := protocol.VerifyHello(s.cfg.Token, payload); !ok {
		_ = protocol.WriteFrame(conn, protocol.TypeAuthErr, []byte("bad token"))
		conn.Close()
		s.log.Warn("channel auth failed", "peer", remote)
		return
	}
	if err := protocol.WriteFrame(conn, protocol.TypeHelloOK, nil); err != nil {
		conn.Close()
		return
	}

	// Throughput probe: server asks, client echoes probe_bytes; we measure.
	// Probes are serialized: parallel probes would share the home uplink and
	// every channel would look equally slow.
	rateMbps, err := s.probe(conn)
	if err != nil {
		conn.Close()
		return
	}
	if rateMbps < s.cfg.ProbeThresholdMbps {
		s.log.Warn("channel too slow, dropping",
			"peer", remote, "rate_mbps", fmt.Sprintf("%.1f", rateMbps),
			"threshold_mbps", s.cfg.ProbeThresholdMbps)
		conn.Close()
		return
	}
	_ = conn.SetDeadline(time.Time{})

	sess, err := smux.Server(conn, smuxConfig())
	if err != nil {
		conn.Close()
		return
	}
	ch := &Channel{id: s.seq.Add(1), conn: conn, sess: sess, rateMbps: rateMbps}
	s.addChannel(ch)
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

func (s *Server) addChannel(ch *Channel) {
	s.mu.Lock()
	s.chans = append(s.chans, ch)
	s.mu.Unlock()
}

func (s *Server) removeChannel(ch *Channel) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.chans[:0]
	for _, c := range s.chans {
		if c != ch {
			out = append(out, c)
		}
	}
	s.chans = out
}

func (s *Server) closeAllChannels() {
	s.mu.Lock()
	chans := append([]*Channel(nil), s.chans...)
	s.chans = nil
	s.mu.Unlock()
	for _, ch := range chans {
		ch.closed.Store(true)
		_ = ch.sess.Close()
	}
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

// pick returns the least-loaded healthy channel, waiting up to timeout.
func (s *Server) pick(timeout time.Duration) (*Channel, error) {
	deadline := time.Now().Add(timeout)
	for {
		s.mu.Lock()
		var best *Channel
		bestN := int32(1<<31 - 1)
		for _, ch := range s.chans {
			if ch.closed.Load() {
				continue
			}
			n := ch.streams.Load()
			if n < bestN {
				best, bestN = ch, n
			}
		}
		s.mu.Unlock()
		if best != nil {
			best.streams.Add(1)
			return best, nil
		}
		if time.Now().After(deadline) {
			return nil, ErrNoChannel
		}
		time.Sleep(pickPollInterval)
	}
}

// ---------------------------------------------------------------- listeners

func (s *Server) handleUserConn(name string, conn net.Conn) {
	ch, err := s.pick(s.cfg.QueueTimeout())
	if err != nil {
		s.log.Warn("reject user conn: no channel", "listener", name, "peer", conn.RemoteAddr().String())
		conn.Close()
		return
	}
	defer ch.streams.Add(-1)

	stream, err := ch.sess.OpenStream()
	if err != nil {
		s.log.Warn("open stream failed", "listener", name, "channel", ch.id, "err", err)
		conn.Close()
		return
	}
	if _, err := fmt.Fprintf(stream, "OPEN %s\n", name); err != nil {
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

// Stats returns a snapshot of the channel pool (for logging/metrics).
func (s *Server) Stats() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	lines := make([]string, 0, len(s.chans))
	for _, ch := range s.chans {
		lines = append(lines, fmt.Sprintf("id=%d rate=%.1fMbps streams=%d", ch.id, ch.rateMbps, ch.streams.Load()))
	}
	sort.Strings(lines)
	return lines
}

func smuxConfig() *smux.Config {
	cfg := smux.DefaultConfig()
	cfg.Version = 2
	cfg.KeepAliveInterval = 20 * time.Second
	cfg.KeepAliveTimeout = 60 * time.Second
	cfg.MaxFrameSize = 65535
	cfg.MaxStreamBuffer = 4 * 1024 * 1024
	cfg.MaxReceiveBuffer = 16 * 1024 * 1024
	return cfg
}

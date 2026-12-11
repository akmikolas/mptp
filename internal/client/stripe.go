// Striping on the bridge side.
//
// A single business connection used to ride a single channel, so its rate
// was the rate of that channel - and the home ISP throttles roughly half of
// the encrypted long connections it sees. Striping spreads one connection
// over several channels: the bridge splits the local service's response
// into blocks and sends them round robin over the streams of the transfer,
// while the relay puts the blocks back together.
//
// The relay announces the transfer with
//
//	OPEN <proxy-name> <transfer-id> <width>
//
// and sends the same line on every stream of the transfer. The first line
// creates the transfer, the following ones join it.
package client

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/xtaci/smux"

	"github.com/akmikolas/mptp/internal/config"
	"github.com/akmikolas/mptp/internal/protocol"
)

// stripeTimeouts holds the timeouts of the striped transfers.
//
// They are fields of the client instead of package level variables: a test
// shortens them for its own client, and a transfer of another test keeps
// the values it was created with.
type stripeTimeouts struct {
	// stream is how long the bridge waits for the remaining streams of a
	// transfer.
	//
	// The relay opens them right after the first OPEN, so a transfer that
	// is still missing streams after this long is dead. The timeout is
	// also what keeps the registry from filling up with transfers that
	// will never run.
	stream time.Duration
	// idle is how long a transfer may stay quiet after the relay sent
	// everything it had.
	//
	// When every stream of a transfer reported the end of its inbound
	// direction and the local service does not answer any more, the relay
	// is gone: without the timeout the transfer would sit in the registry
	// until the process restarts. The limit is generous, a local service
	// that needs minutes to answer is not the normal case.
	idle time.Duration
	// poll is how often the manager looks at the state of the transfer.
	// It bounds the read on the local socket.
	poll time.Duration
	// write is how long the write of one block may take.
	//
	// A block is small and the relay reads the blocks as they arrive, so
	// the write only blocks when the relay stopped reading. The timeout
	// turns a dead relay into a failed transfer instead of a stuck one.
	write time.Duration
}

// defaultStripeTimeouts returns the timeouts of the striped transfers.
func defaultStripeTimeouts() stripeTimeouts {
	return stripeTimeouts{
		stream: 15 * time.Second,
		idle:   300 * time.Second,
		poll:   5 * time.Second,
		write:  30 * time.Second,
	}
}

// stripeDeadTTL is how long the id of a finished transfer is remembered.
//
// A relay that opens a stream for a transfer that already ended would
// otherwise start a second transfer with the same id, and the response of
// one connection would be split over two local sockets. The id may not be
// reused right away, but it may be after the TTL: the relay generates ids
// that do not collide with the transfers the bridge still knows about.
const stripeDeadTTL = 15 * time.Second

// errTransferClosed is returned when a transfer id may not be used any
// more because the transfer it belonged to has already ended.
var errTransferClosed = errors.New("transfer already ended")

// transfer is one striped business connection.
//
// The local service's response is split into blocks by a single manager
// goroutine and spread over the streams of the transfer; the inbound
// direction copies the bytes of every stream into the local socket.
type transfer struct {
	id    uint64
	width int
	proxy string
	log   *slog.Logger
	// timeouts are the limits of this transfer. They are copied when the
	// transfer is created, so a later change of the defaults does not
	// disturb a running transfer.
	timeouts stripeTimeouts

	// local is the socket to the local service. It is set once the dial
	// succeeded and is closed when the transfer ends.
	local net.Conn

	// mu guards the fields below.
	mu sync.Mutex
	// streams holds the streams of the transfer in the order they were
	// attached. Block j goes to streams[j mod width].
	streams []*smux.Stream
	// finished marks a transfer that is over: no stream may join it any
	// more.
	finished bool
	// setupErr is the reason the setup failed, if it failed.
	setupErr error
	// localWriteClosed remembers that the write side of the local socket
	// has already been closed.
	localWriteClosed bool
	// inboundOpen counts the streams whose inbound direction still runs.
	inboundOpen int
	// lastInboundEnd is the moment the last stream of the transfer
	// reported the end of its inbound direction.
	lastInboundEnd time.Time

	// writeMu serialises the writes into the local socket. Several
	// streams may carry inbound bytes at the same time and their bytes
	// must not interleave, otherwise the local service would see garbage.
	writeMu sync.Mutex

	// ready is closed once the local socket is connected, failed once the
	// setup did not work out and attached once width streams joined.
	ready    chan struct{}
	failed   chan struct{}
	attached chan struct{}
	// failOnce guards the failed channel: the setup may only fail once.
	failOnce sync.Once
}

func newTransfer(id uint64, proxy string, width int, timeouts stripeTimeouts, log *slog.Logger) *transfer {
	return &transfer{
		id:       id,
		width:    width,
		proxy:    proxy,
		log:      log,
		timeouts: timeouts,
		ready:    make(chan struct{}),
		failed:   make(chan struct{}),
		attached: make(chan struct{}),
	}
}

// addStream attaches a stream to the transfer.
//
// It reports whether the stream was accepted: a transfer that is already
// full or over does not take any more streams.
func (t *transfer) addStream(s *smux.Stream) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.finished || len(t.streams) >= t.width {
		return false
	}
	t.streams = append(t.streams, s)
	t.inboundOpen++
	if len(t.streams) == t.width {
		// The manager waits for this signal before it starts to move
		// data: a transfer needs all of its channels.
		close(t.attached)
	}
	return true
}

// canAccept reports whether another stream may still join the transfer.
func (t *transfer) canAccept() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.finished && len(t.streams) < t.width
}

// streamSnapshot returns the streams of the transfer.
func (t *transfer) streamSnapshot() []*smux.Stream {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]*smux.Stream(nil), t.streams...)
}

// localConn returns the socket to the local service.
func (t *transfer) localConn() net.Conn {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.local
}

// setLocal publishes the socket to the local service and wakes everybody
// that waits for the setup to finish.
func (t *transfer) setLocal(conn net.Conn) {
	t.mu.Lock()
	t.local = conn
	t.mu.Unlock()
	close(t.ready)
}

// fail aborts the setup of the transfer.
func (t *transfer) fail(err error) {
	t.mu.Lock()
	if t.setupErr == nil {
		t.setupErr = err
	}
	t.mu.Unlock()
	t.failOnce.Do(func() { close(t.failed) })
}

// waitReady blocks until the local socket is up or the setup failed.
func (t *transfer) waitReady() error {
	select {
	case <-t.ready:
		return nil
	case <-t.failed:
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.setupErr == nil {
			return errTransferClosed
		}
		return t.setupErr
	}
}

// writeLocal writes the bytes of one stream into the local socket.
//
// The write side of the local socket is closed by the inbound pumps, not
// here: the request travels on a single stream and only its end says that
// the local service got everything.
func (t *transfer) writeLocal(p []byte) error {
	if err := t.waitReady(); err != nil {
		return err
	}
	local := t.localConn()
	if local == nil {
		return errTransferClosed
	}
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	_, err := local.Write(p)
	return err
}

// closeLocalWrite half-closes the write side of the local socket.
//
// The local service has to see the end of the request, otherwise it waits
// for more request bytes forever. It is closed only once: the inbound
// direction of several streams ends at different times.
func (t *transfer) closeLocalWrite() {
	t.mu.Lock()
	if t.localWriteClosed {
		t.mu.Unlock()
		return
	}
	t.localWriteClosed = true
	local := t.local
	t.mu.Unlock()

	if local == nil {
		return
	}
	if tcp, ok := local.(*net.TCPConn); ok {
		_ = tcp.CloseWrite()
	}
}

// pumpIn copies the inbound bytes of one stream into the local socket.
//
// Every stream of a transfer may carry request bytes, so several pumps
// write into the same socket. The writes are serialised, otherwise the
// bytes of the streams would interleave.
func (t *transfer) pumpIn(s *smux.Stream, r io.Reader) {
	buf := make([]byte, 32*1024)
	wrote := false
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if werr := t.writeLocal(buf[:n]); werr != nil {
				return
			}
			wrote = true
		}
		if err != nil {
			break
		}
	}
	t.inboundDone(wrote)
}

// inboundDone marks the end of the inbound direction of one stream.
//
// The request travels on a single stream - the relay cannot stripe it,
// because the request direction carries no block headers and therefore no
// order - and the relay closes the write side of that stream when the
// request is complete. The local service has to see that end.
//
// A stream that never carried a byte is not a safe signal: the relay may
// have closed such a stream right away, and the request may still be on
// its way on another stream. The local write side is therefore closed when
// the stream that ended carried bytes, or when every stream ended.
func (t *transfer) inboundDone(wrote bool) {
	t.mu.Lock()
	t.inboundOpen--
	all := t.inboundOpen == 0
	if all {
		t.lastInboundEnd = time.Now()
	}
	t.mu.Unlock()

	if !wrote && !all {
		return
	}
	t.closeLocalWrite()
}

// idleTooLong reports whether the relay gave up on the transfer.
//
// Every stream of the transfer reported the end of its inbound direction
// and the local service stayed quiet for a while: the relay is gone and
// the transfer would otherwise stay in the registry forever.
func (t *transfer) idleTooLong() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.inboundOpen > 0 || t.lastInboundEnd.IsZero() {
		return false
	}
	return time.Since(t.lastInboundEnd) > t.timeouts.idle
}

// ---------------------------------------------------------------- registry

// transferRegistry holds the striped transfers that are running.
//
// The registry is the rendezvous point of the streams of one transfer: the
// first OPEN creates the transfer, the following ones join it.
type transferRegistry struct {
	mu    sync.Mutex
	items map[uint64]*transfer
	// dead remembers the ids of the transfers that just ended. See
	// stripeDeadTTL for why.
	dead map[uint64]time.Time
}

func newTransferRegistry() *transferRegistry {
	return &transferRegistry{
		items: make(map[uint64]*transfer),
		dead:  make(map[uint64]time.Time),
	}
}

// getOrCreate returns the transfer with the given id.
//
// The second result tells whether this call created the transfer: the
// creator dials the local service and starts the manager, everybody else
// only joins. The third result carries the reason an id may not be used
// any more.
func (r *transferRegistry) getOrCreate(id uint64, proxy string, width int, timeouts stripeTimeouts, log *slog.Logger) (*transfer, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked()

	if t, ok := r.items[id]; ok {
		return t, false, nil
	}
	if _, ok := r.dead[id]; ok {
		return nil, false, errTransferClosed
	}
	t := newTransfer(id, proxy, width, timeouts, log)
	r.items[id] = t
	return t, true, nil
}

// remove takes the transfer out of the registry.
func (r *transferRegistry) remove(id uint64, t *transfer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cur, ok := r.items[id]; ok && cur == t {
		delete(r.items, id)
		r.dead[id] = time.Now()
	}
	r.pruneLocked()
}

// count returns the number of running transfers.
func (r *transferRegistry) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.items)
}

// pruneLocked drops the ids of the transfers that ended long enough ago.
func (r *transferRegistry) pruneLocked() {
	now := time.Now()
	for id, when := range r.dead {
		if now.Sub(when) > stripeDeadTTL {
			delete(r.dead, id)
		}
	}
}

// ---------------------------------------------------------------- commands

// openStriped handles "OPEN <proxy-name> <transfer-id> <width>".
//
// It reports whether the stream was handed over to a transfer. When it was
// not, the caller has to close it.
func (c *Client) openStriped(stream *smux.Stream, br *bufio.Reader, name, idArg, widthArg string) bool {
	id, err := strconv.ParseUint(idArg, 10, 64)
	if err != nil {
		c.log.Warn("bad transfer id", "id", idArg, "err", err)
		_, _ = fmt.Fprint(stream, "ERR bad request\n")
		return false
	}
	width, err := strconv.Atoi(widthArg)
	if err != nil || width < 2 {
		c.log.Warn("bad stripe width", "width", widthArg)
		_, _ = fmt.Fprint(stream, "ERR bad request\n")
		return false
	}
	// A width the relay could not have prepared for is a broken request:
	// the pool does not hold that many channels, so the transfer would
	// never get its streams.
	if width > config.MaxStripeWidth {
		c.log.Warn("stripe width too large", "width", width)
		_, _ = fmt.Fprint(stream, "ERR bad request\n")
		return false
	}
	target, ok := c.proxies[name]
	if !ok {
		c.log.Warn("unknown proxy requested", "proxy", name)
		_, _ = fmt.Fprint(stream, "ERR unknown proxy\n")
		return false
	}

	t, created, err := c.transfers.getOrCreate(id, name, width, c.stripe, c.log)
	if err != nil {
		c.log.Warn("transfer already ended", "transfer", id, "proxy", name)
		_, _ = fmt.Fprint(stream, "ERR transfer closed\n")
		return false
	}
	if !created {
		return c.joinStriped(stream, br, t, name, width)
	}

	// This OPEN is the first one of the transfer: dial the local service
	// and start the manager.
	local, err := net.DialTimeout("tcp", target, c.cfg.DialTimeout())
	if err != nil {
		c.log.Warn("dial local failed", "proxy", name, "target", target, "err", err)
		t.fail(fmt.Errorf("dial local %s: %w", target, err))
		c.finishTransfer(t, true)
		_, _ = fmt.Fprint(stream, "ERR dial local failed\n")
		return false
	}
	t.setLocal(local)

	// The answer goes out before the stream joins the transfer: the
	// manager writes the blocks to the streams of the transfer, and a
	// block is written in two parts (header and payload), so two writers
	// on one stream would mix the parts of the blocks.
	if _, err := fmt.Fprint(stream, "OK\n"); err != nil {
		c.finishTransfer(t, true)
		return false
	}
	if !t.addStream(stream) {
		c.log.Warn("transfer rejected its first stream", "transfer", id, "proxy", name)
		c.finishTransfer(t, true)
		return false
	}
	go t.pumpIn(stream, br)
	go c.runTransfer(t)
	return true
}

// joinStriped attaches a stream to a transfer that already exists.
//
// The local service may still be dialling, in that case the answer waits
// for it: the relay must not send request bytes before the bridge knows
// where to put them.
func (c *Client) joinStriped(stream *smux.Stream, br *bufio.Reader, t *transfer, name string, width int) bool {
	if t.proxy != name || t.width != width {
		// The streams of one transfer have to agree on the proxy and on
		// the width, otherwise the transfer is not the one the relay
		// meant.
		c.log.Warn("striped transfer mismatch", "transfer", t.id,
			"proxy", name, "width", width, "want_proxy", t.proxy, "want_width", t.width)
		_, _ = fmt.Fprint(stream, "ERR bad request\n")
		return false
	}
	if err := t.waitReady(); err != nil {
		c.log.Warn("striped transfer setup failed", "transfer", t.id, "proxy", name, "err", err)
		_, _ = fmt.Fprint(stream, "ERR dial local failed\n")
		return false
	}
	if !t.canAccept() {
		c.log.Warn("striped transfer is closed", "transfer", t.id, "proxy", name)
		_, _ = fmt.Fprint(stream, "ERR transfer closed\n")
		return false
	}
	if _, err := fmt.Fprint(stream, "OK\n"); err != nil {
		return false
	}
	if !t.addStream(stream) {
		// Only a relay that sends more OPENs than it announced gets
		// here: the transfer is full in the meantime.
		c.log.Warn("striped transfer is full", "transfer", t.id, "proxy", name)
		return false
	}
	go t.pumpIn(stream, br)
	return true
}

// ---------------------------------------------------------------- manager

// runTransfer is the manager of one striped transfer.
//
// A single goroutine writes the blocks, so the sequence numbers grow
// monotonically and the relay can restore the original order no matter in
// which order the channels deliver the blocks.
func (c *Client) runTransfer(t *transfer) {
	aborted := c.moveBlocks(t)
	c.finishTransfer(t, aborted)
}

// moveBlocks copies the local service's response into the streams of the
// transfer as blocks. It reports whether the transfer was aborted.
func (c *Client) moveBlocks(t *transfer) bool {
	select {
	case <-t.attached:
	case <-time.After(t.timeouts.stream):
		t.log.Warn("striped transfer timed out waiting for streams",
			"transfer", t.id, "proxy", t.proxy, "width", t.width)
		return true
	}

	streams := t.streamSnapshot()
	local := t.localConn()
	if local == nil || len(streams) == 0 {
		return true
	}

	buf := make([]byte, protocol.MaxBlockSize)
	var seq uint32
	for {
		// The read deadline bounds the wait on the local service: the
		// manager has to look at the state of the transfer from time to
		// time, or a transfer whose relay is gone would stay in the
		// registry until the process restarts.
		_ = local.SetReadDeadline(time.Now().Add(t.timeouts.poll))
		n, err := local.Read(buf)
		if n > 0 {
			// The blocks take turns: block j goes to stream j mod width,
			// so every channel of the transfer carries its share of the
			// response.
			target := streams[seq%uint32(len(streams))]
			// A block that cannot be written in time means the relay
			// stopped reading. The write would block forever otherwise.
			_ = target.SetWriteDeadline(time.Now().Add(t.timeouts.write))
			if werr := protocol.WriteBlock(target, seq, buf[:n]); werr != nil {
				t.log.Warn("striped write failed", "transfer", t.id, "seq", seq, "err", werr)
				return true
			}
			seq++
		}
		if err != nil {
			if isTimeout(err) {
				if t.idleTooLong() {
					t.log.Warn("striped transfer idle, relay is gone",
						"transfer", t.id, "proxy", t.proxy)
					return true
				}
				continue
			}
			if !errors.Is(err, io.EOF) {
				t.log.Warn("local read failed", "transfer", t.id, "err", err)
			}
			// The response is complete: half-close every stream so the
			// relay sees the end of the data while it can still read
			// what is already on its way.
			for _, s := range streams {
				_ = s.CloseWrite()
			}
			return false
		}
	}
}

// isTimeout reports whether the error is a deadline that expired.
func isTimeout(err error) bool {
	return errors.Is(err, os.ErrDeadlineExceeded)
}

// finishTransfer takes the transfer out of the registry and releases what
// it owns.
//
// The streams are only closed when the transfer was aborted. After a
// normal end the relay still has to read the blocks that are on their
// way, so the streams are half-closed and the relay closes them.
func (c *Client) finishTransfer(t *transfer, aborted bool) {
	c.transfers.remove(t.id, t)

	t.mu.Lock()
	t.finished = true
	local := t.local
	streams := append([]*smux.Stream(nil), t.streams...)
	t.mu.Unlock()

	if local != nil {
		_ = local.Close()
	}
	if aborted {
		for _, s := range streams {
			_ = s.Close()
		}
	}
}

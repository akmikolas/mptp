// Package server implements the relay side of mptp.
//
// This file holds the striped path: a business connection that is spread
// over several channels at once.
//
// The motivation is bandwidth. A single stream can never use more than the
// rate of the channel it rides on, so a connection on a 60 Mbps tunnel
// stays at 60 Mbps even when the uplink of the house could carry 76 Mbps
// over four tunnels. Striping splits the response of the local service
// into blocks and spreads them over several channels, so the transfer runs
// at the sum of the rates of its channels.
//
// The wire protocol of a striped transfer has two phases:
//
//   - the command phase, one text line per stream, the same mechanism the
//     plain "OPEN <proxy-name>" uses:
//
//     "OPEN <proxy-name> <transfer-id> <width>\n" answered with "OK\n"
//
//   - the data phase: the request travels as raw bytes on the first stream,
//     the response travels as numbered blocks on every stream. The block
//     format itself lives in the protocol package, the relay only has to
//     put the blocks back in order.
//
// The price of striping is that a transfer is only as good as its worst
// channel, and that it cannot survive the loss of one of them: the byte
// stream would be cut in the middle. A transfer that loses a channel is
// therefore failed as a whole, it is never continued on the remaining
// channels.
package server

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xtaci/smux"

	"github.com/akmikolas/mptp/internal/protocol"
)

const (
	// maxPendingBytes is the amount of memory the merger may spend on the
	// blocks that arrived before their turn.
	//
	// The blocks of a transfer are spread over the channels in a round
	// robin, so a channel that is much faster than the others pushes
	// blocks into the reordering buffer faster than the slow channel
	// delivers the ones that are missing. The buffer has to be bounded:
	// when it is full the channels are so imbalanced that the transfer
	// would never catch up, and failing is a lot better than eating the
	// memory of the relay.
	maxPendingBytes = 64 << 20

	// maxReadyBytes is the amount of memory the merger may spend on the
	// blocks whose turn has come while the writer is behind.
	//
	// It is the backpressure of the response direction: when the user
	// connection is slower than the channels, the readers stop instead
	// of buffering the whole response.
	maxReadyBytes = 4 << 20
)

var (
	// errPendingOverflow means the reordering buffer of the merger is
	// full: the channels of the transfer are too imbalanced to finish.
	errPendingOverflow = errors.New("mptp: stripe reordering buffer overflow")

	// errMissingBlock means the streams of a transfer ended while a
	// block was still missing: the response is truncated.
	errMissingBlock = errors.New("mptp: stripe ended with a missing block")
)

// openCommand builds the OPEN line of a proxy stream.
//
// The plain form opens a transfer that rides on a single stream, the
// striped form adds the identifier of the transfer and its width, so the
// bridge can tell the streams of one transfer apart from the streams of
// another one.
func openCommand(name string, transferID uint64, width int) string {
	if width <= 1 {
		return fmt.Sprintf("OPEN %s\n", name)
	}
	return fmt.Sprintf("OPEN %s %d %d\n", name, transferID, width)
}

// merger restores the order of the blocks of a striped transfer.
//
// The blocks of one transfer travel over several independent streams, so
// they arrive out of order: the block with sequence 5 can reach the relay
// before the block with sequence 4. The merger holds the early blocks
// until the missing ones show up and hands the blocks to the writer in
// sequence order.
//
// The merger is also where a broken transfer is detected: a sequence
// number that never arrives leaves a hole that no later block can fill,
// and the response would be truncated.
type merger struct {
	mu   sync.Mutex
	cond *sync.Cond

	// next is the sequence number the merger is waiting for.
	next uint32

	// pending holds the blocks that arrived before their turn.
	pending     map[uint32][]byte
	pendingSize int

	// ready holds the blocks whose turn has come and that wait for the
	// writer.
	ready     [][]byte
	readySize int

	// maxPending and maxReady bound the memory of the two buffers.
	maxPending int
	maxReady   int

	// streamsLeft counts the streams that have not ended yet.
	streamsLeft int

	// err is the error that broke the transfer, if there is one.
	err error
}

// newMerger returns a merger for a transfer with the given number of
// streams.
func newMerger(streams int) *merger {
	return newMergerLimits(streams, maxPendingBytes, maxReadyBytes)
}

// newMergerLimits returns a merger with explicit buffer limits. The tests
// use it to trigger the overflow without allocating megabytes.
func newMergerLimits(streams, maxPending, maxReady int) *merger {
	m := &merger{
		pending:     make(map[uint32][]byte),
		streamsLeft: streams,
		maxPending:  maxPending,
		maxReady:    maxReady,
	}
	m.cond = sync.NewCond(&m.mu)
	return m
}

// Add hands one block to the merger.
//
// A block whose sequence number is below the one the merger is waiting for
// is a duplicate and is dropped: the sequence numbers are unique inside a
// transfer, so a repeated block means that something is wrong upstream,
// and replaying it would corrupt the byte stream.
func (m *merger) Add(seq uint32, payload []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Backpressure: the writer has not caught up yet. Waiting here keeps
	// the memory of the merger bounded, and the wait also ends when the
	// transfer breaks.
	for m.readySize > m.maxReady && m.err == nil {
		m.cond.Wait()
	}
	if m.err != nil {
		return m.err
	}

	switch {
	case seq < m.next:
		// A duplicate of a block that was already delivered.
		return nil
	case seq == m.next:
		m.ready = append(m.ready, payload)
		m.readySize += len(payload)
		m.next++
		// The blocks that were waiting for this one can go now.
		for {
			p, ok := m.pending[m.next]
			if !ok {
				break
			}
			delete(m.pending, m.next)
			m.pendingSize -= len(p)
			m.ready = append(m.ready, p)
			m.readySize += len(p)
			m.next++
		}
		m.cond.Broadcast()
		return nil
	default:
		// Out of order: hold the block until its turn comes.
		if _, dup := m.pending[seq]; dup {
			return nil
		}
		m.pending[seq] = payload
		m.pendingSize += len(payload)
		if m.pendingSize > m.maxPending {
			m.err = fmt.Errorf("%w: %d bytes waiting for seq %d",
				errPendingOverflow, m.pendingSize, m.next)
			m.cond.Broadcast()
			return m.err
		}
		return nil
	}
}

// Next returns the next block in sequence order.
//
// It blocks until a block is ready. It returns io.EOF when every stream
// has ended and the last block has been handed out, and an error when the
// transfer is broken.
func (m *merger) Next() ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	for {
		if m.err != nil {
			return nil, m.err
		}
		if len(m.ready) > 0 {
			payload := m.ready[0]
			// Drop the reference so the payload can be collected.
			m.ready[0] = nil
			m.ready = m.ready[1:]
			m.readySize -= len(payload)
			// A reader may be waiting for room in the ready queue.
			m.cond.Broadcast()
			return payload, nil
		}
		if m.streamsLeft == 0 {
			if len(m.pending) > 0 {
				// The streams ended but a block is missing, so the
				// response is truncated. The pending blocks cannot be
				// written in order and the transfer is broken.
				m.err = fmt.Errorf("%w: seq %d never arrived", errMissingBlock, m.next)
				return nil, m.err
			}
			return nil, io.EOF
		}
		m.cond.Wait()
	}
}

// StreamDone reports that one of the streams ended cleanly.
func (m *merger) StreamDone() {
	m.mu.Lock()
	m.streamsLeft--
	m.cond.Broadcast()
	m.mu.Unlock()
}

// Fail records the error that broke the transfer and wakes up everybody
// that waits on the merger.
func (m *merger) Fail(err error) {
	m.mu.Lock()
	if m.err == nil {
		m.err = err
	}
	m.cond.Broadcast()
	m.mu.Unlock()
}

// transferIDs hands out the identifiers of the striped transfers.
//
// The identifier has to be unique inside the relay process, and it must
// not collide with the identifiers of the transfers that a previous relay
// process left behind on the bridge: a bridge that still holds the state
// of an old transfer would mix the two up. A random epoch in the high half
// of the number and a counter in the low half solve both problems: the
// epoch makes a collision across restarts practically impossible, the
// counter keeps the identifiers apart inside one process.
type transferIDs struct {
	mu      sync.Mutex
	epoch   uint64
	counter uint64
}

const (
	// transferEpochShift is the bit position of the random epoch inside a
	// transfer identifier.
	transferEpochShift = 32

	// transferCounterMask masks the counter half of a transfer
	// identifier.
	transferCounterMask = (1 << transferEpochShift) - 1
)

// newTransferIDs returns a generator with a fresh random epoch.
func newTransferIDs() *transferIDs {
	return &transferIDs{epoch: randomEpoch()}
}

// randomEpoch draws a random epoch.
//
// The epoch is never zero: an identifier of zero could be mistaken for "no
// transfer" on the bridge.
func randomEpoch() uint64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on any supported platform. If it
		// ever does, fall back to the clock: the epoch only has to be
		// unlikely to collide, it does not have to be secret.
		binary.BigEndian.PutUint64(b[:], uint64(time.Now().UnixNano()))
	}
	epoch := binary.BigEndian.Uint64(b[:]) >> transferEpochShift
	if epoch == 0 {
		epoch = 1
	}
	return epoch << transferEpochShift
}

// next returns the identifier of the next striped transfer.
func (g *transferIDs) next() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.counter > transferCounterMask {
		// The counter space of the epoch is exhausted, which takes four
		// billion transfers on one relay and never happens in practice.
		// A new epoch is drawn so the identifiers stay unique anyway.
		for {
			epoch := randomEpoch()
			if epoch != g.epoch {
				g.epoch = epoch
				break
			}
		}
		g.counter = 0
	}
	id := g.epoch | g.counter
	g.counter++
	return id
}

// stripedStream couples a stream with the reader that owns it.
//
// The reader has to stay the same for the whole life of the stream: the
// bridge may push the first block right behind the OK line, and a second
// reader would throw the buffered bytes away, which would corrupt the
// block stream.
type stripedStream struct {
	ch     *Channel
	stream *smux.Stream
	br     *bufio.Reader
}

// stripedTransfer carries one user connection over several channels.
//
// The request travels as raw bytes on the first stream, the response comes
// back as numbered blocks on every stream and is reassembled by the
// merger.
type stripedTransfer struct {
	srv   *Server
	name  string
	conn  net.Conn
	chans []*Channel
	width int
	id    uint64

	// responseDone tells the request direction that the response is
	// over. An error of the request direction after that point is the
	// consequence of the teardown and not a failure of its own.
	responseDone atomic.Bool
}

// bridgeRefusal marks an OPEN that the bridge answered with a refusal.
//
// It is not a channel failure: the bridge understood the request and said
// no. The usual reason is that the local service of the proxy is not
// reachable ("ERR dial local failed"). The channels stay in the pool and
// the transfer is not retried, because the answer is the same every time
// the transfer is started with the same identifier.
type bridgeRefusal struct {
	err error
}

func (b bridgeRefusal) Error() string { return b.err.Error() }

func (b bridgeRefusal) Unwrap() error { return b.err }

// handleStripedConn serves a user connection over several channels.
//
// It is the striped counterpart of handleUserConn: the plain path carries
// the whole connection on one channel, this one spreads it over
// s.cfg.StripeWidth channels.
func (s *Server) handleStripedConn(name, clientID string, conn net.Conn) {
	width := s.cfg.StripeWidth

	// A channel can die between the pick and the opening of the streams.
	// The transfer is then started again with a fresh set of channels.
	// That is only possible here because the request bytes are sent
	// after the streams are open, so nothing has to be replayed.
	for attempt := 0; attempt < maxChannelAttempts; attempt++ {
		chans, err := s.pickMany(clientID, width, s.cfg.QueueTimeout())
		if err != nil {
			s.userRejected.Add(1)
			s.log.Warn("reject user conn: not enough channels",
				"listener", name, "peer", conn.RemoteAddr().String(), "width", width)
			conn.Close()
			return
		}
		s.stripedTransfers.Add(1)

		t := &stripedTransfer{
			srv:   s,
			name:  name,
			conn:  conn,
			chans: chans,
			width: width,
			id:    s.transferIDs.next(),
		}
		streams, dead, err := t.openStreams()
		if err != nil {
			t.closeStreams(streams)
			// The stream slots that the pick reserved are given back,
			// exactly like the plain path does it.
			for _, ch := range chans {
				ch.streams.Add(-1)
			}
			if dead != nil {
				// The channel is gone: drop it so that it is not picked
				// again and the next attempt gets a healthy set.
				s.dropChannel(dead, "striped transfer could not open a stream")
			}
			var refusal bridgeRefusal
			if errors.As(err, &refusal) {
				// The bridge refused the request. The channels are
				// healthy, so none of them was dropped, and the
				// transfer is not retried: the bridge answers the
				// same way for the same identifier.
				s.log.Warn("striped transfer refused",
					"listener", name, "transfer", t.id, "width", width, "err", err)
				conn.Close()
				return
			}
			if attempt == maxChannelAttempts-1 {
				s.log.Warn("striped transfer failed",
					"listener", name, "transfer", t.id, "width", width, "err", err)
				conn.Close()
			}
			continue
		}

		// The stream slots that the pick reserved are given back when
		// the transfer ends.
		defer func() {
			for _, ch := range chans {
				ch.streams.Add(-1)
			}
		}()
		if err := t.runWithStreams(streams); err != nil {
			s.log.Warn("striped transfer failed",
				"listener", name, "transfer", t.id, "width", width, "err", err)
		}
		return
	}
}

// runWithStreams drives the transfer until it ends. The streams are already
// open: the caller retries the transfer with a fresh set of channels when
// the opening fails.
func (t *stripedTransfer) runWithStreams(streams []*stripedStream) error {
	m := newMerger(len(streams))

	var readers sync.WaitGroup
	readers.Add(len(streams))
	for _, s := range streams {
		go func(s *stripedStream) {
			defer readers.Done()
			t.readBlocks(s, m)
		}(s)
	}

	// The request direction runs on its own goroutine: it copies the
	// bytes of the user into the first stream and half-closes every
	// stream when the user is done sending.
	requestDone := make(chan error, 1)
	go func() {
		requestDone <- t.pumpRequest(streams)
	}()

	writeErr := t.writeResponse(m)

	// The transfer is over, one way or another. The streams have to go:
	// a reader that waits on a stream nobody closes would keep the
	// transfer alive forever.
	t.closeStreams(streams)
	// Closing the user connection unblocks the request direction, which
	// would otherwise sit in Read until the user closes its side.
	t.conn.Close()
	readers.Wait()

	// The request direction is only interesting for the logs: a request
	// that breaks closes the streams, which fails the response as well,
	// so the failure is already reported by writeErr.
	if err := <-requestDone; err != nil {
		t.srv.log.Debug("striped request direction ended with an error",
			"listener", t.name, "transfer", t.id, "err", err)
	}
	return writeErr
}

// openStreams opens one stream per channel and runs the striped handshake
// on each of them.
//
// Every stream has to be accepted by the bridge: a transfer that runs on
// fewer streams than it was planned for would wait for blocks that never
// come, so a single refused stream fails the whole transfer.
func (t *stripedTransfer) openStreams() ([]*stripedStream, *Channel, error) {
	streams := make([]*stripedStream, 0, t.width)

	// Open every stream and send its OPEN command before reading any
	// reply.
	//
	// The replies all come back after a single round trip, so the setup
	// costs one RTT instead of one RTT per channel. Waiting for the reply
	// of each stream in turn would make a striped connection slower to
	// establish than a plain one, which is the opposite of what this
	// feature is for.
	for _, ch := range t.chans {
		stream, err := ch.sess.OpenStream()
		if err != nil {
			// The channel is broken: the stream cannot be opened.
			return streams, ch, fmt.Errorf("relay: open stream on channel %d: %w", ch.id, err)
		}
		s := &stripedStream{ch: ch, stream: stream, br: bufio.NewReader(stream)}
		streams = append(streams, s)

		if _, err := fmt.Fprint(stream, openCommand(t.name, t.id, t.width)); err != nil {
			// The channel is broken: the command did not go out.
			return streams, ch, fmt.Errorf("relay: send OPEN on channel %d: %w", ch.id, err)
		}
	}

	// Collect the replies. They are all on their way already, so this
	// returns as soon as the slowest bridge answered.
	for _, s := range streams {
		line, err := s.br.ReadString('\n')
		if err != nil {
			// The channel is broken: no answer came.
			return streams, s.ch, fmt.Errorf("relay: read OPEN reply on channel %d: %w", s.ch.id, err)
		}
		if reply := strings.TrimSpace(line); reply != "OK" {
			// The bridge refused the request. That is an answer, not a
			// broken transport: the channel is still healthy and can
			// carry the next transfer, so it must not be dropped.
			//
			// A refusal is the normal outcome when the local service of
			// the proxy is down ("ERR dial local failed"). Dropping the
			// channel there would destroy a good channel, force the
			// bridge to reconnect and turn a failing backend into a
			// channel churn.
			return streams, nil, bridgeRefusal{err: fmt.Errorf(
				"relay: bridge refused the transfer on channel %d: %s", s.ch.id, reply)}
		}
	}
	return streams, nil, nil
}

// readBlocks reads the blocks of one stream and hands them to the merger.
//
// A stream that ends on a block boundary is the normal end of the
// response. Anything else means the channel died: the byte stream of the
// transfer is cut in the middle and cannot be repaired, so the whole
// transfer fails.
func (t *stripedTransfer) readBlocks(s *stripedStream, m *merger) {
	for {
		seq, payload, err := protocol.ReadBlock(s.br)
		if err != nil {
			if errors.Is(err, io.EOF) {
				m.StreamDone()
				return
			}
			m.Fail(fmt.Errorf("relay: read block on channel %d: %w", s.ch.id, err))
			return
		}
		if err := m.Add(seq, payload); err != nil {
			m.Fail(fmt.Errorf("relay: block %d on channel %d: %w", seq, s.ch.id, err))
			return
		}
	}
}

// writeResponse writes the reassembled blocks to the user connection.
func (t *stripedTransfer) writeResponse(m *merger) error {
	for {
		payload, err := m.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				// Every stream ended and the last block was written:
				// the user gets the end of the response.
				t.responseDone.Store(true)
				closeWrite(t.conn)
				return nil
			}
			// The transfer is broken. The readers may be waiting for
			// room in the merger, they have to be woken up.
			m.Fail(err)
			return err
		}
		if _, err := t.conn.Write(payload); err != nil {
			// The user is gone, the response cannot be delivered.
			err = fmt.Errorf("relay: write to user: %w", err)
			m.Fail(err)
			return err
		}
	}
}

// pumpRequest copies the request of the user into the first stream.
//
// The request travels as raw bytes, the bridge forwards them to the local
// service as they are. Only the first stream carries the request, the
// other streams only carry response blocks.
//
// When the user is done sending, every stream is half-closed: the bridge
// has to see the end of the request on the streams it reads from, and the
// half-close keeps the response direction open.
func (t *stripedTransfer) pumpRequest(streams []*stripedStream) error {
	if _, err := io.Copy(streams[0].stream, t.conn); err != nil {
		if t.responseDone.Load() {
			// The response was already complete: the copy failed
			// because the transfer was torn down.
			return nil
		}
		// The user connection broke: there is nothing left to serve.
		t.closeStreams(streams)
		return fmt.Errorf("relay: copy request: %w", err)
	}
	for _, s := range streams {
		_ = s.stream.CloseWrite()
	}
	return nil
}

// closeStreams closes every stream of the transfer.
func (t *stripedTransfer) closeStreams(streams []*stripedStream) {
	for _, s := range streams {
		_ = s.stream.Close()
	}
}

// closeWrite half-closes the write side of a connection so the peer sees
// the end of the data without losing the other direction.
func closeWrite(conn net.Conn) {
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.CloseWrite()
	}
}

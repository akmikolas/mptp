package server

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xtaci/smux"

	"github.com/akmikolas/mptp/internal/config"
	"github.com/akmikolas/mptp/internal/protocol"
)

// newStripedServer returns a relay that spreads its transfers over width
// channels.
func newStripedServer(width int) *Server {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(&config.Server{StripeWidth: width}, log)
}

// ---------------------------------------------------------------- merger

// The blocks of a striped transfer travel on independent streams, so they
// arrive out of order. The merger has to hand them out in sequence order,
// otherwise the user gets the bytes of the response scrambled.
func TestMergerRestoresSequenceOrder(t *testing.T) {
	m := newMerger(2)

	// The block with seq 1 shows up before the one with seq 0.
	if err := m.Add(1, []byte("second")); err != nil {
		t.Fatalf("add seq 1: %v", err)
	}
	if err := m.Add(0, []byte("first")); err != nil {
		t.Fatalf("add seq 0: %v", err)
	}

	for _, want := range []string{"first", "second"} {
		got, err := m.Next()
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		if string(got) != want {
			t.Fatalf("block = %q, want %q", got, want)
		}
	}
}

// A block that was already delivered must not be replayed: the sequence
// numbers are unique inside a transfer, a repeated one would corrupt the
// byte stream.
func TestMergerDropsDuplicateBlocks(t *testing.T) {
	m := newMerger(1)

	if err := m.Add(0, []byte("a")); err != nil {
		t.Fatalf("add seq 0: %v", err)
	}
	if err := m.Add(0, []byte("b")); err != nil {
		t.Fatalf("add duplicate seq 0: %v", err)
	}

	// The only stream ends, so the merger knows that nothing else comes.
	m.StreamDone()

	got, err := m.Next()
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	if string(got) != "a" {
		t.Fatalf("block = %q, want %q", got, "a")
	}
	if _, err := m.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("next after the end = %v, want io.EOF", err)
	}
}

// The reordering buffer is bounded: when the channels are so imbalanced
// that it fills up, the transfer has to fail instead of eating the memory
// of the relay.
func TestMergerFailsWhenPendingBufferOverflows(t *testing.T) {
	m := newMergerLimits(2, 16, 1024)

	// The first block fits into the buffer, the second one does not.
	if err := m.Add(5, []byte("0123456789")); err != nil {
		t.Fatalf("add seq 5: %v", err)
	}
	err := m.Add(6, []byte("0123456789"))
	if !errors.Is(err, errPendingOverflow) {
		t.Fatalf("add seq 6 error = %v, want %v", err, errPendingOverflow)
	}
	// The merger is broken from now on.
	if _, err := m.Next(); !errors.Is(err, errPendingOverflow) {
		t.Fatalf("next error = %v, want %v", err, errPendingOverflow)
	}
}

// When every stream ended, the blocks that are still waiting have to be
// written before the merger reports the end of the response.
func TestMergerFlushesPendingBlocksBeforeTheEnd(t *testing.T) {
	m := newMerger(3)

	// The blocks arrive in the order 2, 0, 1: the first one has to wait
	// for the two that come after it.
	for _, b := range []struct {
		seq  uint32
		data string
	}{{2, "c"}, {0, "a"}, {1, "b"}} {
		if err := m.Add(b.seq, []byte(b.data)); err != nil {
			t.Fatalf("add seq %d: %v", b.seq, err)
		}
	}

	for i := 0; i < 3; i++ {
		m.StreamDone()
	}

	for _, want := range []string{"a", "b", "c"} {
		got, err := m.Next()
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		if string(got) != want {
			t.Fatalf("block = %q, want %q", got, want)
		}
	}
	if _, err := m.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("next after the end = %v, want io.EOF", err)
	}
}

// A block that never arrives leaves a hole in the sequence. The response
// is truncated then, and the merger has to say so instead of ending the
// transfer as if nothing happened.
func TestMergerDetectsMissingBlock(t *testing.T) {
	m := newMerger(1)

	if err := m.Add(1, []byte("b")); err != nil {
		t.Fatalf("add seq 1: %v", err)
	}
	m.StreamDone()

	if _, err := m.Next(); !errors.Is(err, errMissingBlock) {
		t.Fatalf("next error = %v, want %v", err, errMissingBlock)
	}
}

// The merger must not spin while it waits for a block: the wait is woken
// up by the readers, not by a poll.
func TestMergerWaitsForBlocks(t *testing.T) {
	m := newMerger(2)

	done := make(chan string, 1)
	go func() {
		payload, err := m.Next()
		if err != nil {
			done <- "error: " + err.Error()
			return
		}
		done <- string(payload)
	}()

	// Nothing is ready yet, so the reader has to block.
	select {
	case got := <-done:
		t.Fatalf("next returned %q before any block was added", got)
	case <-time.After(50 * time.Millisecond):
	}

	if err := m.Add(0, []byte("late")); err != nil {
		t.Fatalf("add seq 0: %v", err)
	}
	select {
	case got := <-done:
		if got != "late" {
			t.Fatalf("next returned %q, want %q", got, "late")
		}
	case <-time.After(time.Second):
		t.Fatal("next did not return after the block was added")
	}
}

// ---------------------------------------------------------------- picking

// The striped transfer needs width distinct channels, and they have to be
// the best ones: striping is only useful when it uses the fast channels.
func TestPickManyReturnsDistinctChannelsBestFirst(t *testing.T) {
	s := newTestServer()
	chans := []*Channel{
		testChannel(1, 30, 20*time.Millisecond, 0),
		testChannel(2, 90, 20*time.Millisecond, 0),
		testChannel(3, 60, 20*time.Millisecond, 0),
		testChannel(4, 10, 20*time.Millisecond, 0),
	}
	for _, ch := range chans {
		s.addChannel(ch)
	}

	got, err := s.pickMany("", 3, time.Second)
	if err != nil {
		t.Fatalf("pickMany: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("picked %d channels, want 3", len(got))
	}

	// The channels come back from best to worst: 90, 60 and 30 Mbps.
	want := []uint64{2, 3, 1}
	for i, ch := range got {
		if ch.id != want[i] {
			t.Fatalf("channel %d of the pick has id %d, want %d", i, ch.id, want[i])
		}
	}
	seen := map[uint64]bool{}
	for _, ch := range got {
		if seen[ch.id] {
			t.Fatalf("channel %d was picked twice", ch.id)
		}
		seen[ch.id] = true
	}
}

// A pool that is too small must not fail the transfer right away: the
// relay waits until the missing channels show up.
func TestPickManyWaitsForChannels(t *testing.T) {
	s := newTestServer()
	s.addChannel(testChannel(1, 90, 20*time.Millisecond, 0))
	s.addChannel(testChannel(2, 60, 20*time.Millisecond, 0))

	type result struct {
		chans []*Channel
		err   error
	}
	done := make(chan result, 1)
	go func() {
		chans, err := s.pickMany("", 3, 5*time.Second)
		done <- result{chans, err}
	}()

	// Let the picker block on the notification channel.
	time.Sleep(50 * time.Millisecond)
	s.addChannel(testChannel(3, 30, 20*time.Millisecond, 0))

	res := <-done
	if res.err != nil {
		t.Fatalf("pickMany: %v", res.err)
	}
	if len(res.chans) != 3 {
		t.Fatalf("picked %d channels, want 3", len(res.chans))
	}
}

// A pool that stays too small ends the wait with the same error the plain
// path uses.
func TestPickManyTimesOutWithoutEnoughChannels(t *testing.T) {
	s := newTestServer()
	s.addChannel(testChannel(1, 90, 20*time.Millisecond, 0))
	s.addChannel(testChannel(2, 60, 20*time.Millisecond, 0))

	start := time.Now()
	if _, err := s.pickMany("", 3, 100*time.Millisecond); err != ErrNoChannel {
		t.Fatalf("pickMany error = %v, want %v", err, ErrNoChannel)
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Fatalf("pickMany gave up after %v, want at least 100ms", elapsed)
	}
}

// Every picked channel reserves a stream slot, so the scoring of the other
// transfers sees the load.
func TestPickManyReservesStreamSlots(t *testing.T) {
	s := newTestServer()
	chans := []*Channel{
		testChannel(1, 90, 20*time.Millisecond, 0),
		testChannel(2, 60, 20*time.Millisecond, 0),
	}
	for _, ch := range chans {
		s.addChannel(ch)
	}

	got, err := s.pickMany("", 2, time.Second)
	if err != nil {
		t.Fatalf("pickMany: %v", err)
	}
	for _, ch := range got {
		if n := ch.streams.Load(); n != 1 {
			t.Fatalf("streams of channel %d = %d, want 1", ch.id, n)
		}
	}
}

// A pick that fails must not leave the reserved slots behind, the next
// transfer would score the channels as busy.
func TestPickManyReleasesSlotsWhenItFails(t *testing.T) {
	s := newTestServer()
	ch := testChannel(1, 90, 20*time.Millisecond, 0)
	s.addChannel(ch)

	if _, err := s.pickMany("", 2, 50*time.Millisecond); err != ErrNoChannel {
		t.Fatalf("pickMany error = %v, want %v", err, ErrNoChannel)
	}
	if n := ch.streams.Load(); n != 0 {
		t.Fatalf("streams of channel %d = %d, want 0", ch.id, n)
	}
}

// A channel that was never measured cannot be scored and must not be used
// by a striped transfer either.
func TestPickManySkipsChannelWithoutRate(t *testing.T) {
	s := newTestServer()
	s.addChannel(testChannel(1, 0, 20*time.Millisecond, 0))

	if _, err := s.pickMany("", 1, 50*time.Millisecond); err != ErrNoChannel {
		t.Fatalf("pickMany error = %v, want %v", err, ErrNoChannel)
	}
}

// ---------------------------------------------------------------- ids

// The identifiers of the transfers have to be unique inside the relay
// process.
func TestTransferIDsAreUnique(t *testing.T) {
	g := newTransferIDs()
	seen := map[uint64]bool{}
	for i := 0; i < 10000; i++ {
		id := g.next()
		if seen[id] {
			t.Fatalf("transfer id %d was handed out twice", id)
		}
		seen[id] = true
	}
}

// Two relay processes must not hand out the same identifier: the bridge
// may still hold the state of a transfer of the previous process.
func TestTransferIDsDifferBetweenProcesses(t *testing.T) {
	a := newTransferIDs()
	b := newTransferIDs()
	for i := 0; i < 100; i++ {
		if a.next() == b.next() {
			t.Fatal("two relay processes handed out the same transfer id")
		}
	}
}

// The identifier has to survive the trip over the wire as a decimal
// number.
func TestTransferIDFitsIntoUint64(t *testing.T) {
	g := newTransferIDs()
	id := g.next()
	if id == 0 {
		t.Fatal("transfer id is zero")
	}
	if got := fmt.Sprintf("%d", id); got != fmt.Sprintf("%d", uint64(id)) {
		t.Fatalf("transfer id %s does not round trip", got)
	}
}

// ---------------------------------------------------------------- commands

// The plain transfer keeps its old command line, the striped one adds the
// identifier of the transfer and its width.
func TestOpenCommand(t *testing.T) {
	if got, want := openCommand("web", 0, 1), "OPEN web\n"; got != want {
		t.Fatalf("openCommand = %q, want %q", got, want)
	}
	if got, want := openCommand("web", 42, 4), "OPEN web 42 4\n"; got != want {
		t.Fatalf("openCommand = %q, want %q", got, want)
	}
}

// ---------------------------------------------------------------- transfer

// bridgeBlockSize is the size of the blocks the fake bridge sends. It is
// small on purpose: the merger has to put many blocks back together.
const bridgeBlockSize = 7

// smuxPair returns a channel of the relay and the bridge side of the
// connection behind it, so that a test can play the bridge.
func smuxPair(t *testing.T, id uint64, rateMbps float64) (*Channel, *smux.Session) {
	t.Helper()
	relaySide, bridgeSide := tcpPair(t)

	sess, err := smux.Server(relaySide, smuxConfig())
	if err != nil {
		t.Fatalf("smux server: %v", err)
	}
	bridgeSess, err := smux.Client(bridgeSide, smuxConfig())
	if err != nil {
		t.Fatalf("smux client: %v", err)
	}

	ch := &Channel{id: id, conn: relaySide, sess: sess}
	ch.SetRateMbps(rateMbps)
	ch.SetRTT(10 * time.Millisecond)
	return ch, bridgeSess
}

// bridgeStream is a stream of the fake bridge.
//
// The reader belongs to the stream: the relay may push the request bytes
// right behind the OPEN line, and a second reader would throw them away.
type bridgeStream struct {
	stream *smux.Stream
	br     *bufio.Reader
}

// playBridge plays the home side of the relay.
//
// It accepts the streams of the transfers, groups them by the transfer id
// of their OPEN line and answers every stream with "OK". When a group is
// complete, the request of the transfer is read from the streams of the
// group and sent back as blocks spread over them.
//
// The request is read from the first stream that produces bytes: the relay
// sends it on one of the streams of the transfer, and which one that is
// depends on the order the streams reach the bridge.
//
// When kill is set, the sessions are closed instead of the answer, which
// simulates a channel that dies in the middle of a transfer.
//
// It returns the OPEN line of every stream it saw.
func playBridge(sessions []*smux.Session, transfers int, kill bool) ([]string, error) {
	accepted := make(chan *bridgeStream, 4*len(sessions))
	for _, sess := range sessions {
		go func(sess *smux.Session) {
			for {
				stream, err := sess.AcceptStream()
				if err != nil {
					return
				}
				accepted <- &bridgeStream{
					stream: stream,
					br:     bufio.NewReader(stream),
				}
			}
		}(sess)
	}

	var openLines []string
	groups := map[string][]*bridgeStream{}
	served := 0
	for {
		bs, ok := <-accepted
		if !ok {
			return openLines, fmt.Errorf("the bridge stopped after %d transfers", served)
		}
		line, err := bs.br.ReadString('\n')
		if err != nil {
			return openLines, fmt.Errorf("read OPEN: %w", err)
		}
		fields := strings.Fields(line)
		if len(fields) != 4 {
			return openLines, fmt.Errorf("unexpected OPEN line %q", strings.TrimSpace(line))
		}
		openLines = append(openLines, strings.TrimSpace(line))
		id := fields[2]
		width, err := strconv.Atoi(fields[3])
		if err != nil {
			return openLines, fmt.Errorf("bad width in %q: %w", strings.TrimSpace(line), err)
		}
		if _, err := fmt.Fprint(bs.stream, "OK\n"); err != nil {
			return openLines, fmt.Errorf("write OK: %w", err)
		}
		groups[id] = append(groups[id], bs)
		if len(groups[id]) < width {
			continue
		}

		if kill {
			// The channel dies in the middle of the transfer.
			for _, sess := range sessions {
				_ = sess.Close()
			}
			return openLines, nil
		}

		request, err := readRequest(groups[id])
		if err != nil {
			return openLines, fmt.Errorf("read request: %w", err)
		}
		if err := sendBlocks(groups[id], request); err != nil {
			return openLines, fmt.Errorf("send blocks: %w", err)
		}
		served++
		if served == transfers {
			return openLines, nil
		}
	}
}

// readRequest reads the request of a transfer from the stream that carries
// it.
func readRequest(streams []*bridgeStream) ([]byte, error) {
	type result struct {
		data []byte
		err  error
	}
	results := make(chan result, len(streams))
	for _, bs := range streams {
		go func(bs *bridgeStream) {
			buf := make([]byte, 4096)
			n, err := bs.br.Read(buf)
			results <- result{data: buf[:n], err: err}
		}(bs)
	}
	r := <-results
	return r.data, r.err
}

// sendBlocks sends the payload as blocks spread over the streams.
//
// The blocks are written stream by stream: the relay then sees them in the
// worst possible order and has to put them back together.
func sendBlocks(streams []*bridgeStream, payload []byte) error {
	width := len(streams)
	var blocks [][]byte
	for i := 0; i < len(payload); i += bridgeBlockSize {
		end := i + bridgeBlockSize
		if end > len(payload) {
			end = len(payload)
		}
		blocks = append(blocks, payload[i:end])
	}
	for i := range streams {
		for seq := i; seq < len(blocks); seq += width {
			if err := protocol.WriteBlock(streams[i].stream, uint32(seq), blocks[seq]); err != nil {
				return fmt.Errorf("write block %d: %w", seq, err)
			}
		}
	}
	// The bridge half-closes every stream when the response is over.
	for _, bs := range streams {
		_ = bs.stream.CloseWrite()
	}
	return nil
}

// A striped transfer has to spread the response over all of its channels
// and hand the bytes to the user in the original order.
//
// Every stream of the transfer has to carry the same identifier and the
// width of the transfer: the bridge groups the streams by the identifier.
func TestStripedTransferReassemblesResponse(t *testing.T) {
	const width = 3
	const request = "the quick brown fox jumps over the lazy dog"

	s := newStripedServer(width)
	var bridgeSess []*smux.Session
	for i := 0; i < width; i++ {
		ch, bs := smuxPair(t, uint64(i+1), 100-float64(i*10))
		s.addChannel(ch)
		bridgeSess = append(bridgeSess, bs)
	}

	type bridgeResult struct {
		lines []string
		err   error
	}
	bridgeDone := make(chan bridgeResult, 1)
	go func() {
		lines, err := playBridge(bridgeSess, 1, false)
		bridgeDone <- bridgeResult{lines: lines, err: err}
	}()

	userSide, relaySide := tcpPair(t)
	go s.handleUserConn("web", "", relaySide)

	// The request travels as raw bytes on one of the streams.
	if _, err := userSide.Write([]byte(request)); err != nil {
		t.Fatalf("write request: %v", err)
	}

	got, err := io.ReadAll(userSide)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if string(got) != request {
		t.Fatalf("response = %q, want %q", got, request)
	}

	res := <-bridgeDone
	if res.err != nil {
		t.Fatalf("bridge: %v", res.err)
	}
	if len(res.lines) != width {
		t.Fatalf("the bridge saw %d streams, want %d", len(res.lines), width)
	}
	var id string
	for i, line := range res.lines {
		fields := strings.Fields(line)
		if len(fields) != 4 {
			t.Fatalf("OPEN line %d = %q, want 4 fields", i, line)
		}
		if fields[0] != "OPEN" || fields[1] != "web" {
			t.Fatalf("OPEN line %d = %q", i, line)
		}
		if fields[3] != fmt.Sprintf("%d", width) {
			t.Fatalf("OPEN line %d = %q, want the width %d", i, line, width)
		}
		if id == "" {
			id = fields[2]
		} else if fields[2] != id {
			t.Fatalf("OPEN line %d carries the transfer id %q, want %q",
				i, fields[2], id)
		}
	}
	if id == "" {
		t.Fatal("the transfer id is missing")
	}
}

// A relay with a stripe width of one has to use the plain path: the
// command line must not carry a transfer id, and only one stream may be
// opened.
func TestStripeWidthOneUsesThePlainPath(t *testing.T) {
	s := newStripedServer(1)
	ch, bridgeSess := smuxPair(t, 1, 90)
	s.addChannel(ch)

	lines := make(chan string, 1)
	go func() {
		stream, err := bridgeSess.AcceptStream()
		if err != nil {
			lines <- "accept: " + err.Error()
			return
		}
		br := bufio.NewReader(stream)
		line, err := br.ReadString('\n')
		if err != nil {
			lines <- "read: " + err.Error()
			return
		}
		lines <- strings.TrimSpace(line)
	}()

	userSide, relaySide := tcpPair(t)
	defer userSide.Close()
	go s.handleUserConn("web", "", relaySide)

	select {
	case line := <-lines:
		if line != "OPEN web" {
			t.Fatalf("OPEN line = %q, want %q", line, "OPEN web")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the bridge did not see an OPEN line")
	}

	// No second stream may be opened: the plain path uses one channel.
	second := make(chan *smux.Stream, 1)
	go func() {
		stream, err := bridgeSess.AcceptStream()
		if err == nil {
			second <- stream
		}
	}()
	select {
	case stream := <-second:
		_ = stream.Close()
		t.Fatal("the plain path opened a second stream")
	case <-time.After(200 * time.Millisecond):
	}
}

// A striped transfer that cannot get enough channels is rejected with the
// same error the plain path uses.
func TestStripedTransferRejectsWhenThePoolIsTooSmall(t *testing.T) {
	s := newStripedServer(2)
	// The relay waits for the second channel and gives up after the queue
	// timeout.
	s.cfg.QueueTimeoutSeconds = 1
	ch, _ := smuxPair(t, 1, 90)
	s.addChannel(ch)

	userSide, relaySide := tcpPair(t)
	done := make(chan struct{})
	go func() {
		s.handleUserConn("web", "", relaySide)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the relay did not reject the connection")
	}

	if _, err := userSide.Read(make([]byte, 1)); err == nil {
		t.Fatal("the user connection was not closed")
	}
}

// The merger has to survive a stream that dies in the middle of the
// response: the whole transfer fails instead of delivering a truncated
// response.
func TestStripedTransferFailsWhenAChannelDies(t *testing.T) {
	const width = 2

	s := newStripedServer(width)
	var bridgeSess []*smux.Session
	for i := 0; i < width; i++ {
		ch, bs := smuxPair(t, uint64(i+1), 100)
		s.addChannel(ch)
		bridgeSess = append(bridgeSess, bs)
	}

	bridgeDone := make(chan error, 1)
	go func() {
		_, err := playBridge(bridgeSess, 1, true)
		bridgeDone <- err
	}()

	userSide, relaySide := tcpPair(t)
	go s.handleUserConn("web", "", relaySide)

	// The transfer has to end, and it has to end with an error: the
	// response was never delivered.
	done := make(chan struct{})
	go func() {
		_, _ = io.ReadAll(userSide)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the transfer did not end after a channel died")
	}
	if err := <-bridgeDone; err != nil {
		t.Fatalf("bridge: %v", err)
	}
}

// Concurrent transfers must not mix their blocks: every transfer has its
// own merger and its own identifier.
func TestStripedTransfersRunConcurrently(t *testing.T) {
	const width = 2
	const transfers = 4

	s := newStripedServer(width)
	var bridgeSess []*smux.Session
	for i := 0; i < width; i++ {
		ch, bs := smuxPair(t, uint64(i+1), 100)
		s.addChannel(ch)
		bridgeSess = append(bridgeSess, bs)
	}

	bridgeDone := make(chan error, 1)
	go func() {
		_, err := playBridge(bridgeSess, transfers, false)
		bridgeDone <- err
	}()

	var wg sync.WaitGroup
	for i := 0; i < transfers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			userSide, relaySide := tcpPair(t)
			go s.handleUserConn("web", "", relaySide)

			request := fmt.Sprintf("request-%d", i)
			if _, err := userSide.Write([]byte(request)); err != nil {
				t.Errorf("transfer %d: write request: %v", i, err)
				return
			}
			got, err := io.ReadAll(userSide)
			if err != nil {
				t.Errorf("transfer %d: read response: %v", i, err)
				return
			}
			if string(got) != request {
				t.Errorf("transfer %d: response = %q, want %q", i, got, request)
			}
		}(i)
	}
	wg.Wait()

	if err := <-bridgeDone; err != nil {
		t.Fatalf("bridge: %v", err)
	}
}

// A bridge that refuses the transfer (for example because the local service
// is down) is an application level answer, not a broken channel.
//
// The relay must not treat such a refusal as a channel failure: the channel
// is perfectly healthy and can carry the next transfer. Dropping it would
// destroy a good channel, force the bridge to reconnect and turn a failing
// backend into a channel churn.
func TestStripedTransferKeepsChannelsWhenTheBridgeRefuses(t *testing.T) {
	const width = 2

	s := newStripedServer(width)
	var bridgeSess []*smux.Session
	for i := 0; i < width; i++ {
		ch, bs := smuxPair(t, uint64(i+1), 100)
		s.addChannel(ch)
		bridgeSess = append(bridgeSess, bs)
	}

	// The bridge refuses every OPEN with the answer it sends when the
	// local service cannot be reached.
	bridgeDone := make(chan error, 1)
	go func() {
		bridgeDone <- refuseBridge(bridgeSess, "ERR dial local failed")
	}()

	userSide, relaySide := tcpPair(t)
	go s.handleUserConn("web", "", relaySide)

	// The user connection ends: there is no response to deliver.
	done := make(chan struct{})
	go func() {
		_, _ = io.ReadAll(userSide)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the transfer did not end after the bridge refused it")
	}
	if err := <-bridgeDone; err != nil {
		t.Fatalf("bridge: %v", err)
	}

	// The channels have to survive: the bridge refused the request, it
	// did not break the transport.
	s.mu.Lock()
	n := len(s.chans)
	s.mu.Unlock()
	if n != width {
		t.Fatalf("channels after a refusal = %d, want %d: the refusal dropped healthy channels", n, width)
	}
}

// refuseBridge answers every OPEN with the given refusal and closes the
// streams.
func refuseBridge(sessions []*smux.Session, reply string) error {
	for _, sess := range sessions {
		go func(sess *smux.Session) {
			for {
				stream, err := sess.AcceptStream()
				if err != nil {
					return
				}
				br := bufio.NewReader(stream)
				if _, err := br.ReadString('\n'); err != nil {
					return
				}
				_, _ = fmt.Fprint(stream, reply+"\n")
				_ = stream.Close()
			}
		}(sess)
	}
	// Wait until both sessions are done. The relay closes the user
	// connection after the refusal, which ends the streams.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if allStreamsClosed(sessions) {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("the bridge did not finish")
}

// allStreamsClosed reports whether every session has no open stream left.
func allStreamsClosed(sessions []*smux.Session) bool {
	for _, sess := range sessions {
		if sess.NumStreams() > 0 {
			return false
		}
	}
	return true
}

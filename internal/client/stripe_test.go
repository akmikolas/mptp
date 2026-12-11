package client

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xtaci/smux"

	"github.com/akmikolas/mptp/internal/config"
	"github.com/akmikolas/mptp/internal/protocol"
)

// serveBridgeStreams hands the next n accepted streams to the bridge's
// command loop.
func serveBridgeStreams(t *testing.T, bridge *smux.Session, c *Client, n int) {
	t.Helper()
	go func() {
		for i := 0; i < n; i++ {
			stream, err := bridge.AcceptStream()
			if err != nil {
				return
			}
			go c.handleStream(stream)
		}
	}()
}

// payloadServer starts a TCP service that writes the payload once the
// returned channel is closed and then closes the connection.
//
// The payload is held back so the test can look at the state of the
// transfer while the response is still on its way.
func payloadServer(t *testing.T, payload []byte) (string, chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	release := make(chan struct{})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				<-release
				_, _ = conn.Write(payload)
			}()
		}
	}()
	return ln.Addr().String(), release
}

// echoOnceServer starts a TCP service that answers every request with the
// bytes it received and then closes the connection.
func echoOnceServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				buf := make([]byte, 4096)
				n, err := conn.Read(buf)
				if err != nil {
					return
				}
				_, _ = conn.Write(buf[:n])
			}()
		}
	}()
	return ln.Addr().String()
}

// silentServer starts a TCP service that accepts connections and never
// says anything.
func silentServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
		}
	}()
	return ln.Addr().String()
}

// stripedBlock is one block of a transfer and the stream it came from.
type stripedBlock struct {
	seq     uint32
	payload []byte
	stream  int
}

// readBlocks reads the blocks of every stream of a transfer until all of
// them ended.
//
// The blocks of the different streams arrive interleaved, so the streams
// have to be read in parallel: a stream that does not carry the next block
// would block the reader of the stream that does.
func readBlocks(t *testing.T, readers []*bufio.Reader) []stripedBlock {
	t.Helper()
	var mu sync.Mutex
	var blocks []stripedBlock
	var wg sync.WaitGroup
	for i, br := range readers {
		wg.Add(1)
		go func(i int, br *bufio.Reader) {
			defer wg.Done()
			for {
				seq, data, err := protocol.ReadBlock(br)
				if err != nil {
					if errors.Is(err, io.EOF) {
						return
					}
					t.Errorf("read block on stream %d: %v", i, err)
					return
				}
				mu.Lock()
				blocks = append(blocks, stripedBlock{seq: seq, payload: data, stream: i})
				mu.Unlock()
			}
		}(i, br)
	}
	wg.Wait()
	return blocks
}

// transferStreams returns the streams of a transfer in the order they
// joined it.
func transferStreams(t *testing.T, c *Client, id uint64) []*smux.Stream {
	t.Helper()
	c.transfers.mu.Lock()
	tr, ok := c.transfers.items[id]
	c.transfers.mu.Unlock()
	if !ok {
		t.Fatalf("transfer %d is not in the registry", id)
	}
	return tr.streamSnapshot()
}

// waitTransferStreams waits until the transfer holds the wanted number of
// streams.
//
// The bridge answers "OK" before it attaches the stream to the transfer: the
// manager may write a block to a stream as soon as it is attached, and a
// block is written in two parts, so the answer has to be on the wire before
// the stream joins. The answer therefore says nothing about the attachment,
// the test has to wait for it.
func waitTransferStreams(t *testing.T, c *Client, id uint64, want int) []*smux.Stream {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		streams := transferStreams(t, c, id)
		if len(streams) == want {
			return streams
		}
		time.Sleep(5 * time.Millisecond)
	}
	streams := transferStreams(t, c, id)
	t.Fatalf("transfer has %d streams, want %d", len(streams), want)
	return nil
}

// waitTransferCount waits until the registry holds the wanted number of
// transfers.
func waitTransferCount(t *testing.T, c *Client, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if c.transfers.count() == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("registry holds %d transfers, want %d", c.transfers.count(), want)
}

// openStripedStream opens a stream of a transfer and waits for the answer
// of the bridge.
func openStripedStream(t *testing.T, relay *smux.Session, name string, id uint64, width int) (*smux.Stream, *bufio.Reader) {
	t.Helper()
	stream, err := relay.OpenStream()
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if _, err := fmt.Fprintf(stream, "OPEN %s %d %d\n", name, id, width); err != nil {
		t.Fatalf("write open: %v", err)
	}
	br := bufio.NewReader(stream)
	_ = stream.SetReadDeadline(time.Now().Add(15 * time.Second))
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	if strings.TrimSpace(line) != "OK" {
		t.Fatalf("reply = %q, want OK", line)
	}
	return stream, br
}

// The response of a striped transfer is split into blocks and spread over
// the streams: block j goes to the stream at position j mod width, and the
// blocks carry the response in their original order.
func TestStripedTransferSplitsAndRotates(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 20000)
	addr, release := payloadServer(t, payload)
	c := testClient(t, config.Proxy{Name: "burst", Local: addr})
	relay, bridge := smuxPair(t)

	const width = 3
	const id = 4242
	serveBridgeStreams(t, bridge, c, width)

	streams := make([]*smux.Stream, width)
	readers := make([]*bufio.Reader, width)
	for i := 0; i < width; i++ {
		s, br := openStripedStream(t, relay, "burst", id, width)
		streams[i] = s
		readers[i] = br
	}

	// The transfer exists as soon as the first OPEN arrived.
	waitTransferCount(t, c, 1)

	// The streams of the transfer are the ones the relay opened.
	waitTransferStreams(t, c, id, width)

	close(release)
	blocks := readBlocks(t, readers)
	if len(blocks) < width {
		t.Fatalf("got %d blocks, want at least %d", len(blocks), width)
	}

	sort.Slice(blocks, func(i, j int) bool { return blocks[i].seq < blocks[j].seq })
	var got []byte
	// The blocks take turns: every residue class of the sequence number
	// belongs to one stream, and the classes use different streams.
	carrier := make(map[uint32]int)
	for i, b := range blocks {
		if int(b.seq) != i {
			t.Fatalf("block %d has the sequence number %d", i, b.seq)
		}
		if len(b.payload) > protocol.MaxBlockSize {
			t.Fatalf("block %d carries %d bytes, want at most %d",
				b.seq, len(b.payload), protocol.MaxBlockSize)
		}
		residue := b.seq % uint32(width)
		prev, ok := carrier[residue]
		if ok {
			if prev != b.stream {
				t.Fatalf("block %d went to stream %d, want stream %d like the other blocks of its turn",
					b.seq, b.stream, prev)
			}
		} else {
			carrier[residue] = b.stream
		}
		got = append(got, b.payload...)
	}
	if len(carrier) != width {
		t.Fatalf("the blocks used %d streams, want %d", len(carrier), width)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("reassembled %d bytes, want %d", len(got), len(payload))
	}

	// The transfer is over, so it must be gone from the registry.
	waitTransferCount(t, c, 0)
}

// A plain "OPEN <name>" still tunnels the bytes as they are: the single
// channel path may not change.
func TestStripedOpenWithoutTransferIdKeepsSingleChannel(t *testing.T) {
	addr := echoServer(t)
	c := testClient(t, config.Proxy{Name: "echo", Local: addr})
	relay, bridge := smuxPair(t)
	serveBridgeStreams(t, bridge, c, 1)

	stream, err := relay.OpenStream()
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if _, err := fmt.Fprint(stream, "OPEN echo\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	br := bufio.NewReader(stream)
	_ = stream.SetReadDeadline(time.Now().Add(10 * time.Second))
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read ok: %v", err)
	}
	if strings.TrimSpace(line) != "OK" {
		t.Fatalf("reply = %q, want OK", line)
	}

	// The bytes come back raw, they are not blocks.
	payload := []byte("hello tunnel")
	if _, err := stream.Write(payload); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(br, got); err != nil {
		t.Fatalf("read payload: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload = %q, want %q", got, payload)
	}
	if c.transfers.count() != 0 {
		t.Fatalf("registry holds %d transfers, want 0", c.transfers.count())
	}
}

// A command the bridge does not understand ends the stream with an error.
func TestStripedOpenBadRequest(t *testing.T) {
	c := testClient(t)
	relay, bridge := smuxPair(t)
	serveBridgeStreams(t, bridge, c, 7)

	lines := []string{
		"OPEN burst 1\n",     // one field too few
		"OPEN burst 1 2 3\n", // one field too many
		"OPEN burst x 2\n",   // the transfer id is not a number
		"OPEN burst 1 1\n",   // a striped transfer needs at least two channels
		"OPEN burst 1 0\n",   // a width of zero makes no sense
		"OPEN burst 1 999\n", // more channels than the pool can hold
		"PING burst 1 2\n",   // not an OPEN at all
	}
	for _, cmd := range lines {
		stream, err := relay.OpenStream()
		if err != nil {
			t.Fatalf("open stream: %v", err)
		}
		if _, err := fmt.Fprint(stream, cmd); err != nil {
			t.Fatalf("write %q: %v", cmd, err)
		}
		_ = stream.SetReadDeadline(time.Now().Add(10 * time.Second))
		line, err := bufio.NewReader(stream).ReadString('\n')
		if err != nil {
			t.Fatalf("read reply for %q: %v", cmd, err)
		}
		if strings.TrimSpace(line) != "ERR bad request" {
			t.Fatalf("reply for %q = %q, want ERR bad request", cmd, line)
		}
	}
	if c.transfers.count() != 0 {
		t.Fatalf("registry holds %d transfers, want 0", c.transfers.count())
	}
}

// A striped transfer for a proxy the bridge does not know is refused.
func TestStripedOpenUnknownProxy(t *testing.T) {
	c := testClient(t)
	relay, bridge := smuxPair(t)
	serveBridgeStreams(t, bridge, c, 1)

	stream, err := relay.OpenStream()
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if _, err := fmt.Fprint(stream, "OPEN nope 7 2\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = stream.SetReadDeadline(time.Now().Add(10 * time.Second))
	line, err := bufio.NewReader(stream).ReadString('\n')
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	if strings.TrimSpace(line) != "ERR unknown proxy" {
		t.Fatalf("reply = %q, want ERR unknown proxy", line)
	}
	if c.transfers.count() != 0 {
		t.Fatalf("registry holds %d transfers, want 0", c.transfers.count())
	}
}

// A local service that cannot be reached fails the transfer, and no
// transfer is left behind.
func TestStripedOpenDialFailure(t *testing.T) {
	c := testClient(t, config.Proxy{Name: "dead", Local: "127.0.0.1:1"})
	relay, bridge := smuxPair(t)
	serveBridgeStreams(t, bridge, c, 1)

	stream, err := relay.OpenStream()
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if _, err := fmt.Fprint(stream, "OPEN dead 7 2\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = stream.SetReadDeadline(time.Now().Add(10 * time.Second))
	line, err := bufio.NewReader(stream).ReadString('\n')
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	if strings.TrimSpace(line) != "ERR dial local failed" {
		t.Fatalf("reply = %q, want ERR dial local failed", line)
	}
	waitTransferCount(t, c, 0)
}

// The first OPEN of a transfer dials the local service, the following ones
// join the transfer that is already running.
func TestStripedRegistryJoinsRunningTransfer(t *testing.T) {
	addr, release := payloadServer(t, bytes.Repeat([]byte("x"), 4096))
	c := testClient(t, config.Proxy{Name: "burst", Local: addr})
	relay, bridge := smuxPair(t)

	const width = 2
	const id = 99
	serveBridgeStreams(t, bridge, c, width)

	streams := make([]*smux.Stream, width)
	readers := make([]*bufio.Reader, width)
	for i := 0; i < width; i++ {
		s, br := openStripedStream(t, relay, "burst", id, width)
		streams[i] = s
		readers[i] = br
		// Every OPEN of the transfer has to find the same transfer, no
		// matter which one arrived first.
		if got := c.transfers.count(); got != 1 {
			t.Fatalf("after %d streams the registry holds %d transfers, want 1", i+1, got)
		}
	}
	// The bridge answers "OK" before it attaches the stream, so the answer
	// says nothing about the attachment yet.
	waitTransferStreams(t, c, id, width)

	close(release)
	readBlocks(t, readers)
	waitTransferCount(t, c, 0)
}

// The bytes the relay sends are copied into the local connection.
func TestStripedInboundCopy(t *testing.T) {
	addr := echoOnceServer(t)
	c := testClient(t, config.Proxy{Name: "echo", Local: addr})
	relay, bridge := smuxPair(t)

	const width = 2
	const id = 5
	serveBridgeStreams(t, bridge, c, width)

	streams := make([]*smux.Stream, width)
	readers := make([]*bufio.Reader, width)
	for i := 0; i < width; i++ {
		s, br := openStripedStream(t, relay, "echo", id, width)
		streams[i] = s
		readers[i] = br
	}

	payload := []byte("ping")
	if _, err := streams[0].Write(payload); err != nil {
		t.Fatalf("write payload: %v", err)
	}

	blocks := readBlocks(t, readers)
	sort.Slice(blocks, func(i, j int) bool { return blocks[i].seq < blocks[j].seq })
	var got []byte
	for _, b := range blocks {
		got = append(got, b.payload...)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("the local service answered %q, want %q", got, payload)
	}
}

// A transfer that never gets all of its streams is dropped, so the
// registry does not fill up with transfers that will never run.
func TestStripedTimeoutDropsTransfer(t *testing.T) {
	addr := echoServer(t)
	c := testClient(t, config.Proxy{Name: "echo", Local: addr})
	// The transfer announces two channels but only one shows up, so the
	// bridge has to give up on it.
	c.stripe.stream = 200 * time.Millisecond
	relay, bridge := smuxPair(t)
	serveBridgeStreams(t, bridge, c, 1)

	// The transfer announces two channels but only one shows up.
	stream, err := relay.OpenStream()
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if _, err := fmt.Fprint(stream, "OPEN echo 11 2\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	br := bufio.NewReader(stream)
	_ = stream.SetReadDeadline(time.Now().Add(10 * time.Second))
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	if strings.TrimSpace(line) != "OK" {
		t.Fatalf("reply = %q, want OK", line)
	}
	waitTransferCount(t, c, 1)
	waitTransferCount(t, c, 0)
}

// A relay that gives up closes its streams: the bridge has to notice and
// drop the transfer instead of keeping a zombie.
func TestStripedRelayAbandonsTransfer(t *testing.T) {
	addr := silentServer(t)
	c := testClient(t, config.Proxy{Name: "silent", Local: addr})
	// The local service never answers, so only the idle timeout can end
	// the transfer.
	c.stripe.idle = 300 * time.Millisecond
	c.stripe.poll = 50 * time.Millisecond
	relay, bridge := smuxPair(t)

	const width = 2
	const id = 21
	serveBridgeStreams(t, bridge, c, width)

	streams := make([]*smux.Stream, width)
	for i := 0; i < width; i++ {
		s, _ := openStripedStream(t, relay, "silent", id, width)
		streams[i] = s
	}
	waitTransferCount(t, c, 1)

	// The relay closes its streams and never comes back.
	for _, s := range streams {
		_ = s.Close()
	}
	waitTransferCount(t, c, 0)
}

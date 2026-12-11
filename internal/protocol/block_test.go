package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

// A block must survive the round trip byte for byte, header included.
func TestBlockRoundTrip(t *testing.T) {
	payloads := [][]byte{
		[]byte("x"),
		bytes.Repeat([]byte{'P'}, MaxBlockSize),
		bytes.Repeat([]byte{0x00, 0xff, 0x7f}, 1000),
	}
	for i, payload := range payloads {
		var buf bytes.Buffer
		if err := WriteBlock(&buf, uint32(i), payload); err != nil {
			t.Fatalf("WriteBlock: %v", err)
		}
		seq, got, err := ReadBlock(&buf)
		if err != nil {
			t.Fatalf("ReadBlock: %v", err)
		}
		if seq != uint32(i) {
			t.Fatalf("seq = %d, want %d", seq, i)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("payload mismatch for block %d", i)
		}
	}
}

// The header layout is part of the wire format: little endian sequence
// number, little endian length, payload.
func TestBlockHeaderLayout(t *testing.T) {
	payload := []byte("hello")
	var buf bytes.Buffer
	if err := WriteBlock(&buf, 0x01020304, payload); err != nil {
		t.Fatalf("WriteBlock: %v", err)
	}
	raw := buf.Bytes()
	if len(raw) != BlockHeaderSize+len(payload) {
		t.Fatalf("encoded length = %d, want %d", len(raw), BlockHeaderSize+len(payload))
	}
	if got := binary.LittleEndian.Uint32(raw[0:4]); got != 0x01020304 {
		t.Fatalf("seq in header = %#x, want %#x", got, 0x01020304)
	}
	if got := binary.LittleEndian.Uint32(raw[4:8]); got != uint32(len(payload)) {
		t.Fatalf("len in header = %d, want %d", got, len(payload))
	}
}

// A block that claims more payload than the format allows must be rejected
// instead of allocating the announced size.
func TestReadBlockRejectsOversizedPayload(t *testing.T) {
	var raw [BlockHeaderSize]byte
	binary.LittleEndian.PutUint32(raw[0:4], 0)
	binary.LittleEndian.PutUint32(raw[4:8], MaxBlockSize+1)
	if _, _, err := ReadBlock(bytes.NewReader(raw[:])); err == nil {
		t.Fatal("ReadBlock accepted an oversized payload")
	}
}

// An empty payload is not a valid block: it would be indistinguishable from
// a stream that ended on a block boundary.
func TestWriteBlockRejectsEmptyPayload(t *testing.T) {
	if err := WriteBlock(&bytes.Buffer{}, 0, nil); err == nil {
		t.Fatal("WriteBlock accepted an empty payload")
	}
	if err := WriteBlock(&bytes.Buffer{}, 0, make([]byte, MaxBlockSize+1)); err == nil {
		t.Fatal("WriteBlock accepted an oversized payload")
	}
}

// A stream that ends in the middle of a block is a protocol error. Handing
// the truncated response to the user would be worse than failing.
func TestReadBlockRejectsTruncatedPayload(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteBlock(&buf, 7, bytes.Repeat([]byte{'P'}, 100)); err != nil {
		t.Fatalf("WriteBlock: %v", err)
	}
	raw := buf.Bytes()
	// Cut the payload in half.
	_, _, err := ReadBlock(bytes.NewReader(raw[:BlockHeaderSize+50]))
	if err == nil {
		t.Fatal("ReadBlock accepted a truncated payload")
	}
	if errors.Is(err, io.EOF) {
		t.Fatalf("a truncated block must not be reported as a clean EOF: %v", err)
	}
}

// A clean end of stream on a block boundary is the normal way for the
// response to end.
func TestReadBlockCleanEOF(t *testing.T) {
	_, _, err := ReadBlock(bytes.NewReader(nil))
	if !errors.Is(err, io.EOF) {
		t.Fatalf("err = %v, want io.EOF", err)
	}
}

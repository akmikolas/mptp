package protocol

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// The frame type numbers are part of the wire contract: the relay and the
// bridge are deployed independently, so a silent renumbering would make an
// upgraded relay talk to an old bridge and fail the handshake in a way that
// is very hard to debug.
func TestFrameTypeNumbers(t *testing.T) {
	cases := []struct {
		name string
		got  byte
		want byte
	}{
		{"TypeHello", TypeHello, 1},
		{"TypeHelloOK", TypeHelloOK, 2},
		{"TypeAuthErr", TypeAuthErr, 3},
		{"TypeProbe", TypeProbe, 4},
		{"TypeProbeAck", TypeProbeAck, 5},
		{"TypePing", TypePing, 6},
		{"TypePong", TypePong, 7},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, tc.got, tc.want)
		}
	}
}

// A ping nonce has to survive the round trip byte for byte: the relay
// matches the pong payload against the nonce it sent to make sure the
// answer belongs to that ping.
func TestPingPongRoundtrip(t *testing.T) {
	var buf bytes.Buffer
	nonce := []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88}
	if err := WriteFrame(&buf, TypePing, nonce); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	typ, got, err := ReadFrame(&buf)
	if err != nil {
		t.Fatalf("read ping: %v", err)
	}
	if typ != TypePing {
		t.Fatalf("type = %d, want %d", typ, TypePing)
	}
	if !bytes.Equal(got, nonce) {
		t.Fatalf("payload = %x, want %x", got, nonce)
	}
	if err := WriteFrame(&buf, TypePong, got); err != nil {
		t.Fatalf("write pong: %v", err)
	}
	typ, pong, err := ReadFrame(&buf)
	if err != nil {
		t.Fatalf("read pong: %v", err)
	}
	if typ != TypePong {
		t.Fatalf("type = %d, want %d", typ, TypePong)
	}
	if !bytes.Equal(pong, nonce) {
		t.Fatalf("pong payload = %x, want %x", pong, nonce)
	}
}

// The relay sends the ping and the probe back to back, so both frames can
// already sit in the socket buffer when the bridge starts reading. Reading
// them one after another must not mix up their payloads.
func TestPingBeforeProbeStaysOrdered(t *testing.T) {
	var buf bytes.Buffer
	nonce := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	if err := WriteFrame(&buf, TypePing, nonce); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	hdr := make([]byte, 4)
	binary.LittleEndian.PutUint32(hdr, uint32(2*ProbeChunkSize))
	if err := WriteFrame(&buf, TypeProbe, hdr); err != nil {
		t.Fatalf("write probe: %v", err)
	}

	typ, payload, err := ReadFrame(&buf)
	if err != nil {
		t.Fatalf("read ping: %v", err)
	}
	if typ != TypePing || !bytes.Equal(payload, nonce) {
		t.Fatalf("first frame = type %d payload %x, want ping %x", typ, payload, nonce)
	}
	typ, payload, err = ReadFrame(&buf)
	if err != nil {
		t.Fatalf("read probe: %v", err)
	}
	if typ != TypeProbe {
		t.Fatalf("second frame = type %d, want %d", typ, TypeProbe)
	}
	if len(payload) != 4 {
		t.Fatalf("probe payload = %d bytes, want 4", len(payload))
	}
	if got := binary.LittleEndian.Uint32(payload); got != 2*ProbeChunkSize {
		t.Fatalf("probe size = %d, want %d", got, 2*ProbeChunkSize)
	}
}

// A pong without a payload is still a valid frame; the bridge must be able
// to read one so that a relay that picks a shorter nonce cannot desync the
// handshake.
func TestEmptyPongRoundtrip(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, TypePong, nil); err != nil {
		t.Fatalf("write pong: %v", err)
	}
	typ, payload, err := ReadFrame(&buf)
	if err != nil {
		t.Fatalf("read pong: %v", err)
	}
	if typ != TypePong || len(payload) != 0 {
		t.Fatalf("got type=%d payload=%q", typ, payload)
	}
}

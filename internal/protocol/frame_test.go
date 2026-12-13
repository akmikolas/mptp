package protocol

import (
	"strings"
	"bytes"
	"testing"
)

func TestFrameRoundtrip(t *testing.T) {
	var buf bytes.Buffer
	payload := []byte("hello mptp")
	if err := WriteFrame(&buf, TypeHello, payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	typ, got, err := ReadFrame(&buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if typ != TypeHello {
		t.Fatalf("type = %d, want %d", typ, TypeHello)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload = %q, want %q", got, payload)
	}
}

func TestFrameEmptyPayload(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, TypeHelloOK, nil); err != nil {
		t.Fatalf("write: %v", err)
	}
	typ, got, err := ReadFrame(&buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if typ != TypeHelloOK || len(got) != 0 {
		t.Fatalf("got type=%d payload=%q", typ, got)
	}
}

func TestFrameBadMagic(t *testing.T) {
	buf := bytes.NewBufferString("XXXX\x01\x01\x00\x00\x00\x00")
	if _, _, err := ReadFrame(buf); err != ErrBadMagic {
		t.Fatalf("err = %v, want ErrBadMagic", err)
	}
}

func TestHelloHMAC(t *testing.T) {
	token := "secret-token"
	nonce, err := NewNonce()
	if err != nil {
		t.Fatalf("nonce: %v", err)
	}
	const clientID = "harbor"
	hello := BuildHello(token, clientID, nonce)

	gotID, gotNonce, ok := VerifyHello(token, hello)
	if !ok {
		t.Fatal("VerifyHello rejected valid hello")
	}
	if gotID != clientID {
		t.Fatalf("clientID = %q, want %q", gotID, clientID)
	}
	if !bytes.Equal(gotNonce, nonce) {
		t.Fatalf("nonce = %x, want %x", gotNonce, nonce)
	}
	if _, _, ok := VerifyHello("wrong-token", hello); ok {
		t.Fatal("VerifyHello accepted a wrong token")
	}
	if _, _, ok := VerifyHello(token, hello[:len(hello)-1]); ok {
		t.Fatal("VerifyHello accepted a truncated hello")
	}

	// An empty client id is legal (the old single-client configuration).
	if id, _, ok := VerifyHello(token, BuildHello(token, "", nonce)); !ok || id != "" {
		t.Fatalf("empty clientID round-trip = %q, %v", id, ok)
	}

	// A tampered identity must not verify: the HMAC covers idLen and clientID.
	tampered := append([]byte(nil), hello...)
	tampered[2] ^= 0xff
	if _, _, ok := VerifyHello(token, tampered); ok {
		t.Fatal("VerifyHello accepted a tampered client id")
	}

	// An oversized id must be rejected rather than running past the buffer.
	long := BuildHello(token, strings.Repeat("x", MaxClientIDLen+1), nonce)
	if _, _, ok := VerifyHello(token, long); ok {
		t.Fatal("VerifyHello accepted an oversized client id")
	}
}

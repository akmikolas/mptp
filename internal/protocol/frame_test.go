package protocol

import (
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
	hello := BuildHello(token, nonce)

	gotNonce, ok := VerifyHello(token, hello)
	if !ok {
		t.Fatal("VerifyHello rejected valid hello")
	}
	if !bytes.Equal(gotNonce, nonce) {
		t.Fatalf("nonce = %x, want %x", gotNonce, nonce)
	}
	if _, ok := VerifyHello("wrong-token", hello); ok {
		t.Fatal("VerifyHello accepted a wrong token")
	}
	if _, ok := VerifyHello(token, hello[:len(hello)-1]); ok {
		t.Fatal("VerifyHello accepted a truncated hello")
	}
}

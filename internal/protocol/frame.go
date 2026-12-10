// Package protocol implements the mptp v1 wire protocol.
//
// A channel starts with a frame-based handshake and a throughput probe; after
// the probe succeeds, both sides wrap the raw connection in an smux session and
// every business connection becomes one smux stream.
//
// Frame layout (little endian length):
//
//	magic "MPTP" (4) | version (1) | type (1) | payload length (4) | payload
package protocol

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	Magic   = "MPTP"
	Version = 1

	headerLen  = 10
	MaxPayload = 1 << 20 // 1 MiB

	// ProbeChunkSize is the fixed payload size of each PROBE_ACK frame. The
	// probe is split into chunks so the relay can measure the tail rate and
	// avoid TCP slow-start bias.
	ProbeChunkSize = 256 * 1024
)

// Frame types used during channel setup.
const (
	TypeHello    byte = 1 // client -> server: nonce || hmac
	TypeHelloOK  byte = 2 // server -> client
	TypeAuthErr  byte = 3 // server -> client: reason
	TypeProbe    byte = 4 // server -> client: uint32 n
	TypeProbeAck byte = 5 // client -> server: n bytes
	TypePing     byte = 6 // server -> client: 8-byte random nonce
	TypePong     byte = 7 // client -> server: echoes the PING payload verbatim
)

// NormalizeProbeSize clamps a requested probe size to the only shape the
// handshake accepts: a whole number of ProbeChunkSize chunks, at least two
// chunks (so the relay can measure a tail rate), and never more than
// MaxPayload.
//
// Both sides must agree on this function: the relay sends the normalized
// value, and the bridge rejects any probe size that is not already
// normalized. A size that is not a multiple of ProbeChunkSize would otherwise
// make the bridge abort the handshake, so every producer of a probe size has
// to route it through here.
func NormalizeProbeSize(n int) (bytes, chunks int) {
	if n <= 0 {
		n = 2 * ProbeChunkSize
	}
	chunks = n / ProbeChunkSize
	if chunks < 2 {
		chunks = 2
	}
	if max := MaxPayload / ProbeChunkSize; chunks > max {
		chunks = max
	}
	return chunks * ProbeChunkSize, chunks
}

var (
	ErrBadMagic   = errors.New("protocol: bad magic")
	ErrBadVersion = errors.New("protocol: unsupported version")
	ErrTooLarge   = errors.New("protocol: payload too large")
)

// WriteFrame writes one frame to w.
func WriteFrame(w io.Writer, typ byte, payload []byte) error {
	if len(payload) > MaxPayload {
		return ErrTooLarge
	}
	hdr := make([]byte, headerLen)
	copy(hdr[0:4], Magic)
	hdr[4] = Version
	hdr[5] = typ
	binary.LittleEndian.PutUint32(hdr[6:10], uint32(len(payload)))
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	_, err := w.Write(payload)
	return err
}

// ReadFrame reads one frame from r.
func ReadFrame(r io.Reader) (typ byte, payload []byte, err error) {
	hdr := make([]byte, headerLen)
	if _, err = io.ReadFull(r, hdr); err != nil {
		return 0, nil, err
	}
	if string(hdr[0:4]) != Magic {
		return 0, nil, ErrBadMagic
	}
	if hdr[4] != Version {
		return 0, nil, ErrBadVersion
	}
	typ = hdr[5]
	n := binary.LittleEndian.Uint32(hdr[6:10])
	if n > MaxPayload {
		return 0, nil, fmt.Errorf("%w: %d", ErrTooLarge, n)
	}
	if n == 0 {
		return typ, nil, nil
	}
	payload = make([]byte, n)
	if _, err = io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return typ, payload, nil
}

// BuildHello returns the handshake payload for the given token and nonce.
func BuildHello(token string, nonce []byte) []byte {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write(nonce)
	out := make([]byte, 0, len(nonce)+mac.Size())
	out = append(out, nonce...)
	out = append(out, mac.Sum(nil)...)
	return out
}

// VerifyHello checks a hello payload and returns the nonce on success.
func VerifyHello(token string, payload []byte) ([]byte, bool) {
	if len(payload) <= sha256.Size {
		return nil, false
	}
	nonce := payload[:len(payload)-sha256.Size]
	sum := payload[len(payload)-sha256.Size:]
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write(nonce)
	return nonce, hmac.Equal(sum, mac.Sum(nil))
}

// NewNonce returns a random 16-byte nonce.
func NewNonce() ([]byte, error) {
	b := make([]byte, 16)
	if _, err := io.ReadFull(cryptoRandReader, b); err != nil {
		return nil, err
	}
	return b, nil
}

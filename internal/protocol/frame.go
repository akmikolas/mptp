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
	Magic = "MPTP"

	// Since Version 2 the HELLO frame carries the client identity (client
	// id).
	//
	// v1's HELLO only had nonce||hmac, so the relay could not tell which
	// bridge a channel belonged to, and one relay could only serve one
	// client. Multiple clients require per-client-id pools; otherwise
	// OPEN <proxy> may be sent to a channel of another machine.
	//
	// A different version number is reported directly as ErrBadVersion by
	// ReadFrame, so both ends must be upgraded together.
	Version = 2

	headerLen  = 10
	MaxPayload = 1 << 20 // 1 MiB

	// MaxClientIDLen is the maximum length of a client identity.
	//
	// It is only a label used to group channels into separate pools and
	// takes no part in any cryptographic decision, so 64 bytes is
	// comfortably generous.
	MaxClientIDLen = 64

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
//
// The header and the payload go out in a single write. Writing them
// separately looks harmless, but it is not: the second write is a small
// packet of its own, and Nagle's algorithm holds it back until the first
// one is acknowledged. On a link with 40 milliseconds of round-trip time
// that adds a full round trip to every frame, and a round-trip measurement
// made with the protocol then reads twice as high as the link really is.
//
// The frame is small enough that the copy costs nothing next to the
// round trip it saves.
func WriteFrame(w io.Writer, typ byte, payload []byte) error {
	if len(payload) > MaxPayload {
		return ErrTooLarge
	}
	frame := make([]byte, headerLen+len(payload))
	copy(frame[0:4], Magic)
	frame[4] = Version
	frame[5] = typ
	binary.LittleEndian.PutUint32(frame[6:10], uint32(len(payload)))
	copy(frame[headerLen:], payload)
	_, err := w.Write(frame)
	return err
}

// WriteFrames writes several frames in a single call.
//
// The frames go out together, so a reader sees them all at once. Writing
// them one after another would let Nagle's algorithm hold the second one
// back until the first is acknowledged, which costs a round trip on a link
// that is far away.
func WriteFrames(w io.Writer, frames ...Frame) error {
	total := 0
	for _, f := range frames {
		total += headerLen + len(f.Payload)
	}
	buf := make([]byte, 0, total)
	for _, f := range frames {
		hdr := make([]byte, headerLen)
		copy(hdr[0:4], Magic)
		hdr[4] = Version
		hdr[5] = f.Type
		binary.LittleEndian.PutUint32(hdr[6:10], uint32(len(f.Payload)))
		buf = append(buf, hdr...)
		buf = append(buf, f.Payload...)
	}
	_, err := w.Write(buf)
	return err
}

// Frame is one frame on the wire: a type and a payload.
type Frame struct {
	Type    byte
	Payload []byte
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

// BuildHello returns the handshake payload for the given token, client id and
// nonce.
//
//	payload = clientIDLen(2, LE) || clientID || nonce || hmac
//
// The HMAC covers clientIDLen || clientID || nonce, so a man in the middle
// cannot rewrite the client identity into another pool.
func BuildHello(token, clientID string, nonce []byte) []byte {
	mac := hmac.New(sha256.New, []byte(token))
	idLen := []byte{byte(len(clientID) & 0xff), byte(len(clientID) >> 8)}
	mac.Write(idLen)
	mac.Write([]byte(clientID))
	mac.Write(nonce)

	out := make([]byte, 0, len(idLen)+len(clientID)+len(nonce)+mac.Size())
	out = append(out, idLen...)
	out = append(out, clientID...)
	out = append(out, nonce...)
	out = append(out, mac.Sum(nil)...)
	return out
}

// VerifyHello checks a hello payload and returns the client id and nonce.
func VerifyHello(token string, payload []byte) (clientID string, nonce []byte, ok bool) {
	// It must at least hold idLen(2) + hmac(32).
	if len(payload) < 2+sha256.Size {
		return "", nil, false
	}
	idLen := int(payload[0]) | int(payload[1])<<8
	if idLen > MaxClientIDLen || 2+idLen+sha256.Size > len(payload) {
		return "", nil, false
	}
	clientID = string(payload[2 : 2+idLen])
	nonce = payload[2+idLen : len(payload)-sha256.Size]
	sum := payload[len(payload)-sha256.Size:]

	mac := hmac.New(sha256.New, []byte(token))
	mac.Write(payload[0 : 2+idLen])
	mac.Write(nonce)
	if !hmac.Equal(sum, mac.Sum(nil)) {
		return "", nil, false
	}
	return clientID, nonce, true
}

// NewNonce returns a random 16-byte nonce.
func NewNonce() ([]byte, error) {
	b := make([]byte, 16)
	if _, err := io.ReadFull(cryptoRandReader, b); err != nil {
		return nil, err
	}
	return b, nil
}

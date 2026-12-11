package protocol

// Striping lets one business connection travel over several channels at
// once. The bridge splits the local service's response into blocks and
// spreads them over the channels it was given; the relay puts the blocks
// back together in their original order.
//
// A block is a tiny binary header followed by the payload:
//
//	seq (uint32, LE) | len (uint32, LE) | payload (len bytes)
//
// The sequence number is global to the transfer: block 0 of the transfer is
// seq 0, the next one is seq 1 and so on, no matter which channel carries
// it. The relay relies on that number to restore the original order, since
// the channels are independent TCP flows and can deliver blocks out of
// order.
//
// The header is deliberately binary rather than a text line: it sits on the
// hot path (once per block) and a text header would cost roughly three
// times as many bytes.
import (
	"encoding/binary"
	"fmt"
	"io"
)

const (
	// BlockHeaderSize is the size of a block header in bytes.
	BlockHeaderSize = 8

	// MaxBlockSize is the largest payload a single block may carry.
	//
	// The bridge reads at most this much from the local socket per block.
	// The size is a compromise: bigger blocks amortise the header better,
	// smaller blocks interleave the channels more finely, which matters when
	// one channel is slower than the others and the relay has to wait for it.
	MaxBlockSize = 64 * 1024
)

// WriteBlock writes one striped block to w.
func WriteBlock(w io.Writer, seq uint32, payload []byte) error {
	if len(payload) == 0 {
		return fmt.Errorf("protocol: empty block payload")
	}
	if len(payload) > MaxBlockSize {
		return fmt.Errorf("protocol: block payload %d exceeds %d", len(payload), MaxBlockSize)
	}
	var hdr [BlockHeaderSize]byte
	binary.LittleEndian.PutUint32(hdr[0:4], seq)
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// ReadBlock reads one striped block from r.
//
// It returns io.EOF only when the stream ended cleanly on a block boundary.
// A stream that ends in the middle of a block is a protocol error: the
// relay would otherwise hand a truncated response to the user.
func ReadBlock(r io.Reader) (seq uint32, payload []byte, err error) {
	var hdr [BlockHeaderSize]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		if err == io.ErrUnexpectedEOF {
			return 0, nil, fmt.Errorf("protocol: truncated block header: %w", err)
		}
		return 0, nil, err
	}
	seq = binary.LittleEndian.Uint32(hdr[0:4])
	n := binary.LittleEndian.Uint32(hdr[4:8])
	if n == 0 {
		return 0, nil, fmt.Errorf("protocol: block %d has an empty payload", seq)
	}
	if n > MaxBlockSize {
		return 0, nil, fmt.Errorf("protocol: block %d payload %d exceeds %d", seq, n, MaxBlockSize)
	}
	payload = make([]byte, n)
	if _, err = io.ReadFull(r, payload); err != nil {
		return 0, nil, fmt.Errorf("protocol: truncated block %d payload: %w", seq, err)
	}
	return seq, payload, nil
}

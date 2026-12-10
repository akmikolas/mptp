package server

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/akmikolas/mptp/internal/config"
	"github.com/akmikolas/mptp/internal/protocol"
)

// tcpPair returns two connected TCP endpoints. A real socket is needed
// because the probe relies on connection deadlines, which net.Pipe does
// not support.
func tcpPair(t *testing.T) (server, bridge net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			close(accepted)
			return
		}
		accepted <- c
	}()

	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c, ok := <-accepted
	if !ok {
		t.Fatal("accept failed")
	}
	return client, c
}

func probeServer(t *testing.T, quickRejectMS int) *Server {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Server{
		ProbeBytes:          2 * protocol.ProbeChunkSize,
		ProbeTimeoutSeconds: 10,
		QuickRejectMS:       quickRejectMS,
	}
	return New(cfg, log)
}

// A bridge that answers the ping and echoes the probe chunks lets the relay
// measure both the throughput and the round-trip time.
func TestProbeMeasuresRTTAndRate(t *testing.T) {
	s := probeServer(t, 2000)
	server, bridge := tcpPair(t)
	defer server.Close()
	defer bridge.Close()

	bridgeDone := make(chan error, 1)
	go func() {
		typ, nonce, err := protocol.ReadFrame(bridge)
		if err != nil {
			bridgeDone <- err
			return
		}
		if typ != protocol.TypePing {
			bridgeDone <- errors.New("first frame is not a ping")
			return
		}
		if len(nonce) != pingNonceLen {
			bridgeDone <- errors.New("ping payload has the wrong length")
			return
		}
		if err := protocol.WriteFrame(bridge, protocol.TypePong, nonce); err != nil {
			bridgeDone <- err
			return
		}
		typ, payload, err := protocol.ReadFrame(bridge)
		if err != nil {
			bridgeDone <- err
			return
		}
		if typ != protocol.TypeProbe || len(payload) != 4 {
			bridgeDone <- errors.New("second frame is not a probe")
			return
		}
		n := int(payload[0]) | int(payload[1])<<8 | int(payload[2])<<16 | int(payload[3])<<24
		chunk := bytes.Repeat([]byte{'P'}, protocol.ProbeChunkSize)
		for sent := 0; sent < n; sent += protocol.ProbeChunkSize {
			if err := protocol.WriteFrame(bridge, protocol.TypeProbeAck, chunk); err != nil {
				bridgeDone <- err
				return
			}
		}
		bridgeDone <- nil
	}()

	rate, rtt, err := s.probe(server)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if err := <-bridgeDone; err != nil {
		t.Fatalf("bridge: %v", err)
	}
	if rtt <= 0 {
		t.Fatalf("rtt = %v, want a positive round-trip time", rtt)
	}
	if rate <= 0 {
		t.Fatalf("rate = %v Mbps, want a positive rate", rate)
	}
}

// A pong whose payload does not match the ping means the stream is out of
// sync: the relay has to treat it as a protocol error and drop the channel.
func TestProbeRejectsForeignPong(t *testing.T) {
	s := probeServer(t, 2000)
	server, bridge := tcpPair(t)
	defer server.Close()
	defer bridge.Close()

	go func() {
		_, _, err := protocol.ReadFrame(bridge)
		if err != nil {
			return
		}
		_ = protocol.WriteFrame(bridge, protocol.TypePong, []byte("not the nonce"))
		// Keep the connection open so the relay fails on the payload and
		// not on a closed socket.
		time.Sleep(2 * time.Second)
	}()

	_, _, err := s.probe(server)
	if !errors.Is(err, errBadPong) {
		t.Fatalf("probe error = %v, want %v", err, errBadPong)
	}
}

// The first chunk that is slower than quick_reject_ms still rejects the
// channel: the leftover chunks of the probe would poison the smux session.
func TestProbeQuickRejectsSlowFirstChunk(t *testing.T) {
	s := probeServer(t, 50)
	server, bridge := tcpPair(t)
	defer server.Close()
	defer bridge.Close()

	go func() {
		_, nonce, err := protocol.ReadFrame(bridge)
		if err != nil {
			return
		}
		_ = protocol.WriteFrame(bridge, protocol.TypePong, nonce)
		typ, payload, err := protocol.ReadFrame(bridge)
		if err != nil || typ != protocol.TypeProbe {
			return
		}
		n := int(payload[0]) | int(payload[1])<<8 | int(payload[2])<<16 | int(payload[3])<<24
		// Stall well past quick_reject_ms before the first chunk.
		time.Sleep(300 * time.Millisecond)
		chunk := bytes.Repeat([]byte{'P'}, protocol.ProbeChunkSize)
		for sent := 0; sent < n; sent += protocol.ProbeChunkSize {
			if err := protocol.WriteFrame(bridge, protocol.TypeProbeAck, chunk); err != nil {
				return
			}
		}
	}()

	_, _, err := s.probe(server)
	if !errors.Is(err, errProbeQuickReject) {
		t.Fatalf("probe error = %v, want %v", err, errProbeQuickReject)
	}
}

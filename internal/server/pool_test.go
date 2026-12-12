package server

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/akmikolas/mptp/internal/config"
)

// The pool has a size limit. Without it the pool would grow with every
// reconnect of the bridge, and the channels of the previous round would
// stay in it: the relay would then hand out channels that are already gone.
func TestPoolIsLimitedToPoolSize(t *testing.T) {
	s := New(&config.Server{PoolSize: 2}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	s.addChannel(testChannel(1, 50, 20*time.Millisecond, 0))
	s.addChannel(testChannel(2, 40, 20*time.Millisecond, 0))
	// The third channel is slower than the two that are in the pool: it
	// does not earn a place.
	s.addChannel(testChannel(3, 10, 20*time.Millisecond, 0))

	if got := s.poolSize(); got != 2 {
		t.Fatalf("pool size = %d, want 2", got)
	}
	for _, ch := range s.chans {
		if ch.id == 3 {
			t.Fatal("the slow channel took a place in a full pool")
		}
	}
}

// A full pool drops the new channel, even a faster one.
//
// The channels in the pool carry live traffic. Dropping one of them would
// make the bridge reconnect, which would bring another channel that is
// dropped in turn: the pool would churn forever. The bridge opens as many
// channels as the pool holds, so a full pool means the channels in it are
// the ones the bridge wants.
func TestFullPoolDropsTheNewChannel(t *testing.T) {
	s := New(&config.Server{PoolSize: 2}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	s.addChannel(testChannel(1, 50, 20*time.Millisecond, 0))
	s.addChannel(testChannel(2, 10, 20*time.Millisecond, 0))
	s.addChannel(testChannel(3, 80, 20*time.Millisecond, 0))

	if got := s.poolSize(); got != 2 {
		t.Fatalf("pool size = %d, want 2", got)
	}
	var ids []uint64
	for _, ch := range s.chans {
		ids = append(ids, ch.id)
	}
	if len(ids) != 2 || ids[0] != 1 || ids[1] != 2 {
		t.Fatalf("pool holds the channels %v, want [1 2]", ids)
	}
}

// A channel that dies between the pick and the open must not take the user
// connection down with it: the relay drops it and tries another one.
func TestOpenStreamSkipsADeadChannel(t *testing.T) {
	s := New(&config.Server{PoolSize: 4}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	dead, _ := smuxPair(t, 1, 90)
	s.addChannel(dead)

	live, _ := smuxPair(t, 2, 20)
	s.addChannel(live)

	// The dead channel is the faster one, so it is the one that gets
	// picked first. Opening a stream on it has to fail.
	_ = dead.sess.Close()

	ch, stream, err := s.openStream("", time.Second)
	if err != nil {
		t.Fatalf("openStream: %v", err)
	}
	defer stream.Close()
	if ch != live {
		t.Fatalf("used the channel %d, want the live one (%d)", ch.id, live.id)
	}
	if !dead.closed.Load() {
		t.Fatal("the dead channel was not dropped")
	}
	if got := s.poolSize(); got != 1 {
		t.Fatalf("pool size = %d, want 1", got)
	}
}

package server

import (
	"testing"
	"time"
)

// clientChannel builds a channel that belongs to the given bridge.
func clientChannel(id uint64, clientID string, rateMbps float64, rtt time.Duration) *Channel {
	ch := testChannel(id, rateMbps, rtt, 0)
	ch.clientID = clientID
	return ch
}

// When one relay serves several bridges at once, channel selection must only
// consider the channels of the client that the listener declares.
//
// OPEN <proxy> is sent to the bridge on the far side of the channel: picking
// another bridge's channel means that proxy name does not exist on that
// machine, so it rejects the connection outright (ERR unknown proxy) and the
// symptom is "it connects but nothing works".
func TestPickIsolatesClients(t *testing.T) {
	s := newTestServer()
	harbor := clientChannel(1, "harbor", 40, 20*time.Millisecond)
	pve := clientChannel(2, "pve", 80, 20*time.Millisecond) // faster, but must not be stolen across clients
	s.addChannel(harbor)
	s.addChannel(pve)

	// The harbor listener only gets harbor channels, even though pve's are faster.
	for i := 0; i < 5; i++ {
		ch, err := s.pick("harbor", time.Second)
		if err != nil {
			t.Fatalf("pick(harbor): %v", err)
		}
		if ch.clientID != "harbor" {
			t.Fatalf("pick(harbor) returned a %q channel", ch.clientID)
		}
		ch.streams.Add(-1) // give the slot back so the next round can pick it again
	}

	ch, err := s.pick("pve", time.Second)
	if err != nil {
		t.Fatalf("pick(pve): %v", err)
	}
	if ch.clientID != "pve" {
		t.Fatalf("pick(pve) returned a %q channel", ch.clientID)
	}
}

// A client with no channels must time out instead of borrowing someone else's.
func TestPickUnknownClientHasNoChannels(t *testing.T) {
	s := newTestServer()
	s.addChannel(clientChannel(1, "harbor", 40, 20*time.Millisecond))

	if _, err := s.pick("gitlab", 50*time.Millisecond); err != ErrNoChannel {
		t.Fatalf("pick(unknown client) error = %v, want %v", err, ErrNoChannel)
	}
}

// An empty client id is the old single-client configuration and must keep working.
func TestPickEmptyClientIDStillWorks(t *testing.T) {
	s := newTestServer()
	legacy := clientChannel(1, "", 40, 20*time.Millisecond)
	s.addChannel(legacy)

	ch, err := s.pick("", time.Second)
	if err != nil {
		t.Fatalf("pick(\"\"): %v", err)
	}
	if ch != legacy {
		t.Fatalf("picked channel %d, want %d", ch.id, legacy.id)
	}
}

// Striping is isolated too: pickMany may only gather width from one client's channels.
func TestPickManyIsolatesClients(t *testing.T) {
	s := newTestServer()
	s.addChannel(clientChannel(1, "harbor", 40, 20*time.Millisecond))
	s.addChannel(clientChannel(2, "pve", 40, 20*time.Millisecond))
	s.addChannel(clientChannel(3, "pve", 40, 20*time.Millisecond))

	// pve has two channels, enough for width 2.
	chans, err := s.pickMany("pve", 2, time.Second)
	if err != nil {
		t.Fatalf("pickMany(pve, 2): %v", err)
	}
	for _, ch := range chans {
		if ch.clientID != "pve" {
			t.Fatalf("pickMany(pve) returned a %q channel", ch.clientID)
		}
		ch.streams.Add(-1)
	}

	// harbor has only one channel and cannot reach width 2; it must time out
	// rather than borrow pve's.
	if _, err := s.pickMany("harbor", 2, 100*time.Millisecond); err != ErrNoChannel {
		t.Fatalf("pickMany(harbor, 2) error = %v, want %v", err, ErrNoChannel)
	}
}

// The identity recorded on a channel comes from the handshake and must not be
// overwritten by anything outside the client configuration.
func TestChannelCarriesClientID(t *testing.T) {
	ch := clientChannel(1, "ragflow", 40, 20*time.Millisecond)
	if ch.clientID != "ragflow" {
		t.Fatalf("clientID = %q, want %q", ch.clientID, "ragflow")
	}
}

// pool_size is a per-client cap, not a global one.
//
// When one relay serves several bridges, a global cap would let the first
// bridge to connect fill the whole pool, leaving later bridges unable to
// establish a single channel -- their listeners would keep reporting "no
// available channel".
func TestPoolLimitIsPerClient(t *testing.T) {
	s := newTestServer()
	s.cfg.PoolSize = 2

	// gitlab arrives first and fills its own 2 slots.
	for i := 0; i < 2; i++ {
		s.addChannel(clientChannel(uint64(i+1), "gitlab", 40, 20*time.Millisecond))
	}
	if n := s.clientChannelCountLocked("gitlab"); n != 2 {
		t.Fatalf("gitlab channels = %d, want 2", n)
	}

	// pve1 arrives; it must not be squeezed out by the pool gitlab occupies.
	s.addChannel(clientChannel(3, "pve1", 40, 20*time.Millisecond))
	if n := s.clientChannelCountLocked("pve1"); n != 1 {
		t.Fatalf("pve1 channels = %d, want 1", n)
	}
	if n := s.clientChannelCountLocked("gitlab"); n != 2 {
		t.Fatalf("gitlab channels = %d, want 2 (unchanged)", n)
	}

	// pve1 adds one more, reaching its own cap.
	s.addChannel(clientChannel(4, "pve1", 40, 20*time.Millisecond))
	if n := s.clientChannelCountLocked("pve1"); n != 2 {
		t.Fatalf("pve1 channels = %d, want 2", n)
	}

	// pve1's third channel must be rejected.
	s.addChannel(clientChannel(5, "pve1", 40, 20*time.Millisecond))
	if n := s.clientChannelCountLocked("pve1"); n != 2 {
		t.Fatalf("pve1 channels = %d, want 2 (the third one must be dropped)", n)
	}
}

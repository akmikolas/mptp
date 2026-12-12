package server

import (
	"io"
	"log/slog"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/akmikolas/mptp/internal/config"
)

// newTestServer returns a Server that is usable without running it: the
// routing tests only need the channel pool and the notification channel.
func newTestServer() *Server {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(&config.Server{}, log)
}

// testChannel builds a channel with the given measurements.
func testChannel(id uint64, rateMbps float64, rtt time.Duration, streams int32) *Channel {
	ch := &Channel{id: id}
	ch.SetRateMbps(rateMbps)
	ch.SetRTT(rtt)
	ch.streams.Store(streams)
	return ch
}

// The score must have the unit of a duration: RTT plus the time needed to
// push the assumed payload at the measured rate.
func TestPickScoreDimensions(t *testing.T) {
	if nominalStreamBytes != 4<<20 {
		t.Fatalf("nominalStreamBytes = %d, want %d", nominalStreamBytes, 4<<20)
	}
	ch := testChannel(1, 50, 20*time.Millisecond, 0)
	want := 0.020 + float64(nominalStreamBytes)*8/(50*1e6)
	if got := pickScore(ch); math.Abs(got-want) > 1e-9 {
		t.Fatalf("pickScore = %v, want %v", got, want)
	}
}

// A faster channel always scores better, no matter how many streams it
// already carries: this is the whole point of the scoring, the old
// "fewest streams wins" rule could not tell a 17 Mbps tunnel from an
// 85 Mbps one.
func TestPickScoreFasterRateScoresLower(t *testing.T) {
	slow := testChannel(1, 2.5, 20*time.Millisecond, 0)
	fast := testChannel(2, 85, 20*time.Millisecond, 0)
	if pickScore(fast) >= pickScore(slow) {
		t.Fatalf("fast channel score %v >= slow channel score %v",
			pickScore(fast), pickScore(slow))
	}
}

// A busy channel scores worse than an idle one, so an idle channel takes
// the next connection even if it is a bit slower.
func TestPickScoreMoreStreamsScoresHigher(t *testing.T) {
	idle := testChannel(1, 50, 20*time.Millisecond, 0)
	busy := testChannel(2, 50, 20*time.Millisecond, 5)
	if pickScore(busy) <= pickScore(idle) {
		t.Fatalf("busy channel score %v <= idle channel score %v",
			pickScore(busy), pickScore(idle))
	}
	// Each extra stream adds exactly one payload worth of transfer time.
	delta := pickScore(busy) - pickScore(idle)
	want := 5 * float64(nominalStreamBytes) * 8 / (50 * 1e6)
	if math.Abs(delta-want) > 1e-9 {
		t.Fatalf("score delta = %v, want %v", delta, want)
	}
}

// A higher round-trip time scores worse, by exactly the RTT difference.
func TestPickScoreHigherRTTScoresHigher(t *testing.T) {
	fast := testChannel(1, 50, 10*time.Millisecond, 0)
	slow := testChannel(2, 50, 300*time.Millisecond, 0)
	delta := pickScore(slow) - pickScore(fast)
	want := 0.290
	if math.Abs(delta-want) > 1e-9 {
		t.Fatalf("score delta = %v, want %v", delta, want)
	}
}

// A channel whose throughput was never measured cannot be scored and must
// never be picked.
func TestPickScoreUnknownRateIsInfinite(t *testing.T) {
	ch := testChannel(1, 0, 20*time.Millisecond, 0)
	if got := pickScore(ch); !math.IsInf(got, 1) {
		t.Fatalf("pickScore = %v, want +Inf", got)
	}
	negative := testChannel(2, -1, 20*time.Millisecond, 0)
	if got := pickScore(negative); !math.IsInf(got, 1) {
		t.Fatalf("pickScore = %v, want +Inf", got)
	}
}

// An unmeasured round-trip time falls back to the constant instead of
// making the channel unusable.
func TestPickScoreUnknownRTTUsesFallback(t *testing.T) {
	ch := testChannel(1, 50, 0, 0)
	want := fallbackRTT.Seconds() + float64(nominalStreamBytes)*8/(50*1e6)
	if got := pickScore(ch); math.Abs(got-want) > 1e-9 {
		t.Fatalf("pickScore = %v, want %v", got, want)
	}
	if fallbackRTT != 200*time.Millisecond {
		t.Fatalf("fallbackRTT = %v, want 200ms", fallbackRTT)
	}
}

// The RTT is stored and read back as a duration.
func TestChannelRTTRoundTrip(t *testing.T) {
	ch := &Channel{id: 1}
	if got := ch.RTT(); got != 0 {
		t.Fatalf("RTT of a fresh channel = %v, want 0", got)
	}
	ch.SetRTT(37 * time.Millisecond)
	if got := ch.RTT(); got != 37*time.Millisecond {
		t.Fatalf("RTT = %v, want 37ms", got)
	}
}

// pick() must prefer the channel that finishes a stream first, not the one
// that happens to carry fewer streams.
func TestPickPrefersFasterChannel(t *testing.T) {
	s := newTestServer()
	slow := testChannel(1, 2.5, 20*time.Millisecond, 0)
	fast := testChannel(2, 85, 20*time.Millisecond, 0)
	s.addChannel(slow)
	s.addChannel(fast)

	ch, err := s.pick("", time.Second)
	if err != nil {
		t.Fatalf("pick: %v", err)
	}
	if ch != fast {
		t.Fatalf("picked channel %d, want the fast one (%d)", ch.id, fast.id)
	}
}

// A channel without a measured rate is skipped, and if it is the only one
// the pick times out instead of using an unmeasured tunnel.
func TestPickSkipsChannelWithoutRate(t *testing.T) {
	s := newTestServer()
	s.addChannel(testChannel(1, 0, 20*time.Millisecond, 0))

	if _, err := s.pick("", 50 * time.Millisecond); err != ErrNoChannel {
		t.Fatalf("pick error = %v, want %v", err, ErrNoChannel)
	}

	usable := testChannel(2, 40, 20*time.Millisecond, 0)
	s.addChannel(usable)
	ch, err := s.pick("", time.Second)
	if err != nil {
		t.Fatalf("pick: %v", err)
	}
	if ch != usable {
		t.Fatalf("picked channel %d, want %d", ch.id, usable.id)
	}
}

// Equal scores must be broken by the channel id, so the selection stays
// deterministic.
func TestPickTieBreakByChannelID(t *testing.T) {
	// Every round starts from a fresh pool: picking a channel changes its
	// score, so the two channels would not be tied any more afterwards.
	for i := 0; i < 5; i++ {
		s := newTestServer()
		// The higher id is added first: a "first one wins" implementation
		// would return it.
		second := testChannel(2, 50, 20*time.Millisecond, 0)
		first := testChannel(1, 50, 20*time.Millisecond, 0)
		s.addChannel(second)
		s.addChannel(first)

		ch, err := s.pick("", time.Second)
		if err != nil {
			t.Fatalf("pick: %v", err)
		}
		if ch != first {
			t.Fatalf("picked channel %d, want the lowest id %d", ch.id, first.id)
		}
	}
}

// A connection that has to wait for a channel must be served as soon as the
// channel shows up. The old implementation polled every 20ms and added up
// to 20ms of latency to every such connection.
func TestPickWakesUpWhenChannelAppears(t *testing.T) {
	s := newTestServer()

	type result struct {
		ch  *Channel
		err error
		at  time.Time
	}
	done := make(chan result, 1)
	go func() {
		ch, err := s.pick("", 5 * time.Second)
		done <- result{ch: ch, err: err, at: time.Now()}
	}()

	// Let the picker block on the notification channel.
	time.Sleep(50 * time.Millisecond)

	added := time.Now()
	s.addChannel(testChannel(1, 50, 20*time.Millisecond, 0))

	res := <-done
	if res.err != nil {
		t.Fatalf("pick: %v", res.err)
	}
	if delay := res.at.Sub(added); delay > 5*time.Millisecond {
		t.Fatalf("pick noticed the new channel after %v, want < 5ms", delay)
	}
}

// The stream slot is reserved before pick() returns, so the caller can
// rely on the count.
func TestPickIncrementsStreams(t *testing.T) {
	s := newTestServer()
	ch := testChannel(1, 50, 20*time.Millisecond, 0)
	s.addChannel(ch)

	picked, err := s.pick("", time.Second)
	if err != nil {
		t.Fatalf("pick: %v", err)
	}
	if picked != ch {
		t.Fatalf("picked channel %d, want %d", picked.id, ch.id)
	}
	if got := ch.streams.Load(); got != 1 {
		t.Fatalf("streams = %d, want 1", got)
	}

	// A second pick has to see the first one.
	if _, err := s.pick("", time.Second); err != nil {
		t.Fatalf("pick: %v", err)
	}
	if got := ch.streams.Load(); got != 2 {
		t.Fatalf("streams = %d, want 2", got)
	}
}

// Concurrent picks must not hand the same idle slot to two callers: the
// counter is bumped under the same lock as the scan.
func TestPickConcurrentStreamsAccounting(t *testing.T) {
	s := newTestServer()
	chans := []*Channel{
		testChannel(1, 85, 20*time.Millisecond, 0),
		testChannel(2, 60, 20*time.Millisecond, 0),
		testChannel(3, 40, 20*time.Millisecond, 0),
	}
	for _, ch := range chans {
		s.addChannel(ch)
	}

	const picks = 60
	var wg sync.WaitGroup
	wg.Add(picks)
	for i := 0; i < picks; i++ {
		go func() {
			defer wg.Done()
			if _, err := s.pick("", 5 * time.Second); err != nil {
				t.Errorf("pick: %v", err)
			}
		}()
	}
	wg.Wait()

	var total int32
	for _, ch := range chans {
		total += ch.streams.Load()
	}
	if total != picks {
		t.Fatalf("total streams = %d, want %d", total, picks)
	}
}

// Without any channel the pick has to give up when the timeout expires.
func TestPickTimesOutWithoutChannel(t *testing.T) {
	s := newTestServer()
	start := time.Now()
	if _, err := s.pick("", 100 * time.Millisecond); err != ErrNoChannel {
		t.Fatalf("pick error = %v, want %v", err, ErrNoChannel)
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Fatalf("pick gave up after %v, want at least 100ms", elapsed)
	}
}

// A closed channel must not be handed out.
func TestPickSkipsClosedChannel(t *testing.T) {
	s := newTestServer()
	closed := testChannel(1, 85, 20*time.Millisecond, 0)
	closed.closed.Store(true)
	s.addChannel(closed)

	if _, err := s.pick("", 50 * time.Millisecond); err != ErrNoChannel {
		t.Fatalf("pick error = %v, want %v", err, ErrNoChannel)
	}
}

// The metrics must expose the round-trip time and the stream count of every
// channel, labelled exactly like the throughput gauge.
func TestSnapshotExposesRTTAndStreams(t *testing.T) {
	s := newTestServer()
	s.addChannel(testChannel(7, 42.5, 12*time.Millisecond, 3))

	want := map[string]float64{
		`mptp_channel_rate_mbps{id="7"}`: 42.5,
		`mptp_channel_rtt_ms{id="7"}`:    12,
		`mptp_channel_streams{id="7"}`:   3,
	}
	for _, s := range s.snapshot() {
		key := s.Name + "{" + s.Labels + "}"
		expected, ok := want[key]
		if !ok {
			continue
		}
		if math.Abs(s.Value-expected) > 1e-9 {
			t.Errorf("%s = %v, want %v", key, s.Value, expected)
		}
		delete(want, key)
	}
	for key := range want {
		t.Errorf("missing metric %s", key)
	}
}

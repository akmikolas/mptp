package server

import (
	"math"
	"time"
)

const (
	// nominalStreamBytes is the payload size assumed for one business
	// stream when scoring a channel.
	//
	// The relay cannot know how many bytes a browser is going to download,
	// so this is a heuristic and nothing more. Its value is not arbitrary
	// though: it is what makes the bandwidth term weigh against the
	// latency term in pickScore. With 4MiB, the 30x bandwidth spread of a
	// real pool (2-3 Mbps vs 85 Mbps on the same line) still dominates the
	// few tens of milliseconds that separate two tunnels' round-trip
	// times, which is exactly the balance we want.
	nominalStreamBytes = 4 << 20

	// fallbackRTT is the round-trip time assumed for a channel whose RTT
	// could not be measured, e.g. because the bridge did not answer the
	// PING frame.
	//
	// It is deliberately conservative: too small and an unmeasured channel
	// would outrank a measured one, too large and it would be pushed to
	// the back of the queue for no reason. It is only used for scoring and
	// never makes a handshake fail.
	fallbackRTT = 200 * time.Millisecond
)

// pickScore estimates, in seconds, how long one more stream would take on
// the given channel.
//
// The estimate is the round-trip time plus the time needed to push the
// assumed payload through the channel at its measured rate, scaled by the
// number of streams the channel is already carrying: the uplink is shared,
// so a channel that already runs n streams needs (n+1) times the payload.
//
// The bandwidth term has to dominate the latency term. The tunnels of one
// pool differ by an order of magnitude in throughput (2-3 Mbps vs 85 Mbps
// measured on the same line) while their round-trip times differ by a few
// tens of milliseconds, so a plain "fewest streams wins" rule happily puts
// a big download on a 2 Mbps tunnel while an 85 Mbps tunnel sits idle.
//
// The RTT is the base term: it keeps an idle but slow channel behind an
// idle and fast one. The stream count makes a busy channel give way to an
// idle one, so concurrent connections spread over the pool instead of
// piling up on the first channel that happens to be fast.
//
// A channel whose throughput was never measured scores +Inf and is never
// picked: without a rate there is no way to tell whether it is the best
// channel or a 2 Mbps one.
func pickScore(ch *Channel) float64 {
	rate := ch.RateMbps()
	if rate <= 0 {
		return math.Inf(1)
	}
	rtt := ch.RTT()
	if rtt <= 0 {
		rtt = fallbackRTT
	}
	payload := (float64(ch.streams.Load()) + 1) * nominalStreamBytes
	return rtt.Seconds() + payload*8/(rate*1e6)
}

// pick returns the channel that is expected to finish a new stream first,
// waiting up to timeout for a usable channel to appear.
//
// The wait is event driven instead of polled: the channel set is broadcast
// on every change, so a connection that arrives while the pool is empty is
// served as soon as a channel shows up. The previous implementation polled
// every 20ms, which added up to 20ms of latency to every connection that
// had to wait for a channel.
func (s *Server) pick(timeout time.Duration) (*Channel, error) {
	deadline := time.Now().Add(timeout)
	for {
		s.mu.Lock()
		best := s.pickLocked()
		// The notify channel is captured while the lock is held, next to
		// the scan itself. A change that happened before the lock is
		// already visible in the scan, a change that happens after the
		// unlock closes exactly this channel: no wakeup can be missed.
		notify := s.notify
		s.mu.Unlock()

		if best != nil {
			return best, nil
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, ErrNoChannel
		}
		timer := time.NewTimer(remaining)
		select {
		case <-notify:
		case <-timer.C:
		}
		timer.Stop()
	}
}

// pickLocked scans the pool and reserves a stream slot on the best channel.
//
// Reserving the slot under the same lock as the scan is what makes the
// selection race free: bumping the counter after unlocking would let two
// goroutines pick the same channel and both believe they got an idle one.
func (s *Server) pickLocked() *Channel {
	var best *Channel
	bestScore := math.Inf(1)
	for _, ch := range s.chans {
		if ch.closed.Load() || ch.probing.Load() {
			continue
		}
		score := pickScore(ch)
		if math.IsInf(score, 1) {
			// Never measured: not usable yet.
			continue
		}
		// Ties are broken by the channel id, so the selection stays
		// deterministic and testable.
		if best == nil || score < bestScore || (score == bestScore && ch.id < best.id) {
			best, bestScore = ch, score
		}
	}
	if best != nil {
		best.streams.Add(1)
	}
	return best
}

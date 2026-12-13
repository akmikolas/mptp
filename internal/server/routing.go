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
func (s *Server) pick(clientID string, timeout time.Duration) (*Channel, error) {
	deadline := time.Now().Add(timeout)
	for {
		s.mu.Lock()
		best := s.pickLocked(clientID)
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

// pickMany returns the width channels that are expected to finish a
// stream first, waiting up to timeout for enough of them to show up.
//
// It is the striped version of pick(): the channels come back from best to
// worst, so the first one carries the request bytes and the rest are used
// for the response blocks.
//
// Every channel is distinct. Two streams on the same channel would share
// its uplink, and the transfer would be slower than a single stream on the
// best channel, which is the opposite of what striping is for.
//
// The wait is event driven like the one of pick(): the channel set is
// broadcast on every change, so a transfer that arrives while the pool is
// too small is served as soon as the missing channels show up.
func (s *Server) pickMany(clientID string, width int, timeout time.Duration) ([]*Channel, error) {
	deadline := time.Now().Add(timeout)
	for {
		s.mu.Lock()
		chans := s.pickManyLocked(clientID, width)
		// The notify channel is captured while the lock is held, next to
		// the scan itself, exactly like pick() does it: a change that
		// happened before the lock is already visible in the scan, a
		// change that happens after the unlock closes exactly this
		// channel, so no wakeup can be missed.
		notify := s.notify
		s.mu.Unlock()

		if len(chans) == width {
			return chans, nil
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

// pickManyLocked reserves a stream slot on the width best channels.
//
// The channels are taken one after the other, each time with the same
// score pick() uses: the slot that is reserved on a channel raises its
// score, so the second channel is the best one *after* the first channel
// got its share. Scoring them all with the counters of an idle pool would
// ignore that the channels share the same uplink.
//
// When the pool holds too few channels, the reserved slots are given back
// and the caller waits: a transfer cannot start on less than the width it
// was planned with.
func (s *Server) pickManyLocked(clientID string, width int) []*Channel {
	chosen := make([]*Channel, 0, width)
	taken := make(map[*Channel]bool, width)
	for len(chosen) < width {
		best := s.pickBestLocked(clientID, taken)
		if best == nil {
			break
		}
		best.streams.Add(1)
		taken[best] = true
		chosen = append(chosen, best)
	}
	if len(chosen) < width {
		for _, ch := range chosen {
			ch.streams.Add(-1)
		}
		return nil
	}
	return chosen
}

// pickLocked scans the pool and reserves a stream slot on the best channel.
//
// Reserving the slot under the same lock as the scan is what makes the
// selection race free: bumping the counter after unlocking would let two
// goroutines pick the same channel and both believe they got an idle one.
func (s *Server) pickLocked(clientID string) *Channel {
	best := s.pickBestLocked(clientID, nil)
	if best != nil {
		best.streams.Add(1)
	}
	return best
}

// pickBestLocked returns the channel with the best score, skipping the
// closed ones, the ones that are being re-probed and the ones that are
// already taken.
//
// The score of a channel that was never measured is +Inf: without a rate
// there is no way to tell whether it is the best channel or a slow one,
// so such a channel is never used.
func (s *Server) pickBestLocked(clientID string, taken map[*Channel]bool) *Channel {
	var best *Channel
	bestScore := math.Inf(1)
	for _, ch := range s.chans {
		// Only pick among this client's own channels: OPEN <proxy> is sent
		// to the bridge on the other side of the channel, and on the wrong
		// machine the proxy name does not exist.
		if ch.clientID != clientID {
			continue
		}
		if ch.closed.Load() || ch.probing.Load() {
			continue
		}
		if taken[ch] {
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
	return best
}

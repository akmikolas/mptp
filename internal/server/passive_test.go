package server

import (
	"bufio"
	"bytes"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xtaci/smux"

	"github.com/akmikolas/mptp/internal/protocol"
)

// businessDelta has to count business traffic only. A re-probe runs over the
// same raw conn as the business streams, so its bytes are part of the counter
// delta; without subtracting them an idle channel would read probe_bytes per
// sample window (0.84 Mbps with the 1 MiB / 10 s defaults), far below its real
// capacity, and pickScore would prefer a busy channel over an idle one.
func TestBusinessDeltaSubtractsProbeBytes(t *testing.T) {
	const mib = 1 << 20
	cases := []struct {
		name      string
		prev, cur passiveSample
		want      uint64
	}{
		{
			name: "business traffic only",
			cur:  passiveSample{rx: 3 * mib, tx: mib},
			want: 4 * mib,
		},
		{
			name: "probe traffic only",
			prev: passiveSample{},
			cur:  passiveSample{rx: mib + 64, tx: 48, probe: mib + 112},
			want: 0,
		},
		{
			name: "probe and business traffic together",
			prev: passiveSample{rx: 100, tx: 100, probe: 100},
			cur:  passiveSample{rx: 100 + 2*mib + 64, tx: 100 + 48, probe: 100 + mib + 112},
			want: mib,
		},
		{
			name: "probe bytes larger than the window delta",
			prev: passiveSample{},
			cur:  passiveSample{rx: 100, tx: 0, probe: mib},
			want: 0,
		},
		{
			name: "counters went backwards",
			prev: passiveSample{rx: mib, tx: mib, probe: mib},
			cur:  passiveSample{rx: 100, tx: 100, probe: 100},
			want: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := businessDelta(tc.prev, tc.cur); got != tc.want {
				t.Fatalf("businessDelta(%+v, %+v) = %d, want %d", tc.prev, tc.cur, got, tc.want)
			}
		})
	}
}

// passiveChannel builds a channel with a live byte counter and a seeded
// passive rate, the way an accepted channel starts out.
func passiveChannel(id uint64, seedMbps float64) *Channel {
	ch := &Channel{id: id, counter: &byteCounter{}}
	ch.SetRateMbps(seedMbps)
	ch.passiveMbps.Store(math.Float64bits(seedMbps))
	ch.passiveAt.Store(time.Now().UnixNano())
	return ch
}

// A re-probe's bytes must not move the passive rate. Otherwise an idle
// channel reads 1 MiB / 10 s = 0.84 Mbps and a channel that is actually
// carrying traffic (and so reports its real rate) scores better, which makes
// new streams pile onto the busy channel instead of spreading out.
func TestPassiveRateIgnoresReprobeBytes(t *testing.T) {
	s := newTestServer()
	ch := passiveChannel(1, 40)
	s.addChannel(ch)

	prev := make(map[uint64]passiveSample)
	s.passiveTick(prev) // baseline

	// One re-probe: 1 MiB crosses the conn, all of it probe traffic.
	ch.counter.rx.Add(1 << 20)
	ch.probeBytes.Add(1 << 20)
	s.passiveTick(prev)
	if got := math.Float64frombits(ch.passiveMbps.Load()); got != 40 {
		t.Fatalf("passive rate after a re-probe = %v Mbps, want the seeded 40", got)
	}

	// Business traffic does update the rate: 10 MB in a 10 s window is
	// 8 Mbps, smoothed with the previous 40: 0.6*8 + 0.4*40 = 20.8 Mbps.
	ch.counter.rx.Add(10_000_000)
	s.passiveTick(prev)
	const want = 0.6*8 + 0.4*40
	if got := math.Float64frombits(ch.passiveMbps.Load()); math.Abs(got-want) > 1e-9 {
		t.Fatalf("passive rate after business traffic = %v Mbps, want %v", got, want)
	}
}

// While a re-probe is in flight its bytes are already in the counter but
// probeBytes is only updated when the probe returns. The window has to be
// skipped instead of recording probe traffic as a business rate.
func TestPassiveRateSkipsWindowsWithProbeInFlight(t *testing.T) {
	s := newTestServer()
	ch := passiveChannel(2, 40)
	s.addChannel(ch)

	prev := make(map[uint64]passiveSample)
	s.passiveTick(prev) // baseline

	ch.probing.Store(true)
	ch.counter.rx.Add(10_000_000)
	s.passiveTick(prev)
	if got := math.Float64frombits(ch.passiveMbps.Load()); got != 40 {
		t.Fatalf("passive rate while a re-probe is in flight = %v Mbps, want 40", got)
	}
	ch.probing.Store(false)

	// The probe ended in this window: its bytes are now in probeBytes and
	// must be subtracted, so the rate still does not move.
	ch.probeBytes.Add(1 << 20)
	s.passiveTick(prev)
	if got := math.Float64frombits(ch.passiveMbps.Load()); got != 40 {
		t.Fatalf("passive rate after the in-flight probe = %v Mbps, want 40", got)
	}
}

// The re-probe has to record the bytes it moves. They cross the same raw
// conn as business traffic, so the only way the passive sampler can tell
// them apart is this counter.
func TestReprobeRecordsProbeBytes(t *testing.T) {
	s := probeServer(t, 2000)
	relaySide, bridgeSide := tcpPair(t)
	defer relaySide.Close()
	defer bridgeSide.Close()

	counter := &byteCounter{}
	sess, err := smux.Server(&countingConn{Conn: relaySide, c: counter}, smuxConfig())
	if err != nil {
		t.Fatalf("smux server: %v", err)
	}
	defer sess.Close()
	bridgeSess, err := smux.Client(bridgeSide, smuxConfig())
	if err != nil {
		t.Fatalf("smux client: %v", err)
	}
	defer bridgeSess.Close()

	// The fake bridge answers the re-probe command sequence: PING → PONG,
	// then PROBE <n> → n bytes echoed back.
	go func() {
		stream, err := bridgeSess.AcceptStream()
		if err != nil {
			return
		}
		br := bufio.NewReader(stream)
		if _, err := br.ReadString('\n'); err != nil { // "PING\n"
			return
		}
		if _, err := stream.Write([]byte("PONG\n")); err != nil {
			return
		}
		line, err := br.ReadString('\n') // "PROBE <n>\n"
		if err != nil {
			return
		}
		n, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(line), "PROBE "))
		if err != nil {
			return
		}
		chunk := bytes.Repeat([]byte{'P'}, protocol.ProbeChunkSize)
		for sent := 0; sent < n; sent += protocol.ProbeChunkSize {
			if _, err := stream.Write(chunk); err != nil {
				return
			}
		}
	}()

	ch := &Channel{id: 1, conn: relaySide, sess: sess, counter: counter}
	if _, _, err := s.reprobe(ch); err != nil {
		t.Fatalf("reprobe: %v", err)
	}

	want, _ := protocol.NormalizeProbeSize(s.cfg.ProbeBytes)
	if got := ch.probeBytes.Load(); got < uint64(want) {
		t.Fatalf("probeBytes = %d after a %d-byte re-probe, want >= %d", got, want, want)
	}
	if got := counter.rx.Load() + counter.tx.Load(); got < uint64(want) {
		t.Fatalf("raw counter moved %d bytes during the re-probe, want >= %d: "+
			"the test bridge did not echo the probe", got, want)
	}
}

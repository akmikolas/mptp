package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func render(t *testing.T, r *Registry) string {
	t.Helper()
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	return rec.Body.String()
}

// The exposition format needs a TYPE header per metric family, otherwise
// scrapers treat the samples as untyped and the family is ambiguous.
func TestRenderEmitsTypeHeaders(t *testing.T) {
	r := New(nil)
	r.Counter("mptp_channel_accepted_total").Add(3)
	r.Gauge("mptp_streams_active").Store(2)

	body := render(t, r)
	for _, want := range []string{
		"# TYPE mptp_channel_accepted_total counter",
		"mptp_channel_accepted_total 3",
		"# TYPE mptp_streams_active gauge",
		"mptp_streams_active 2",
		"# TYPE mptp_uptime_seconds gauge",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q:\n%s", want, body)
		}
	}
}

// Dynamic samples come from the snapshot callback and must be grouped into
// families with a single TYPE header each.
func TestRenderGroupsSnapshotFamilies(t *testing.T) {
	r := New(func() []Sample {
		return []Sample{
			{Name: "mptp_channel_rate_mbps", Labels: `id="2"`, Value: 51.5},
			{Name: "mptp_channel_rate_mbps", Labels: `id="1"`, Value: 89},
			{Name: "mptp_channels_healthy", Value: 2},
		}
	})

	body := render(t, r)
	if n := strings.Count(body, "# TYPE mptp_channel_rate_mbps gauge"); n != 1 {
		t.Fatalf("TYPE header count = %d, want 1:\n%s", n, body)
	}
	if n := strings.Count(body, "# TYPE mptp_channels_healthy gauge"); n != 1 {
		t.Fatalf("TYPE header count = %d, want 1:\n%s", n, body)
	}
	// Samples of one family must stay together, ordered by their labels.
	first := strings.Index(body, `mptp_channel_rate_mbps{id="1"}`)
	second := strings.Index(body, `mptp_channel_rate_mbps{id="2"}`)
	if first < 0 || second < 0 {
		t.Fatalf("missing channel rate samples:\n%s", body)
	}
	if first > second {
		t.Fatalf("channel samples are not ordered by label:\n%s", body)
	}
}

// A dynamic sample must never shadow a registered counter or gauge: the
// exposition format does not allow the same family name twice.
func TestRenderDropsCollidingSnapshotSamples(t *testing.T) {
	r := New(func() []Sample {
		return []Sample{{Name: "mptp_streams_active", Value: 99}}
	})
	r.Gauge("mptp_streams_active").Store(2)

	body := render(t, r)
	if n := strings.Count(body, "mptp_streams_active"); n != 2 {
		// One TYPE header plus one sample.
		t.Fatalf("mptp_streams_active appears %d times, want 2:\n%s", n, body)
	}
	if strings.Contains(body, "mptp_streams_active 99") {
		t.Fatalf("colliding snapshot sample was rendered:\n%s", body)
	}
}

// Only /metrics is served; anything else must not leak the exposition.
func TestHandlerRejectsOtherPaths(t *testing.T) {
	r := New(nil)
	r.Counter("mptp_user_conns_total").Add(1)

	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "mptp_user_conns_total") {
		t.Fatalf("unexpected body on a non-metrics path:\n%s", rec.Body.String())
	}
}

// Scraping runs concurrently with the counters it reports, so rendering must
// not race with the updates. Run under -race.
func TestRenderConcurrentWithCounterUpdates(t *testing.T) {
	r := New(func() []Sample {
		return []Sample{{Name: "mptp_channels_healthy", Value: 1}}
	})
	c := r.Counter("mptp_channel_accepted_total")

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			c.Add(1)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 1000; i++ {
			_ = render(t, r)
		}
	}()
	wg.Wait()

	if got := c.Load(); got != 1000 {
		t.Fatalf("counter = %d, want 1000", got)
	}
}

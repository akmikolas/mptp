// Package metrics is a tiny dependency-free Prometheus text-format registry.
package metrics

import (
	"fmt"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Sample is a rendered metric line provided by a snapshot callback.
type Sample struct {
	Name   string
	Labels string // e.g. `id="1"`; rendered inside braces when non-empty
	Value  float64
}

// Registry collects counters, gauges and dynamic samples.
type Registry struct {
	mu       sync.Mutex
	counters map[string]*atomic.Uint64
	gauges   map[string]*atomic.Int64
	snapshot func() []Sample
	start    time.Time
}

// New creates a registry. snapshot may be nil.
func New(snapshot func() []Sample) *Registry {
	return &Registry{
		counters: map[string]*atomic.Uint64{},
		gauges:   map[string]*atomic.Int64{},
		snapshot: snapshot,
		start:    time.Now(),
	}
}

// Counter returns (creating if needed) a monotonically increasing counter.
func (r *Registry) Counter(name string) *atomic.Uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.counters[name]
	if !ok {
		c = new(atomic.Uint64)
		r.counters[name] = c
	}
	return c
}

// Gauge returns (creating if needed) a gauge.
func (r *Registry) Gauge(name string) *atomic.Int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	g, ok := r.gauges[name]
	if !ok {
		g = new(atomic.Int64)
		r.gauges[name] = g
	}
	return g
}

// Handler returns an http.Handler exposing /metrics.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/metrics" {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		r.render(w)
	})
}

func (r *Registry) render(w http.ResponseWriter) {
	r.mu.Lock()
	counters := make(map[string]uint64, len(r.counters))
	for k, v := range r.counters {
		counters[k] = v.Load()
	}
	gauges := make(map[string]int64, len(r.gauges))
	for k, v := range r.gauges {
		gauges[k] = v.Load()
	}
	snapshot := r.snapshot
	r.mu.Unlock()

	// A metric name may only appear once in the exposition format. The
	// counters and gauges registered at startup own their names, so a
	// dynamic sample with the same name is dropped rather than producing a
	// second, conflicting family.
	emitted := make(map[string]bool, len(counters)+len(gauges))

	names := make([]string, 0, len(counters))
	for k := range counters {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		fmt.Fprintf(w, "# TYPE %s counter\n%s %d\n", k, k, counters[k])
		emitted[k] = true
	}

	names = names[:0]
	for k := range gauges {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		fmt.Fprintf(w, "# TYPE %s gauge\n%s %d\n", k, k, gauges[k])
		emitted[k] = true
	}

	fmt.Fprintf(w, "# TYPE mptp_uptime_seconds gauge\nmptp_uptime_seconds %.0f\n", time.Since(r.start).Seconds())

	if snapshot != nil {
		samples := snapshot()
		sort.Slice(samples, func(i, j int) bool {
			if samples[i].Name != samples[j].Name {
				return samples[i].Name < samples[j].Name
			}
			return samples[i].Labels < samples[j].Labels
		})
		// Dynamic samples are gauges, and each family needs its own TYPE
		// header before its samples.
		family := ""
		for _, s := range samples {
			if emitted[s.Name] {
				continue
			}
			if s.Name != family {
				fmt.Fprintf(w, "# TYPE %s gauge\n", s.Name)
				family = s.Name
			}
			if s.Labels != "" {
				fmt.Fprintf(w, "%s{%s} %g\n", s.Name, s.Labels, s.Value)
			} else {
				fmt.Fprintf(w, "%s %g\n", s.Name, s.Value)
			}
		}
	}
}

package httpapi

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Metric is one value for GET /metrics. Metrics with one name must follow each other and share
// Help and Counter. Labels must come from a small fixed set, never from customers' data.
type Metric struct {
	Name, Help string
	Counter    bool // it only grows; otherwise it is a gauge
	Labels     [][2]string
	Value      float64
}

const statsTimeout = 5 * time.Second

var latencyBuckets = [...]float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

type endpoint struct{ method, route string }

type counted struct {
	endpoint
	status int
}

type histogram struct {
	buckets [len(latencyBuckets)]uint64 // not cumulative
	count   uint64
	seconds float64
}

// requestStats counts requests. Its size is bounded, because labels are route patterns.
type requestStats struct {
	mu       sync.Mutex
	requests map[counted]uint64
	latency  map[endpoint]*histogram
}

func newRequestStats() *requestStats {
	return &requestStats{requests: map[counted]uint64{}, latency: map[endpoint]*histogram{}}
}

func (s *requestStats) observe(method, route string, status int, took time.Duration) {
	switch {
	case route == "":
		method, route = "other", "none" // any path, so anything could be in it
	case !slices.Contains([]string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}, method):
		method = "other"
	}
	e := endpoint{method, route}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests[counted{e, status}]++
	h := s.latency[e]
	if h == nil {
		h = &histogram{}
		s.latency[e] = h
	}
	h.count++
	h.seconds += took.Seconds()
	if i, _ := slices.BinarySearch(latencyBuckets[:], took.Seconds()); i < len(latencyBuckets) {
		h.buckets[i]++
	}
}

func (s *requestStats) write(b *strings.Builder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	header(b, "ledgerforge_http_requests_total", "counter", "Finished HTTP requests.")
	for _, k := range slices.SortedFunc(maps.Keys(s.requests), func(x, y counted) int {
		return cmp.Or(compareEndpoints(x.endpoint, y.endpoint), cmp.Compare(x.status, y.status))
	}) {
		sample(b, "ledgerforge_http_requests_total", append(k.labels(), [2]string{"status", strconv.Itoa(k.status)}), float64(s.requests[k]))
	}
	const name = "ledgerforge_http_request_duration_seconds"
	header(b, name, "histogram", "Time to answer HTTP requests.")
	for _, e := range slices.SortedFunc(maps.Keys(s.latency), compareEndpoints) {
		h, sum := s.latency[e], uint64(0)
		for i, n := range h.buckets {
			sum += n
			sample(b, name+"_bucket", append(e.labels(), [2]string{"le", number(latencyBuckets[i])}), float64(sum))
		}
		sample(b, name+"_bucket", append(e.labels(), [2]string{"le", "+Inf"}), float64(h.count))
		sample(b, name+"_sum", e.labels(), h.seconds)
		sample(b, name+"_count", e.labels(), float64(h.count))
	}
}

func (e endpoint) labels() [][2]string {
	return [][2]string{{"method", e.method}, {"route", e.route}}
}

func compareEndpoints(x, y endpoint) int {
	return cmp.Or(cmp.Compare(x.route, y.route), cmp.Compare(x.method, y.method))
}

func header(b *strings.Builder, name, kind, help string) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func sample(b *strings.Builder, name string, labels [][2]string, v float64) {
	b.WriteString(name)
	for i, l := range labels {
		b.WriteByte("{,"[min(i, 1)])
		b.WriteString(l[0] + `="` + labelEscaper.Replace(l[1]) + `"`)
	}
	if len(labels) > 0 {
		b.WriteByte('}')
	}
	b.WriteString(" " + number(v) + "\n")
}

func number(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

// metrics answers even while the database is down, which is when it matters most: the values
// that need it are then missing and ledgerforge_database_up is 0.
func (s *server) metrics(c *call) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	var b strings.Builder
	s.stats.write(&b)
	if s.Stats != nil {
		ctx, cancel := context.WithTimeout(c.ctx, statsTimeout)
		defer cancel()
		list, err := s.Stats(ctx)
		up := 1.0
		if err != nil {
			up = 0
			s.Logger.Warn("metrics are incomplete", "request_id", infoFrom(c.ctx).id, "error", err.Error())
		}
		list = append(list, Metric{Name: "ledgerforge_database_up", Help: "1 if the database answered this scrape.", Value: up})
		last := ""
		for _, m := range list {
			if m.Name != last {
				kind := "gauge"
				if m.Counter {
					kind = "counter"
				}
				header(&b, m.Name, kind, m.Help)
				last = m.Name
			}
			sample(&b, m.Name, m.Labels, m.Value)
		}
	}
	c.w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	c.w.WriteHeader(http.StatusOK)
	_, err := c.w.Write([]byte(b.String()))
	return err
}

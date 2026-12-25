package httpapi

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

func TestMetrics(t *testing.T) {
	var statsErr error
	f := setup(t, func(o *Options) {
		o.Stats = func(context.Context) ([]Metric, error) {
			return []Metric{{Name: "x_conns", Help: "Pool.", Labels: [][2]string{{"state", `a"\` + "\n"}}, Value: 2}, {Name: "x_conns", Help: "Pool.", Labels: [][2]string{{"state", "b"}}, Value: 1},
				{Name: "x_total", Help: "Waits.", Counter: true, Value: 1.5}}, statsErr
		}
	})
	f.wantError(f.do("GET", "/metrics", "", ""), 401, domain.CodeUnauthenticated)
	f.wantError(f.do("GET", "/metrics", "all", ""), 403, domain.CodeForbidden)
	f.wantError(f.do("GET", "/metrics?x=1", operatorToken, ""), 400, domain.CodeInvalidRequest)

	f.do("GET", "/v2/ledgers/customer-secret", "all", "")
	f.do("GET", "/v2/ledgers/other", "all", "")
	f.do("GET", "/v2/ledgers/other", "none", "")
	f.do("GET", "/customer-secret", "all", "")
	w := f.do("GET", "/metrics", operatorToken, "")
	got := w.Body.String()
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/plain; version=0.0.4; charset=utf-8" {
		t.Errorf("%d %q", w.Code, w.Header().Get("Content-Type"))
	}
	for _, want := range []string{
		"# TYPE ledgerforge_http_requests_total counter\n",
		`ledgerforge_http_requests_total{method="GET",route="/v2/ledgers/{id}",status="200"} 2` + "\n",
		`ledgerforge_http_requests_total{method="GET",route="/v2/ledgers/{id}",status="403"} 1` + "\n",
		`ledgerforge_http_requests_total{method="other",route="none",status="404"} 1` + "\n",
		"# TYPE ledgerforge_http_request_duration_seconds histogram\n",
		`ledgerforge_http_request_duration_seconds_bucket{method="GET",route="/v2/ledgers/{id}",le="+Inf"} 3` + "\n",
		`ledgerforge_http_request_duration_seconds_count{method="GET",route="/v2/ledgers/{id}"} 3` + "\n",
		"# HELP x_conns Pool.\n# TYPE x_conns gauge\nx_conns{state=\"a\\\"\\\\\\n\"} 2\nx_conns{state=\"b\"} 1\n# HELP x_total Waits.\n# TYPE x_total counter\nx_total 1.5\n",
		"\nledgerforge_database_up 1\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "customer-secret") || strings.Contains(got, "wsp_") {
		t.Error("the metrics contain customers' data")
	}
	line := regexp.MustCompile(`^(# (HELP|TYPE) [a-z_]+ .+|[a-z_]+(\{([a-z]+="(\\.|[^"\\])*",?)+\})? [0-9.e+-]+)$`)
	for l := range strings.Lines(got) {
		if !line.MatchString(strings.TrimSuffix(l, "\n")) {
			t.Errorf("not Prometheus text: %q", l)
		}
	}

	statsErr = errors.New("dial db-secret")
	got = f.do("GET", "/metrics", operatorToken, "").Body.String()
	if !strings.Contains(got, "\nledgerforge_database_up 0\n") || !strings.Contains(got, "x_total 1.5") || strings.Contains(got, "db-secret") {
		t.Errorf("with the database down:\n%s", got)
	}
}

func TestLatencyBuckets(t *testing.T) {
	s := newRequestStats()
	for _, d := range []time.Duration{time.Millisecond, 5 * time.Millisecond, 6 * time.Millisecond, time.Second, time.Hour} {
		s.observe("GET", "/x", 200, d)
	}
	s.observe("BREW", "/mcp", 405, 0)
	var b strings.Builder
	s.write(&b)
	for _, want := range []string{`route="/x",le="0.005"} 2`, `route="/x",le="0.01"} 3`, `route="/x",le="1"} 4`, `route="/x",le="30"} 4`, `route="/x",le="+Inf"} 5`,
		`_sum{method="GET",route="/x"} 3601.012`, `{method="other",route="/mcp",status="405"} 1`} {
		if !strings.Contains(b.String(), want+"\n") {
			t.Errorf("no %s in\n%s", want, &b)
		}
	}
}

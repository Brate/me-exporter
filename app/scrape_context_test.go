package app

import (
	"net/http/httptest"
	"testing"
	"time"
)

func TestScrapeContextUsesPrometheusTimeout(t *testing.T) {
	for _, tc := range []struct {
		header string
		want   time.Duration
	}{
		{"", defaultScrapeTimeout - scrapeTimeoutOffset},
		{"5", 5*time.Second - scrapeTimeoutOffset},
		{"0.8", 800 * time.Millisecond},
		{"bad", defaultScrapeTimeout - scrapeTimeoutOffset},
	} {
		r := httptest.NewRequest("GET", "/metrics?target=127.0.0.1", nil)
		if tc.header != "" {
			r.Header.Set("X-Prometheus-Scrape-Timeout-Seconds", tc.header)
		}
		ctx, cancel := scrapeContext(r)
		deadline, ok := ctx.Deadline()
		cancel()
		if !ok {
			t.Fatalf("header %q: no deadline", tc.header)
		}
		if got := time.Until(deadline); got > tc.want || got < tc.want-100*time.Millisecond {
			t.Errorf("header %q: deadline in %v, want about %v", tc.header, got, tc.want)
		}
	}
}

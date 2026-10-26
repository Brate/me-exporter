package collector

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// gatherFamilies runs one scrape and returns the metric families by name.
func gatherFamilies(t *testing.T, col prometheus.Collector) map[string]*dto.MetricFamily {
	t.Helper()
	reg := prometheus.NewRegistry()
	if err := reg.Register(col); err != nil {
		t.Fatal(err)
	}
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]*dto.MetricFamily{}
	for _, mf := range mfs {
		got[mf.GetName()] = mf
	}
	return got
}

func value(t *testing.T, mfs map[string]*dto.MetricFamily, name string) float64 {
	t.Helper()
	mf, ok := mfs[name]
	if !ok || len(mf.GetMetric()) != 1 {
		t.Fatalf("metric %s: want one series, got %v", name, mf)
	}
	m := mf.GetMetric()[0]
	if m.GetCounter() != nil {
		return m.GetCounter().GetValue()
	}
	return m.GetGauge().GetValue()
}

func countSuccess(mfs map[string]*dto.MetricFamily) (ok, failed int) {
	for _, m := range mfs["me_scrape_collector_success"].GetMetric() {
		if m.GetGauge().GetValue() == 1 {
			ok++
		} else {
			failed++
		}
	}
	return
}

func TestScrapeReportsHealth(t *testing.T) {
	f := newFakeME4(t)
	target := newTarget()
	useTestConfig(t, map[string]string{target: f.srv.URL + "/api"})
	col := newTestCollector(t, target)

	mfs := gatherFamilies(t, col.ForScrape(context.Background()))
	if got := value(t, mfs, "me_up"); got != 1 {
		t.Errorf("me_up = %v, want 1", got)
	}
	if got := value(t, mfs, "me_scrape_in_flight"); got != 1 {
		t.Errorf("me_scrape_in_flight = %v, want 1", got)
	}
	if got := value(t, mfs, "me_scrape_errors_total"); got != 0 {
		t.Errorf("me_scrape_errors_total = %v, want 0", got)
	}
	if ok, failed := countSuccess(mfs); ok != len(col.Coletores) || failed != 0 {
		t.Errorf("collector_success: %d ok, %d failed, want %d ok", ok, failed, len(col.Coletores))
	}

	// One invalid session fails one collector. The error counter keeps it.
	f.failNext.Store(true)
	gatherFamilies(t, col.ForScrape(context.Background()))
	mfs = gatherFamilies(t, col.ForScrape(context.Background()))
	if got := value(t, mfs, "me_scrape_errors_total"); got < 1 {
		t.Errorf("me_scrape_errors_total = %v after an invalid session, want >= 1", got)
	}
}

func TestScrapeStopsAtDeadline(t *testing.T) {
	f := newFakeME4(t)
	target := newTarget()
	useTestConfig(t, map[string]string{target: f.srv.URL + "/api"})
	col := newTestCollector(t, target)
	f.delay.Store(int64(200 * time.Millisecond)) // all collectors take about 4 s

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	mfs := gatherFamilies(t, col.ForScrape(ctx))
	if d := time.Since(start); d > 1500*time.Millisecond {
		t.Fatalf("scrape took %v after a 500ms deadline", d)
	}
	ok, failed := countSuccess(mfs)
	if failed == 0 {
		t.Errorf("collector_success: %d ok, 0 failed, want failures after the deadline", ok)
	}
	if ok+failed != len(col.Coletores) {
		t.Errorf("collector_success has %d series, want %d", ok+failed, len(col.Coletores))
	}
}

func TestScrapeDownController(t *testing.T) {
	f := newFakeME4(t)
	target := newTarget()
	useTestConfig(t, map[string]string{target: f.srv.URL + "/api"})
	col := newTestCollector(t, target)
	f.srv.Close()

	mfs := gatherFamilies(t, col.ForScrape(context.Background()))
	if got := value(t, mfs, "me_up"); got != 0 {
		t.Errorf("me_up = %v for a down controller, want 0", got)
	}
}

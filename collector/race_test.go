package collector

import (
	"fmt"
	"sync"
	"testing"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
)

func newTestCollector(t *testing.T, target string) *MeCollector {
	t.Helper()
	me := NewMeMetrics(target, log.NewNopLogger())
	col, err := NewMECollectors(target, me, log.NewNopLogger())
	if err != nil {
		t.Fatal(err)
	}
	return col
}

// gather runs one scrape through a new registry, as the HTTP handler does.
func gather(col prometheus.Collector) (map[string]int, error) {
	reg := prometheus.NewRegistry()
	if err := reg.Register(col); err != nil {
		return nil, err
	}
	mfs, err := reg.Gather()
	if err != nil {
		return nil, err
	}
	got := map[string]int{}
	for _, mf := range mfs {
		got[mf.GetName()] = len(mf.GetMetric())
		if mf.GetName() == "me_enclosure_id" {
			for _, m := range mf.GetMetric() {
				for _, l := range m.GetLabel() {
					if l.GetName() == "service_tag" && l.GetValue() != "TEST001" {
						return nil, fmt.Errorf("service_tag = %q, want TEST001", l.GetValue())
					}
				}
			}
		}
	}
	return got, nil
}

// scrapeOK runs one scrape and checks that the fake data is in the result.
func scrapeOK(col prometheus.Collector) error {
	got, err := gather(col)
	if err != nil {
		return err
	}
	for _, name := range []string{"me_fan_speed", "me_enclosure_id"} {
		if got[name] != 1 {
			return fmt.Errorf("metric %s: got %d series, want 1", name, got[name])
		}
	}
	return nil
}

// Test A: many scrapes of one target at the same time.
func TestConcurrentScrapesOneTarget(t *testing.T) {
	f := newFakeME4(t)
	target := newTarget()
	useTestConfig(t, map[string]string{target: f.srv.URL + "/api"})
	col := newTestCollector(t, target)

	const n = 20
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- scrapeOK(col)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if got := f.logins.Load(); got != 1 {
		t.Errorf("logins = %d, want 1", got)
	}
	f.assertNoUnknownCommands(t)
}

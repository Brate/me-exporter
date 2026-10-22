package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-kit/log"

	"me_exporter/collector"
	"me_exporter/config"
)

// Test C: concurrent requests for two targets use the shared mcMap.
// A SIGHUP-style reload runs at the same time.
func TestConcurrentHandlerTwoTargets(t *testing.T) {
	fa, fb := newFakeME4(t), newFakeME4(t)
	ta, tb := newTarget(), newTarget()
	cfgPath := useTestConfig(t, map[string]string{
		ta: fa.srv.URL + "/api",
		tb: fb.srv.URL + "/api",
	})
	controller := NewMetricsController(log.NewNopLogger())

	const n = 20
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		target := ta
		if i%2 == 1 {
			target = tb
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/metrics?target="+target, nil)
			controller.Handler(rec, req)
			body := rec.Body.String()
			switch {
			case rec.Code != http.StatusOK:
				errs <- fmt.Errorf("%s: status %d: %s", target, rec.Code, body)
			case !strings.Contains(body, "me_fan_speed{"):
				errs <- fmt.Errorf("%s: me_fan_speed missing", target)
			case !strings.Contains(body, `service_tag="TEST001"`):
				errs <- fmt.Errorf("%s: service tag TEST001 missing", target)
			default:
				errs <- nil
			}
		}()
	}
	// Same steps as the SIGHUP handler in main.go.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			_ = config.LoadYAML(cfgPath)
			collector.FlushMECollectors()
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	for name, f := range map[string]*fakeME4{ta: fa, tb: fb} {
		if got := f.logins.Load(); got != 1 {
			t.Errorf("%s: logins = %d, want 1", name, got)
		}
		f.assertNoUnknownCommands(t)
	}
}

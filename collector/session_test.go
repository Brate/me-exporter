package collector

import (
	"sync"
	"testing"
)

// Test B: one invalid-session reply causes exactly one new login,
// also when many scrapes start at the same time after it.
func TestReloginAfterInvalidSession(t *testing.T) {
	f := newFakeME4(t)
	target := newTarget()
	useTestConfig(t, map[string]string{target: f.srv.URL + "/api"})
	col := newTestCollector(t, target)

	if err := scrapeOK(col); err != nil {
		t.Fatalf("first scrape: %v", err)
	}
	if got := f.logins.Load(); got != 1 {
		t.Fatalf("logins after first scrape = %d, want 1", got)
	}

	// The controller rejects the session one time. This scrape is partial.
	f.failNext.Store(true)
	if _, err := gather(col); err != nil {
		t.Fatalf("scrape with invalid session: %v", err)
	}
	if f.failNext.Load() {
		t.Fatal("fake did not send the invalid-session reply")
	}
	if key := col.me.getSessionKey(); key != "" {
		t.Fatalf("session key not cleared after invalid session")
	}
	if got := f.logins.Load(); got != 1 {
		t.Fatalf("logins right after invalid session = %d, want 1", got)
	}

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
	if got := f.logins.Load(); got != 2 {
		t.Errorf("logins = %d, want 2 (one re-login for all %d scrapes)", got, n)
	}
	f.assertNoUnknownCommands(t)
}

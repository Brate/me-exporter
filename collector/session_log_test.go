package collector

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/go-kit/log"
)

// A login and a rejected session each leave one log line, without the key.
func TestSessionChangesAreLogged(t *testing.T) {
	f := newFakeME4(t)
	target := newTarget()
	useTestConfig(t, map[string]string{target: f.srv.URL + "/api"})
	var buf bytes.Buffer
	me := NewMeMetrics(target, log.NewLogfmtLogger(log.NewSyncWriter(&buf)))
	col, err := NewMECollectors(target, me, log.NewNopLogger())
	if err != nil {
		t.Fatal(err)
	}

	if err := scrapeOK(col); err != nil {
		t.Fatalf("first scrape: %v", err)
	}
	f.failNext.Store(true)
	if _, err := gather(col); err != nil {
		t.Fatalf("scrape with invalid session: %v", err)
	}
	if err := scrapeOK(col); err != nil {
		t.Fatalf("scrape after re-login: %v", err)
	}

	out := buf.String()
	if got := strings.Count(out, "Login on ME succeeded"); got != 2 {
		t.Errorf("login lines = %d, want 2\n%s", got, out)
	}
	if got := strings.Count(out, "ME rejected the session key"); got != 1 {
		t.Errorf("rejected-session lines = %d, want 1\n%s", got, out)
	}
	if !strings.Contains(out, "instance="+target) {
		t.Errorf("log lines do not name the instance\n%s", out)
	}
	if strings.Contains(out, "fake-session-") {
		t.Errorf("log lines show a session key\n%s", out)
	}
}

// A body cut short returns the read error, not a JSON decode error later.
func TestClientDoReportsShortBody(t *testing.T) {
	f := newFakeME4(t)
	target := newTarget()
	useTestConfig(t, map[string]string{target: f.srv.URL + "/api"})
	col := newTestCollector(t, target)
	if err := col.me.ensureSession(context.Background()); err != nil {
		t.Fatal(err)
	}

	f.truncate.Store(true)
	_, err := col.me.ClientDo(context.Background(), f.srv.URL+"/api/show/fans")
	if err == nil || !strings.Contains(err.Error(), "read body") {
		t.Fatalf("ClientDo error = %v, want a read body error", err)
	}
}

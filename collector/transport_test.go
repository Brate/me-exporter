package collector

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A controller that stops answering must not hang the request.
func TestClientTimesOutOnHungController(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	old := responseHeaderTimeout
	responseHeaderTimeout = 200 * time.Millisecond
	defer func() { responseHeaderTimeout = old }()

	start := time.Now()
	_, err := newClient(false).Get(srv.URL)
	if err == nil {
		t.Fatal("request to a hung controller did not fail")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("request took %v, want about %v", d, responseHeaderTimeout)
	}
}

// disable_keep_alive opens one connection for each request.
func TestClientKeepAliveSwitch(t *testing.T) {
	for _, tc := range []struct {
		disable bool
		want    int32
	}{{false, 1}, {true, 3}} {
		var conns atomic.Int32
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "{}")
		}))
		srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
			if s == http.StateNew {
				conns.Add(1)
			}
		}
		srv.StartTLS()

		c := newClient(tc.disable)
		for i := 0; i < 3; i++ {
			resp, err := c.Get(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		srv.Close()
		if got := conns.Load(); got != tc.want {
			t.Errorf("disable_keep_alive=%v: %d connections, want %d", tc.disable, got, tc.want)
		}
	}
}

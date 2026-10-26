package collector

import (
	"encoding/json"
	"fmt"
	"io"
	stdlog "log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"me_exporter/config"
)

// fakeME4 is a minimal ME4 REST API for tests. All values are made up.
// app/fake_me4_test.go has a copy of this file, because test files cannot be shared between packages.
type fakeME4 struct {
	srv *httptest.Server

	logins   atomic.Int32 // number of GET /api/login/<hash> calls
	failNext atomic.Bool  // reject the next show request as an invalid session
	delay    atomic.Int64 // wait this many nanoseconds before each show reply
	truncate atomic.Bool  // cut the next show reply short, as a stalled controller does

	mu      sync.Mutex
	keys    map[string]bool
	unknown map[string]bool
}

var targetSeq atomic.Int32

// newTarget returns a new target IP for each call. The exporter keeps
// collectors per target in package maps, so a reused IP would reuse a
// collector that points to a closed fake server (for example with -count=N).
func newTarget() string {
	n := targetSeq.Add(1)
	return fmt.Sprintf("127.0.%d.%d", 1+n/250, 1+n%250)
}

// showKeys maps each /api/show/<command> path to the JSON key that its Me parser reads.
var showKeys = map[string]string{
	"cache-parameters":           "cache-settings",
	"controller-statistics/both": "controller-statistics",
	"disk-group-statistics":      "disk-group-statistics",
	"disk-groups":                "disk-groups",
	"disk-statistics":            "disk-statistics",
	"disks":                      "drives",
	"enclosures":                 "enclosures",
	"expander-status":            "sas-status-controller-a",
	"fans":                       "fan",
	"frus":                       "enclosure-fru",
	"pools":                      "pools",
	"pool-statistics":            "pool-statistics",
	"ports":                      "port",
	"host-port-statistics":       "host-port-statistics",
	"sensor-status":              "sensors",
	"service-tag-info":           "service-tag-info",
	"volumes":                    "volumes",
	"volume-statistics":          "volume-statistics",
	"tier-statistics/tier/all":   "tier-statistics",
	"tiers/tier/all":             "tiers",
	"unwritable-cache":           "unwritable-cache",
}

var showItems = map[string][]map[string]any{
	"fan": {{
		"durable-id": "fan_0.1", "name": "Fan Test 1", "location": "Enclosure 0 - Left",
		"status": "Up", "status-numeric": 0, "status-ses": "OK", "status-ses-numeric": 1,
		"speed": 4500, "health": "OK", "health-numeric": 0,
	}},
	"service-tag-info": {{"enclosure-id": 0, "service-tag": "TEST001"}},
}

func newFakeME4(t *testing.T) *fakeME4 {
	t.Helper()
	f := &fakeME4{keys: map[string]bool{}, unknown: map[string]bool{}}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(f.serve))
	// Hide "TLS handshake error" lines when the test closes the server.
	f.srv.Config.ErrorLog = stdlog.New(io.Discard, "", 0)
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	return f
}

func meStatus(numeric int, typ, response string) []map[string]any {
	return []map[string]any{{
		"object-name": "status", "meta": "/meta/status",
		"response-type": typ, "response-type-numeric": numeric,
		"response": response, "return-code": 0,
	}}
}

func (f *fakeME4) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	path := r.URL.Path

	switch {
	case strings.HasPrefix(path, "/api/login/"):
		n := f.logins.Add(1)
		key := fmt.Sprintf("fake-session-%d", n)
		f.mu.Lock()
		f.keys[key] = true
		f.mu.Unlock()
		_ = enc.Encode(map[string]any{"status": meStatus(0, "Success", key)})

	case strings.HasPrefix(path, "/api/show/"):
		if d := time.Duration(f.delay.Load()); d > 0 {
			select {
			case <-time.After(d):
			case <-r.Context().Done():
				return
			}
		}
		key := r.Header.Get("sessionKey")
		f.mu.Lock()
		valid := f.keys[key]
		if valid && f.failNext.CompareAndSwap(true, false) {
			delete(f.keys, key) // the controller drops the session
			valid = false
		}
		f.mu.Unlock()
		if !valid {
			_ = enc.Encode(map[string]any{"status": meStatus(1, "Error", "Invalid sessionkey")})
			return
		}

		if f.truncate.CompareAndSwap(true, false) {
			// Promise more bytes than we send. The server then drops the connection.
			w.Header().Set("Content-Length", "1000")
			_, _ = io.WriteString(w, `{"status": [`)
			return
		}

		cmd := strings.TrimPrefix(path, "/api/show/")
		listKey, ok := showKeys[cmd]
		if !ok {
			f.mu.Lock()
			f.unknown[cmd] = true
			f.mu.Unlock()
			_ = enc.Encode(map[string]any{"status": meStatus(1, "Error", "The command was not recognized.")})
			return
		}
		items := showItems[listKey]
		if items == nil {
			items = []map[string]any{}
		}
		_ = enc.Encode(map[string]any{
			listKey:  items,
			"status": meStatus(0, "Success", "Command completed successfully."),
		})

	default:
		http.NotFound(w, r)
	}
}

func (f *fakeME4) assertNoUnknownCommands(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var cmds []string
	for c := range f.unknown {
		cmds = append(cmds, c)
	}
	sort.Strings(cmds)
	if len(cmds) > 0 {
		t.Errorf("fake ME4 got unknown show commands: %v", cmds)
	}
}

// useTestConfig loads an auth config that maps each target to a fake URL.
// It does not read the real auth.yaml.
func useTestConfig(t *testing.T, targets map[string]string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("auth:\n")
	for instance, url := range targets {
		fmt.Fprintf(&b, "  - instance: %q\n    hash: \"not-a-real-hash\"\n    url: %q\n", instance, url)
	}
	path := filepath.Join(t.TempDir(), "auth.yaml")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.LoadYAML(path); err != nil {
		t.Fatal(err)
	}
	return path
}

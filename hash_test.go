package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestLoginHash(t *testing.T) {
	// printf %s 'monitor_test-password' | shasum -a 256
	const want = "f37c360c19c47f07ffc9b34646e6e52d25ff33490b2e80d08135c75babc10af2"
	if got := loginHash("monitor", "test-password"); got != want {
		t.Errorf("loginHash = %s, want %s", got, want)
	}
}

func TestRunHashPrintsAuthEntry(t *testing.T) {
	stdin := pipeInput(t, "TEST001\nmonitor\ntest-password\n")
	var out, errOut bytes.Buffer
	if err := runHash(nil, stdin, &out, &errOut); err != nil {
		t.Fatalf("runHash: %v (stderr: %s)", err, errOut.String())
	}
	want := "  - instance: TEST001\n    url: https://TEST001/api\n    hash: " +
		loginHash("monitor", "test-password") + "\n"
	if out.String() != want {
		t.Errorf("stdout =\n%s\nwant\n%s", out.String(), want)
	}
	if strings.Contains(out.String(), "Instance:") {
		t.Error("prompts must go to stderr, not stdout")
	}
}

func TestRunHashRejectsEmptyPassword(t *testing.T) {
	stdin := pipeInput(t, "")
	err := runHash([]string{"-instance", "TEST001", "-user", "monitor"}, stdin, &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil {
		t.Fatal("empty password was accepted")
	}
}

func pipeInput(t *testing.T, s string) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.WriteString(s)
	_ = w.Close()
	t.Cleanup(func() { _ = r.Close() })
	return r
}

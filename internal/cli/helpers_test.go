package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/registry"
)

// TestMain isolates the whole package: the process env points at
// throwaway state and git config, and no test depends on ME_UNATTENDED.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "git-slot-cli-test-")
	if err != nil {
		os.Exit(1)
	}
	os.Setenv("GIT_SLOT_STATE_DIR", dir)
	os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	os.Unsetenv("ME_UNATTENDED")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type world struct {
	env  map[string]string
	home string
	cwd  string
	tty  bool
}

func newWorld(t *testing.T) *world {
	t.Helper()
	return &world{env: map[string]string{"GIT_SLOT_STATE_DIR": t.TempDir()}, home: t.TempDir(), cwd: t.TempDir()}
}

type result struct {
	code     int
	out, err string
}

func (w *world) run(reg *registry.Registry, args ...string) result {
	var out, errOut bytes.Buffer
	code := Execute(reg, Process{
		Args:    args,
		Getenv:  func(k string) string { return w.env[k] },
		Home:    w.home,
		Cwd:     w.cwd,
		Now:     func() time.Time { return time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC) },
		Streams: envelope.Streams{Out: &out, Err: &errOut, OutTTY: w.tty},
	})
	return result{code: code, out: out.String(), err: errOut.String()}
}

// envelopeOf decodes stdout as exactly one JSON value with an empty stderr,
// the off-terminal contract.
func envelopeOf(t *testing.T, r result) map[string]any {
	t.Helper()
	if r.err != "" {
		t.Fatalf("JSON mode wrote stderr: %q", r.err)
	}
	dec := json.NewDecoder(strings.NewReader(r.out))
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("stdout is not JSON (%v): %q", err, r.out)
	}
	if dec.More() {
		t.Fatalf("stdout holds more than one JSON value: %q", r.out)
	}
	if m["v"] != float64(1) {
		t.Fatalf("envelope v must be 1: %v", m)
	}
	return m
}

func wantError(t *testing.T, r result, exit int, code envelope.Code) map[string]any {
	t.Helper()
	m := envelopeOf(t, r)
	if r.code != exit || m["ok"] != false || m["exit"] != float64(exit) {
		t.Fatalf("want exit %d, got %d: %s", exit, r.code, r.out)
	}
	e := m["error"].(map[string]any)
	if e["code"] != string(code) {
		t.Fatalf("want error %s, got %v", code, e["code"])
	}
	return e
}

func wantOK(t *testing.T, r result) map[string]any {
	t.Helper()
	m := envelopeOf(t, r)
	if r.code != 0 || m["ok"] != true {
		t.Fatalf("want ok, got exit %d: %s", r.code, r.out)
	}
	return m
}

// hostile are verify-cli-contract.sh's adversarial ids.
var hostile = []string{"../../etc/passwd", "res_123?fields=secret", "res_123#frag", "res_123%2f..", "res_123\x07", "\u202eevil", "zero\u200bwidth", "two words"}

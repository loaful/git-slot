package envelope

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func meta() Meta {
	return MetaFor("version", time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC), true)
}

func decode(t *testing.T, b []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(b))
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("stdout is not JSON: %v: %q", err, b)
	}
	if dec.More() {
		t.Fatalf("stdout holds more than one JSON value: %q", b)
	}
	return m
}

func TestWriteJSONSuccessIsOneEnvelope(t *testing.T) {
	var out, errOut bytes.Buffer
	code := Write(Streams{Out: &out, Err: &errOut}, FormatJSON, Response{Meta: meta(), Data: map[string]any{"x": 1}}, nil)
	if code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	if errOut.Len() != 0 {
		t.Fatalf("JSON mode wrote stderr: %q", errOut.String())
	}
	m := decode(t, out.Bytes())
	if m["ok"] != true || m["v"] != float64(1) {
		t.Fatalf("want ok:true v:1, got %v", m)
	}
	if w, isList := m["warnings"].([]any); !isList || len(w) != 0 {
		t.Fatalf("warnings must be [] not %v", m["warnings"])
	}
	if m["data"].(map[string]any)["x"] != float64(1) {
		t.Fatalf("data lost: %v", m)
	}
	if m["meta"].(map[string]any)["command"] != "version" {
		t.Fatalf("meta.command: %v", m["meta"])
	}
}

func TestWriteJSONFailureCarriesCodeChangedAndExit(t *testing.T) {
	var out, errOut bytes.Buffer
	e := New(CodeResourceLocked, "pool.lock is held").WithNextAction("git-slot ls").WithDetails(map[string]any{"retry_after_ms": 1000})
	code := Write(Streams{Out: &out, Err: &errOut}, FormatJSON, Response{Meta: meta(), Err: e, Warnings: []string{"w"}}, nil)
	if code != 5 {
		t.Fatalf("resource_locked exit %d, want 5", code)
	}
	if errOut.Len() != 0 {
		t.Fatalf("JSON mode wrote stderr: %q", errOut.String())
	}
	m := decode(t, out.Bytes())
	if m["ok"] != false || m["v"] != float64(1) || m["exit"] != float64(5) || m["changed"] != false {
		t.Fatalf("failure envelope fields: %v", m)
	}
	er := m["error"].(map[string]any)
	if er["code"] != "resource_locked" || er["message"] != "pool.lock is held" || er["next_action"] != "git-slot ls" || er["retryable"] != true {
		t.Fatalf("error object: %v", er)
	}
	if _, has := m["data"]; has {
		t.Fatalf("failure without data must omit data: %v", m)
	}
	if w := m["warnings"].([]any); len(w) != 1 {
		t.Fatalf("warnings lost on failure: %v", m)
	}
}

func TestWriteJSONPartialFailureKeepsDataAndChanged(t *testing.T) {
	var out bytes.Buffer
	e := New(CodeInternal, "x").MarkChanged()
	Write(Streams{Out: &out, Err: &bytes.Buffer{}}, FormatJSON, Response{Meta: meta(), Data: map[string]any{"path": "/p"}, Err: e}, nil)
	m := decode(t, out.Bytes())
	if m["changed"] != true || m["data"].(map[string]any)["path"] != "/p" {
		t.Fatalf("partial failure must carry data and changed:true: %v", m)
	}
}

func TestWriteTextFailureKeepsStdoutEmpty(t *testing.T) {
	var out, errOut bytes.Buffer
	e := New(CodeUsage, "missing <branch>").WithHint("see help").WithNextAction("git-slot --help")
	code := Write(Streams{Out: &out, Err: &errOut}, FormatText, Response{Meta: meta(), Err: e}, nil)
	if code != 2 {
		t.Fatalf("usage exit %d, want 2", code)
	}
	if out.Len() != 0 {
		t.Fatalf("text failure wrote stdout: %q", out.String())
	}
	s := errOut.String()
	for _, want := range []string{"error [usage]: missing <branch>", "hint: see help", "next: git-slot --help"} {
		if !strings.Contains(s, want) {
			t.Fatalf("stderr %q lacks %q", s, want)
		}
	}
	if strings.ContainsRune(s, 0x1b) {
		t.Fatalf("ANSI on stderr: %q", s)
	}
}

func TestWriteTextSuccessRendersDataAndWarnsOnStderr(t *testing.T) {
	var out, errOut bytes.Buffer
	render := func(d any) string { return "hello " + d.(string) }
	code := Write(Streams{Out: &out, Err: &errOut}, FormatText, Response{Meta: meta(), Data: "world", Warnings: []string{"stale"}}, render)
	if code != 0 || out.String() != "hello world\n" || errOut.String() != "warning: stale\n" {
		t.Fatalf("text success: code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
}

func TestWriteTextRendererPanicFallsBackToJSON(t *testing.T) {
	var out bytes.Buffer
	render := func(d any) string { return d.(string) }
	Write(Streams{Out: &out, Err: &bytes.Buffer{}}, FormatText, Response{Meta: meta(), Data: 42}, render)
	if strings.TrimSpace(out.String()) != "42" {
		t.Fatalf("panicking renderer must fall back to JSON, got %q", out.String())
	}
}

// TestExitCodeMap pins spec §3.2: every exit class 0..7 is published exactly
// once, and every error code maps into a class 1..7.
func TestExitCodeMap(t *testing.T) {
	classes := ExitClasses()
	if len(classes) != 8 {
		t.Fatalf("want 8 exit classes, got %d", len(classes))
	}
	for i, c := range classes {
		if c.Exit != i || c.Meaning == "" || c.Name == "" {
			t.Fatalf("exit class %d: %+v", i, c)
		}
	}
	want := map[Code]int{
		CodeInternal: 1, CodeGitFailed: 1, CodeCancelled: 1,
		CodeUsage: 2, CodeInvalidInput: 2, CodeConfirmationRequired: 2, CodeConfirmationMismatch: 2,
		CodeUnknownConfigKey: 2, CodeInvalidConfig: 2, CodeTTYRequired: 2,
		CodeRollbackIncomplete: 1,
		CodeNotFound:           4,
		CodeResourceLocked:     5, CodePreconditionFailed: 5,
		CodePoolFull: 5, CodeBaseUnset: 5, CodeSlotNotFree: 5, CodeMainWorktree: 5,
		CodeBranchCheckedOut: 5, CodeStartPointConflict: 5,
		CodeRemoteAuth: 3, CodeDirty: 5, CodeAnchorConflict: 5, CodeSubmodulesIncomplete: 7, CodeUnpushedCommits: 5,
		CodeHookUnapproved: 6, CodeHookRejected: 5, CodeHookFailed: 7, CodePlanChanged: 5,
		CodeLeaseMismatch: 5, CodeSlotBroken: 5, CodeBranchExists: 5,
	}
	for c, exit := range want {
		if got := ExitCode(c); got != exit {
			t.Errorf("%s exits %d, want %d", c, got, exit)
		}
	}
	for _, info := range Codes() {
		if info.Exit < 1 || info.Exit > 7 || info.Description == "" {
			t.Errorf("code %+v outside the published classes", info)
		}
		if _, pinned := want[info.Code]; !pinned {
			t.Errorf("code %s has no pinned exit in this test", info.Code)
		}
	}
	if ExitCode(Code("no_such_code")) != 1 {
		t.Fatal("an undeclared code must exit 1")
	}
}

func TestAsWrapsUntypedErrorsAsInternal(t *testing.T) {
	if e := As(errString("boom")); e.Code != CodeInternal || e.Message != "boom" {
		t.Fatalf("As: %+v", e)
	}
	orig := New(CodeNotFound, "x")
	if As(orig) != orig {
		t.Fatal("As must return a typed error unchanged")
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestIsTerminalRejectsDevNull(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if isTerminal(f.Fd()) {
		t.Fatal("/dev/null is a character device, not a terminal")
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errString("EPIPE") }

func TestWriteJSONEncodeFailureExits1(t *testing.T) {
	if code := Write(Streams{Out: brokenWriter{}, Err: &bytes.Buffer{}}, FormatJSON, Response{Meta: meta(), Data: 1}, nil); code != 1 {
		t.Fatalf("a success that could not be printed must exit 1, got %d", code)
	}
	if code := Write(Streams{Out: brokenWriter{}, Err: &bytes.Buffer{}}, FormatJSON, Response{Meta: meta(), Err: New(CodeNotFound, "x")}, nil); code != 4 {
		t.Fatalf("a failure keeps its own exit even when printing fails, got %d", code)
	}
}

// TestHookExitOverride: hook_failed exits 7 (the target state was reached)
// unless the error overrides it, as assign's post-create failure does
// (exit 5: the slot stayed free). Both output formats honor the override.
func TestHookExitOverride(t *testing.T) {
	for _, f := range []Format{FormatJSON, FormatText} {
		var out, errOut bytes.Buffer
		code := Write(Streams{Out: &out, Err: &errOut}, f, Response{Meta: meta(), Err: New(CodeHookFailed, "post-park failed").MarkChanged()}, nil)
		if code != 7 {
			t.Fatalf("format %d: hook_failed exit %d, want 7", f, code)
		}
		out.Reset()
		errOut.Reset()
		code = Write(Streams{Out: &out, Err: &errOut}, f, Response{Meta: meta(), Err: New(CodeHookFailed, "post-create failed").WithExit(5).MarkChanged()}, nil)
		if code != 5 {
			t.Fatalf("format %d: overridden hook_failed exit %d, want 5", f, code)
		}
		if f == FormatJSON {
			if m := decode(t, out.Bytes()); m["exit"] != float64(5) || m["changed"] != true {
				t.Fatalf("envelope must report the overridden exit: %v", m)
			}
		}
	}
	for _, bad := range []int{0, 8, -1} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("WithExit(%d) must panic: exits are 1..7", bad)
				}
			}()
			New(CodeHookFailed, "x").WithExit(bad)
		}()
	}
}

func TestHookPlanChangedIsRetryableAndUnapprovedIsSix(t *testing.T) {
	if e := New(CodePlanChanged, "x"); !e.Retryable || ExitCode(CodePlanChanged) != 5 {
		t.Fatalf("plan_changed must be retryable exit 5: %+v", e)
	}
	if ExitCode(CodeHookUnapproved) != 6 {
		t.Fatal("hook_unapproved must exit 6")
	}
}

func TestHookLogPathInMeta(t *testing.T) {
	var out bytes.Buffer
	m := meta()
	m.LogPath = "/state/logs/x.log"
	Write(Streams{Out: &out, Err: &out}, FormatJSON, Response{Meta: m, Data: 1}, nil)
	if got := decode(t, out.Bytes())["meta"].(map[string]any)["log_path"]; got != "/state/logs/x.log" {
		t.Fatalf("meta.log_path: %v", got)
	}
	out.Reset()
	Write(Streams{Out: &out, Err: &out}, FormatJSON, Response{Meta: meta(), Data: 1}, nil)
	if _, has := decode(t, out.Bytes())["meta"].(map[string]any)["log_path"]; has {
		t.Fatal("meta.log_path must be omitted when no hook ran")
	}
}

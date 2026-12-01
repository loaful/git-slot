package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/registry"
	"github.com/loaful/git-slot/internal/sanitize"
)

// seamRegistry declares verbs shaped like the ones later Slices add
// (assign, remove, park, hook approve, shell-init, tui, ls). It proves those
// Slices can add them as table entries: every gate they need already works.
func seamRegistry(t *testing.T) *registry.Registry {
	echo := func(env *registry.Env, in registry.Input) (registry.Result, error) {
		return registry.Result{Data: map[string]any{
			"branch": in.Arg("branch"), "slot": in.Arg("slot"), "from": in.Str("from"),
			"wait_ms": in.Duration("wait").Milliseconds(), "limit": in.Int("limit"),
			"dry_run": in.Bool("dry-run"), "confirm": in.Str("confirm"),
		}}, nil
	}
	r := &registry.Registry{
		Groups: []registry.Group{{Name: "hook", Summary: "project hooks"}},
		Verbs: []*registry.Verb{
			{Path: []string{"assign"}, Summary: "assign", Mutating: true, Run: echo,
				Args: []registry.Arg{{Name: "branch", Kind: sanitize.Branch, Required: true}},
				Flags: []registry.Flag{
					{Name: "from", Kind: registry.FlagString, Input: sanitize.Rev},
					{Name: "slot", Kind: registry.FlagString, Input: sanitize.Slot},
					{Name: "wait", Kind: registry.FlagDuration, Default: "10s"},
					{Name: "dry-run", Kind: registry.FlagBool},
				}},
			{Path: []string{"remove"}, Summary: "remove", Mutating: true, Run: echo,
				Args:    []registry.Arg{{Name: "slot", Kind: sanitize.Slot, Required: true}},
				Flags:   []registry.Flag{{Name: "confirm", Kind: registry.FlagString, Input: sanitize.Slot}, {Name: "dry-run", Kind: registry.FlagBool}, {Name: "wait", Kind: registry.FlagDuration, Default: "10s"}, {Name: "keep", Kind: registry.FlagInt, Default: "1", Min: 0}},
				Confirm: &registry.Confirm{Flag: "confirm", Target: "slot"}},
			{Path: []string{"park"}, Summary: "park", Mutating: true, Run: echo,
				Args:    []registry.Arg{{Name: "slot", Kind: sanitize.Slot, Required: true}},
				Flags:   []registry.Flag{{Name: "discard", Kind: registry.FlagBool}, {Name: "confirm", Kind: registry.FlagString, Input: sanitize.Slot}, {Name: "dry-run", Kind: registry.FlagBool}},
				Confirm: &registry.Confirm{Flag: "confirm", Target: "slot", When: "discard"}},
			{Path: []string{"hook", "approve"}, Summary: "approve", Mutating: true, Run: echo,
				Flags:   []registry.Flag{{Name: "confirm", Kind: registry.FlagString, Input: sanitize.Digest}},
				Confirm: &registry.Confirm{Flag: "confirm"}},
			{Path: []string{"shell-init"}, Summary: "shell-init", Output: registry.OutputText,
				Args: []registry.Arg{{Name: "shell", Kind: sanitize.Name, Required: true}},
				Run: func(*registry.Env, registry.Input) (registry.Result, error) {
					return registry.Result{Data: "slot() { :; }"}, nil
				},
				Text: func(d any) string { return d.(string) }},
			{Path: []string{"tui"}, Summary: "tui", Interactive: true, Bare: true,
				Run: func(*registry.Env, registry.Input) (registry.Result, error) {
					return registry.Result{Data: "drew"}, nil
				}},
			{Path: []string{"ls"}, Summary: "ls", Run: echo,
				Flags: []registry.Flag{{Name: "limit", Kind: registry.FlagInt, Default: "20", Min: 1, Max: 500}, {Name: "fields", Kind: registry.FlagString, Input: sanitize.Fields}}},
			{Path: []string{"path"}, Summary: "path", Run: echo,
				Args: []registry.Arg{{Name: "target", Kind: sanitize.Target, Required: true}}},
			{Path: []string{"boom"}, Summary: "panics", Run: func(*registry.Env, registry.Input) (registry.Result, error) {
				panic("kaboom")
			}},
		},
	}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	return r
}

func data(t *testing.T, r result) map[string]any {
	t.Helper()
	return wantOK(t, r)["data"].(map[string]any)
}

func TestSeamMissingArgsAreUsageEnvelopes(t *testing.T) {
	w := newWorld(t)
	for _, args := range [][]string{{"assign"}, {"remove"}, {"park"}} {
		wantError(t, w.run(seamRegistry(t), args...), 2, envelope.CodeUsage)
	}
}

func TestSeamHostileIDsExit2(t *testing.T) {
	w := newWorld(t)
	for _, p := range hostile {
		for _, args := range [][]string{
			{"assign", p}, {"assign", "ok", "--from", p}, {"assign", "ok", "--slot", p},
			{"remove", p, "--confirm", p}, {"park", p}, {"hook", "approve", "--confirm", p},
			{"path", p}, {"ls", "--fields", p},
		} {
			r := w.run(seamRegistry(t), args...)
			if r.code != 2 {
				t.Errorf("%q exited %d, want 2", args, r.code)
			}
			envelopeOf(t, r)
		}
	}
}

func TestSeamDurationIntAndDefaults(t *testing.T) {
	w := newWorld(t)
	d := data(t, w.run(seamRegistry(t), "assign", "feature/x", "--from", "origin/main"))
	if d["wait_ms"] != float64(10000) || d["from"] != "origin/main" || d["branch"] != "feature/x" {
		t.Fatalf("defaults: %v", d)
	}
	if d := data(t, w.run(seamRegistry(t), "assign", "b", "--wait=250ms")); d["wait_ms"] != float64(250) {
		t.Fatalf("--wait=250ms: %v", d)
	}
	for _, bad := range []string{"soon", "-1s", "10"} {
		wantError(t, w.run(seamRegistry(t), "assign", "b", "--wait", bad), 2, envelope.CodeUsage)
	}
	if d := data(t, w.run(seamRegistry(t), "ls")); d["limit"] != float64(20) {
		t.Fatalf("int default: %v", d)
	}
	for _, bad := range []string{"0", "501", "x"} {
		wantError(t, w.run(seamRegistry(t), "ls", "--limit", bad), 2, envelope.CodeUsage)
	}
	wantError(t, w.run(seamRegistry(t), "assign", "b", "--wait", "1s", "--wait", "2s"), 2, envelope.CodeUsage)
}

// TestSeamYesNeverConfirms: -y/--yes is a no-op, so a confirmed verb still
// refuses without --confirm, and the error says how to confirm.
func TestSeamYesNeverConfirms(t *testing.T) {
	w := newWorld(t)
	for _, yes := range []string{"-y", "--yes"} {
		e := wantError(t, w.run(seamRegistry(t), "remove", "3", yes), 2, envelope.CodeConfirmationRequired)
		if e["next_action"] != "git-slot remove 3 --confirm 3" {
			t.Fatalf("next_action: %v", e["next_action"])
		}
		wantError(t, w.run(seamRegistry(t), "park", "3", "--discard", yes), 2, envelope.CodeConfirmationRequired)
		wantError(t, w.run(seamRegistry(t), "hook", "approve", yes), 2, envelope.CodeConfirmationRequired)
	}
	wantError(t, w.run(seamRegistry(t), "remove", "3", "--confirm", "4"), 2, envelope.CodeConfirmationMismatch)
	if d := data(t, w.run(seamRegistry(t), "remove", "3", "--confirm", "3")); d["confirm"] != "3" {
		t.Fatalf("matching confirm: %v", d)
	}
	data(t, w.run(seamRegistry(t), "remove", "3", "--dry-run"))
	data(t, w.run(seamRegistry(t), "park", "3"))
	data(t, w.run(seamRegistry(t), "hook", "approve", "--confirm", strings.Repeat("ab", 32)))
}

func TestSeamPrettyErrorsGoToStderr(t *testing.T) {
	w := newWorld(t)
	for _, args := range [][]string{{"remove", "3"}, {"assign"}, {"assign", "a b"}} {
		r := w.run(seamRegistry(t), append(args, "--pretty")...)
		if r.code != 2 || r.out != "" || r.err == "" || strings.ContainsRune(r.err, 0x1b) {
			t.Errorf("%v --pretty: %+v", args, r)
		}
	}
}

func TestSeamTextOutputVerbPrintsRawOffTerminal(t *testing.T) {
	w := newWorld(t)
	r := w.run(seamRegistry(t), "shell-init", "zsh")
	if r.code != 0 || r.out != "slot() { :; }\n" || r.err != "" {
		t.Fatalf("shell-init off a TTY must print raw text for eval: %+v", r)
	}
	if m := envelopeOf(t, w.run(seamRegistry(t), "shell-init", "zsh", "--json")); m["data"] != "slot() { :; }" {
		t.Fatalf("--json still wraps it: %v", m)
	}
}

func TestSeamInteractiveVerbNeedsTerminal(t *testing.T) {
	w := newWorld(t)
	wantError(t, w.run(seamRegistry(t)), 2, envelope.CodeUsage)
	wantError(t, w.run(seamRegistry(t), "tui"), 2, envelope.CodeTTYRequired)
	w.tty = true
	if r := w.run(seamRegistry(t)); r.code != 0 || !strings.Contains(r.out, "drew") {
		t.Fatalf("bare git-slot at a terminal runs the bare verb: %+v", r)
	}
	for _, args := range [][]string{{"--no-input"}, {"tui", "--no-input"}, {"tui", "--json"}} {
		if r := w.run(seamRegistry(t), args...); r.code != 2 {
			t.Errorf("%v at a terminal must refuse: %+v", args, r)
		}
	}
}

// TestSeamPanicIsInternalExit1WithRedactedDump: a crash is a JSON error
// with exit 1 (not Go's exit 2) and a dump without argument values.
func TestSeamPanicIsInternalExit1WithRedactedDump(t *testing.T) {
	w := newWorld(t)
	e := wantError(t, w.run(seamRegistry(t), "boom", "--json"), 1, envelope.CodeInternal)
	path := filepath.Join(w.env["GIT_SLOT_STATE_DIR"], "crash", "last-crash.json")
	if !strings.Contains(e["hint"].(string), path) {
		t.Fatalf("hint must name the dump: %v", e)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var dump map[string]any
	if err := json.Unmarshal(b, &dump); err != nil || dump["panic"] != "kaboom" {
		t.Fatalf("dump: %s", b)
	}
	if args, _ := json.Marshal(dump["args"]); string(args) != `["boom","--json"]` {
		t.Fatalf("dump args: %s", args)
	}
	r := w.run(seamRegistry(t), "-C", "/secret/place", "boom")
	b, _ = os.ReadFile(path)
	if r.code != 1 || strings.Contains(string(b), "/secret/place") {
		t.Fatalf("a crash dump must not keep argument values: %s", b)
	}
}

func TestSeamWorkDirIsLazyAndChecked(t *testing.T) {
	w := newWorld(t)
	r := &registry.Registry{Verbs: []*registry.Verb{{Path: []string{"where"}, Summary: "where",
		Run: func(env *registry.Env, _ registry.Input) (registry.Result, error) {
			d, err := env.WorkDir()
			return registry.Result{Data: d}, err
		}}}}
	if m := wantOK(t, w.run(r, "where")); m["data"] != w.cwd {
		t.Fatalf("no -C means cwd: %v", m)
	}
	sub := filepath.Join(w.cwd, "sub dir")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if m := wantOK(t, w.run(r, "-C", "sub dir", "where")); m["data"] != sub {
		t.Fatalf("relative -C with a space: %v", m)
	}
	wantError(t, w.run(r, "where", "-C", "/nonexistent/x"), 4, envelope.CodeNotFound)
	wantError(t, w.run(r, "-C", "-x", "where"), 2, envelope.CodeInvalidInput)
}

func TestSeamValidateRejectsBadDeclarations(t *testing.T) {
	noop := func(*registry.Env, registry.Input) (registry.Result, error) { return registry.Result{}, nil }
	for name, v := range map[string]*registry.Verb{
		"shadows a global":   {Path: []string{"a"}, Run: noop, Flags: []registry.Flag{{Name: "json", Kind: registry.FlagBool}}},
		"confirm undeclared": {Path: []string{"a"}, Run: noop, Confirm: &registry.Confirm{Flag: "confirm"}},
		"confirm target":     {Path: []string{"a"}, Run: noop, Flags: []registry.Flag{{Name: "confirm", Kind: registry.FlagString, Input: sanitize.Slot}}, Confirm: &registry.Confirm{Flag: "confirm", Target: "slot"}},
		"string no kind":     {Path: []string{"a"}, Run: noop, Flags: []registry.Flag{{Name: "x", Kind: registry.FlagString}}},
		"int no default":     {Path: []string{"a"}, Run: noop, Flags: []registry.Flag{{Name: "n", Kind: registry.FlagInt}}},
		"dry-run not bool":   {Path: []string{"a"}, Run: noop, Flags: []registry.Flag{{Name: "dry-run", Kind: registry.FlagString, Input: sanitize.Name}}},
		"no run":             {Path: []string{"a"}},
		"reserved errors":    {Path: []string{"errors"}, Run: noop},
		"undeclared group":   {Path: []string{"g", "a"}, Run: noop},
		"bare not tty":       {Path: []string{"a"}, Run: noop, Bare: true},
		"optional first":     {Path: []string{"a"}, Run: noop, Args: []registry.Arg{{Name: "x", Kind: sanitize.Slot}, {Name: "y", Kind: sanitize.Slot, Required: true}}},
		"bad duration":       {Path: []string{"a"}, Run: noop, Flags: []registry.Flag{{Name: "wait", Kind: registry.FlagDuration, Default: "soon"}}},
	} {
		r := &registry.Registry{Verbs: []*registry.Verb{v}}
		if err := r.Validate(); err == nil {
			t.Errorf("%s: Validate accepted it", name)
		}
	}
}

// TestSeamTextOutputVerbErrorsLeaveStdoutEmpty: `eval "$(git-slot
// shell-init)"` must never eval an error envelope.
func TestSeamTextOutputVerbErrorsLeaveStdoutEmpty(t *testing.T) {
	w := newWorld(t)
	for _, args := range [][]string{{"shell-init"}, {"shell-init", "a b"}, {"shell-init", "zsh", "--bogus"}} {
		r := w.run(seamRegistry(t), args...)
		if r.code != 2 || r.out != "" || !strings.Contains(r.err, "error [") {
			t.Errorf("%v: %+v", args, r)
		}
	}
	wantError(t, w.run(seamRegistry(t), "shell-init", "--json"), 2, envelope.CodeUsage)
}

func TestSeamSlotConfirmComparesSlotNumbers(t *testing.T) {
	w := newWorld(t)
	for _, pair := range [][2]string{{"3", "slot-03"}, {"slot-3", "03"}, {"07", "7"}} {
		data(t, w.run(seamRegistry(t), "remove", pair[0], "--confirm", pair[1]))
	}
	wantError(t, w.run(seamRegistry(t), "remove", "3", "--confirm", "slot-13"), 2, envelope.CodeConfirmationMismatch)
}

func TestUnknownFlagsAreQuotedInMessages(t *testing.T) {
	w := newWorld(t)
	for _, args := range [][]string{{"--\x1b[31mred", "version"}, {"version", "--\u202eevil"}} {
		r := w.run(Build(), append(args, "--pretty")...)
		if r.code != 2 || strings.ContainsRune(r.err, 0x1b) || strings.ContainsRune(r.err, 0x202e) {
			t.Errorf("%q echoed raw control or bidi bytes: %q", args, r.err)
		}
	}
}

func TestSeamFieldsAndTargetKinds(t *testing.T) {
	w := newWorld(t)
	data(t, w.run(seamRegistry(t), "ls", "--fields", "id,branch,path"))
	for _, target := range []string{"0", "slot-02", "7", "feature/x"} {
		data(t, w.run(seamRegistry(t), "path", target))
	}
	wantError(t, w.run(seamRegistry(t), "path", "HEAD"), 2, envelope.CodeInvalidInput)
}

// TestSeamConfirmNextActionKeepsTheWholeInvocation: the suggested command
// reruns exactly what was asked, -C and non-default values included.
func TestSeamConfirmNextActionKeepsTheWholeInvocation(t *testing.T) {
	w := newWorld(t)
	e := wantError(t, w.run(seamRegistry(t), "-C", "/tmp/my repo", "remove", "3", "--wait", "3s", "--keep", "2"), 2, envelope.CodeConfirmationRequired)
	if e["next_action"] != "git-slot -C '/tmp/my repo' remove 3 --confirm 3 --wait 3s --keep 2" {
		t.Fatalf("next_action: %v", e["next_action"])
	}
}

// TestSeamPrettyAppliesEvenWhenAGlobalFails: --pretty anywhere before --
// selects text even when parsing an earlier global fails.
func TestSeamPrettyAppliesEvenWhenAGlobalFails(t *testing.T) {
	w := newWorld(t)
	for _, args := range [][]string{{"-C", "-bad", "version", "--pretty"}, {"--pretty", "-C"}} {
		r := w.run(Build(), args...)
		if r.code != 2 || r.out != "" || !strings.Contains(r.err, "error [") {
			t.Errorf("%q: %+v", args, r)
		}
	}
}

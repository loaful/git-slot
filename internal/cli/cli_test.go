package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/skill"
)

func TestSchemaListsExactlyTheFoundationVerbs(t *testing.T) {
	w := newWorld(t)
	m := wantOK(t, w.run(Build(), "schema"))
	d := m["data"].(map[string]any)
	if d["envelope_version"] != float64(1) || !strings.HasPrefix(d["error_mode"].(string), "stdout_envelope") {
		t.Fatalf("schema header: %v", d)
	}
	var ids []string
	for _, c := range d["commands"].([]any) {
		ids = append(ids, c.(map[string]any)["id"].(string))
	}
	if got := strings.Join(ids, ","); got != "assign,park,ls,path,remove,version,schema,skill.show,skill.install,hook.ls,hook.run,hook.approve,tui,shell-init" {
		t.Fatalf("registered verbs: %s", got)
	}
	if len(d["global_flags"].([]any)) != 6 || len(d["input_kinds"].(map[string]any)) != 9 {
		t.Fatalf("global flags or input kinds missing: %v", d)
	}
}

// TestSchemaNeedsNoHomeConfigOrDirectory: schema resolves nothing lazily
// resolvable, so it works with no HOME, no state dir, no cwd, a broken
// config, and a -C that does not exist.
func TestSchemaNeedsNoHomeConfigOrDirectory(t *testing.T) {
	w := newWorld(t)
	w.home, w.cwd, w.env = "", "", map[string]string{}
	wantOK(t, w.run(Build(), "schema"))
	wantOK(t, w.run(Build(), "-C", "/nonexistent/dir", "schema", "errors"))
	w2 := newWorld(t)
	if err := os.WriteFile(filepath.Join(w2.env["GIT_SLOT_STATE_DIR"], "config.toml"), []byte("base = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wantOK(t, w2.run(Build(), "schema"))
}

func TestSchemaErrorsPublishesExitClassesAndCodes(t *testing.T) {
	m := wantOK(t, newWorld(t).run(Build(), "schema", "errors"))
	d := m["data"].(map[string]any)
	exits := d["exit_codes"].([]any)
	if len(exits) != 8 {
		t.Fatalf("want exit classes 0..7, got %d", len(exits))
	}
	for i, e := range exits {
		if e.(map[string]any)["exit"] != float64(i) {
			t.Fatalf("exit class %d out of order: %v", i, e)
		}
	}
	found := false
	for _, c := range d["codes"].([]any) {
		c := c.(map[string]any)
		if c["code"] == "resource_locked" && c["exit"] == float64(5) && c["retryable"] == true {
			found = true
		}
	}
	if !found {
		t.Fatal("resource_locked (5, retryable) missing from schema errors")
	}
}

func TestSchemaOfOneVerbAndGroup(t *testing.T) {
	w := newWorld(t)
	d := wantOK(t, w.run(Build(), "schema", "skill.install"))["data"].(map[string]any)
	if d["mutating"] != true || d["idempotent"] != true || d["supports_dry_run"] != true || d["command"] != "git-slot skill install" {
		t.Fatalf("skill.install schema: %v", d)
	}
	d = wantOK(t, w.run(Build(), "schema", "version"))["data"].(map[string]any)
	if d["mutating"] != false || d["idempotent"] != true || d["supports_dry_run"] != false {
		t.Fatalf("version schema: %v", d)
	}
	g := wantOK(t, w.run(Build(), "schema", "skill"))["data"].(map[string]any)
	if len(g["commands"].([]any)) != 2 {
		t.Fatalf("schema skill: %v", g)
	}
	wantError(t, w.run(Build(), "schema", "unassign"), 2, envelope.CodeUsage)
	for _, p := range hostile {
		if r := w.run(Build(), "schema", p); r.code != 2 {
			t.Errorf("schema %q exited %d, want 2", p, r.code)
		}
	}
}

func TestVersionJSONAndText(t *testing.T) {
	w := newWorld(t)
	d := wantOK(t, w.run(Build(), "version"))["data"].(map[string]any)
	if d["name"] != "git-slot" || d["version"] != version || d["envelope_version"] != float64(1) {
		t.Fatalf("version data: %v", d)
	}
	r := w.run(Build(), "version", "--pretty")
	if r.code != 0 || !strings.HasPrefix(r.out, "git-slot "+version+" (go") || r.err != "" {
		t.Fatalf("version --pretty: %+v", r)
	}
	w.tty = true
	if r := w.run(Build(), "version"); !strings.HasPrefix(r.out, "git-slot ") {
		t.Fatalf("a terminal gets text: %q", r.out)
	}
	if r := w.run(Build(), "version", "--json"); envelopeOf(t, r)["ok"] != true {
		t.Fatalf("--json at a terminal: %q", r.out)
	}
}

func TestSkillShowIsTheEmbeddedDoc(t *testing.T) {
	w := newWorld(t)
	for _, args := range [][]string{{"skill"}, {"skill", "show"}} {
		d := wantOK(t, w.run(Build(), args...))["data"].(map[string]any)
		if d["markdown"] != skill.Doc || d["name"] != "git-slot" {
			t.Fatalf("%v did not return the embedded SKILL.md", args)
		}
	}
	if r := w.run(Build(), "skill", "show", "--pretty"); r.out != skill.Doc {
		t.Fatalf("skill show --pretty must print SKILL.md verbatim")
	}
}

func TestSkillInstallDryRunWritesNothing(t *testing.T) {
	w := newWorld(t)
	if err := os.MkdirAll(filepath.Join(w.home, ".claude", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := wantOK(t, w.run(Build(), "skill", "install", "--dry-run"))["data"].(map[string]any)
	targets := d["targets"].([]any)
	want := []string{filepath.Join(w.home, ".agents", "skills", "git-slot", "SKILL.md"), filepath.Join(w.home, ".claude", "skills", "git-slot", "SKILL.md")}
	if len(targets) != 2 || d["changed"] != true || d["dry_run"] != true {
		t.Fatalf("dry run: %v", d)
	}
	for i, tg := range targets {
		if tg.(map[string]any)["path"] != want[i] {
			t.Fatalf("target %d: %v, want %s", i, tg, want[i])
		}
		if _, err := os.Stat(want[i]); err == nil {
			t.Fatalf("--dry-run wrote %s", want[i])
		}
	}
	if _, err := os.Stat(filepath.Join(w.home, ".agents")); err == nil {
		t.Fatal("--dry-run created ~/.agents")
	}
}

func TestSkillInstallWritesOnlyAgentsWithoutClaudeDirAndIsIdempotent(t *testing.T) {
	w := newWorld(t)
	d := wantOK(t, w.run(Build(), "skill", "install"))["data"].(map[string]any)
	if len(d["targets"].([]any)) != 1 || d["changed"] != true {
		t.Fatalf("install: %v", d)
	}
	b, err := os.ReadFile(filepath.Join(w.home, ".agents", "skills", "git-slot", "SKILL.md"))
	if err != nil || string(b) != skill.Doc {
		t.Fatalf("installed file differs from the embedded doc: %v", err)
	}
	if _, err := os.Stat(filepath.Join(w.home, ".claude")); err == nil {
		t.Fatal("install created ~/.claude when it did not exist")
	}
	d = wantOK(t, w.run(Build(), "skill", "install"))["data"].(map[string]any)
	if d["changed"] != false {
		t.Fatalf("second install must report changed:false: %v", d)
	}
}

// TestSkillInstallCatalogModeWritesOnlyTheCatalog: when rig's
// catalog exists, install writes there alone (never ~/.agents/skills or
// ~/.claude/skills) and names the enable command as next_action.
func TestSkillInstallCatalogModeWritesOnlyTheCatalog(t *testing.T) {
	w := newWorld(t)
	catalog := filepath.Join(w.home, ".agents", "resources", "skills", "local", "shared")
	for _, d := range []string{catalog, filepath.Join(w.home, ".claude", "skills")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	want := filepath.Join(catalog, "git-slot", "SKILL.md")
	next := "rig --resources " + filepath.Join(w.home, ".agents", "resources") + " skills enable local-shared/git-slot/git-slot --scope global --client claude --client codex"
	d := wantOK(t, w.run(Build(), "skill", "install", "--dry-run"))["data"].(map[string]any)
	if tg := d["targets"].([]any); len(tg) != 1 || tg[0].(map[string]any)["path"] != want || d["changed"] != true || d["next_action"] != next {
		t.Fatalf("catalog dry run: %v", d)
	}
	if _, err := os.Stat(want); err == nil {
		t.Fatal("--dry-run wrote the catalog copy")
	}
	d = wantOK(t, w.run(Build(), "skill", "install"))["data"].(map[string]any)
	if tg := d["targets"].([]any); len(tg) != 1 || tg[0].(map[string]any)["path"] != want || d["next_action"] != next {
		t.Fatalf("catalog install: %v", d)
	}
	if b, err := os.ReadFile(want); err != nil || string(b) != skill.Doc {
		t.Fatalf("catalog copy differs from the embedded doc: %v", err)
	}
	for _, p := range []string{filepath.Join(w.home, ".agents", "skills"), filepath.Join(w.home, ".claude", "skills", "git-slot")} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("catalog mode wrote %s", p)
		}
	}
	if d = wantOK(t, w.run(Build(), "skill", "install"))["data"].(map[string]any); d["changed"] != false || d["next_action"] != next {
		t.Fatalf("second catalog install: %v", d)
	}
}

// TestSkillInstallNextActionQuotesTheHome: next_action is pasted into a
// shell, so a home with a space stays one word.
func TestSkillInstallNextActionQuotesTheHome(t *testing.T) {
	w := newWorld(t)
	w.home = filepath.Join(t.TempDir(), "home with space")
	if err := os.MkdirAll(filepath.Join(w.home, ".agents", "resources", "skills", "local", "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	next := "rig --resources '" + filepath.Join(w.home, ".agents", "resources") + "' skills enable local-shared/git-slot/git-slot --scope global --client claude --client codex"
	d := wantOK(t, w.run(Build(), "skill", "install", "--dry-run"))["data"].(map[string]any)
	if d["next_action"] != next {
		t.Fatalf("next_action = %v, want %s", d["next_action"], next)
	}
}

// TestSkillInstallDirWritesOnlyThatDir: --dir wins over the catalog and the
// fallback, needs no HOME, and a relative dir resolves against -C.
func TestSkillInstallDirWritesOnlyThatDir(t *testing.T) {
	w := newWorld(t)
	for _, d := range []string{filepath.Join(w.home, ".agents", "resources", "skills", "local", "shared"), filepath.Join(w.home, ".claude", "skills")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	abs := filepath.Join(t.TempDir(), "skills")
	d := wantOK(t, w.run(Build(), "skill", "install", "--dir", abs))["data"].(map[string]any)
	want := filepath.Join(abs, "git-slot", "SKILL.md")
	if tg := d["targets"].([]any); len(tg) != 1 || tg[0].(map[string]any)["path"] != want || d["changed"] != true {
		t.Fatalf("--dir install: %v", d)
	}
	if _, ok := d["next_action"]; ok {
		t.Fatalf("--dir is not catalog mode, yet next_action is set: %v", d)
	}
	if b, err := os.ReadFile(want); err != nil || string(b) != skill.Doc {
		t.Fatalf("--dir copy differs from the embedded doc: %v", err)
	}
	for _, p := range []string{filepath.Join(w.home, ".agents", "resources", "skills", "local", "shared", "git-slot"), filepath.Join(w.home, ".agents", "skills"), filepath.Join(w.home, ".claude", "skills", "git-slot")} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("--dir also wrote %s", p)
		}
	}

	proj := t.TempDir()
	w.home = ""
	d = wantOK(t, w.run(Build(), "-C", proj, "skill", "install", "--dir", "out/skills"))["data"].(map[string]any)
	rel := filepath.Join(proj, "out", "skills", "git-slot", "SKILL.md")
	if tg := d["targets"].([]any); len(tg) != 1 || tg[0].(map[string]any)["path"] != rel {
		t.Fatalf("relative --dir under -C: %v", d)
	}
	if _, err := os.Stat(rel); err != nil {
		t.Fatalf("relative --dir did not write %s: %v", rel, err)
	}
	wantError(t, w.run(Build(), "skill", "install", "--dir", "-x"), 2, envelope.CodeInvalidInput)
}

func TestSkillInstallWithoutHomeIsPrecondition(t *testing.T) {
	w := newWorld(t)
	w.home = ""
	wantError(t, w.run(Build(), "skill", "install", "--dry-run"), 5, envelope.CodePreconditionFailed)
}

func TestMissingAndUnknownCommandsAreUsage(t *testing.T) {
	w := newWorld(t)
	e := wantError(t, w.run(Build()), 2, envelope.CodeUsage)
	if e["next_action"] != "git-slot --help" {
		t.Fatalf("next_action: %v", e)
	}
	for _, args := range [][]string{{"unassign", "x"}, {"frobnicate"}, {"skill", "nope"}, {"--bogus", "version"}, {"version", "--bogus"}, {"version", "extra"}, {"version", "--json", "--pretty"}, {"-C"}} {
		wantError(t, w.run(Build(), args...), 2, envelope.CodeUsage)
	}
}

func TestPrettyErrorKeepsStdoutEmpty(t *testing.T) {
	r := newWorld(t).run(Build(), "frobnicate", "--pretty")
	if r.code != 2 || r.out != "" || !strings.Contains(r.err, "error [usage]") || strings.ContainsRune(r.err, 0x1b) {
		t.Fatalf("--pretty error: %+v", r)
	}
}

func TestHelpTiersOffTerminalAreEnvelopes(t *testing.T) {
	w := newWorld(t)
	for args, want := range map[string]string{
		"--help":                 "git-slot schema",
		"skill --help":           "install",
		"skill install -h":       "Examples:",
		"schema --help":          "Arguments:",
		"--help skill install":   "--dry-run",
		"version --help --json":  "git-slot version",
		"skill install --help x": "Guardrails:",
	} {
		d := wantOK(t, w.run(Build(), strings.Fields(args)...))["data"].(map[string]any)
		if !strings.Contains(d["text"].(string), want) {
			t.Errorf("%q help lacks %q:\n%s", args, want, d["text"])
		}
	}
	r := w.run(Build(), "--help", "--pretty")
	if r.code != 0 || !strings.HasPrefix(r.out, "git-slot keeps") {
		t.Fatalf("--help --pretty prints text: %q", r.out)
	}
}

func TestYesIsANoOpEverywhere(t *testing.T) {
	w := newWorld(t)
	for _, args := range [][]string{{"version", "-y"}, {"--yes", "schema"}, {"skill", "install", "--dry-run", "-y"}} {
		wantOK(t, w.run(Build(), args...))
	}
}

func TestGlobalsAnywhereAndDashDashEndsThem(t *testing.T) {
	w := newWorld(t)
	w.tty = true
	if m := envelopeOf(t, w.run(Build(), "skill", "install", "--json", "--dry-run")); m["ok"] != true {
		t.Fatal("--json after the verb must apply")
	}
	if r := w.run(Build(), "schema", "--json", "--", "--json"); r.code != 2 {
		t.Fatalf("a word after -- is an argument, not a global: %+v", r)
	}
}

// TestTraceIDComesFromTheEnvironmentOnly (R7): meta.trace_id is
// GIT_SLOT_TRACE_ID, else AGENT_TRACE_ID, else absent.
func TestTraceIDComesFromTheEnvironmentOnly(t *testing.T) {
	w := newWorld(t)
	trace := func() any {
		t.Helper()
		return wantOK(t, w.run(Build(), "version"))["meta"].(map[string]any)["trace_id"]
	}
	if got := trace(); got != nil {
		t.Fatalf("no trace id set, got %v", got)
	}
	w.env["AGENT_TRACE_ID"] = "agent-1"
	if got := trace(); got != "agent-1" {
		t.Fatalf("AGENT_TRACE_ID: got %v", got)
	}
	w.env["GIT_SLOT_TRACE_ID"] = "own-1"
	if got := trace(); got != "own-1" {
		t.Fatalf("GIT_SLOT_TRACE_ID wins: got %v", got)
	}
}

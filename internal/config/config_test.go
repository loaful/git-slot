package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/loaful/git-slot/internal/envelope"
)

// TestMain points the process at throwaway state and git config, so nothing
// here can reach the real ~/.git-slot or the user's git config.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "git-slot-config-test-")
	if err != nil {
		os.Exit(1)
	}
	os.Setenv("GIT_SLOT_STATE_DIR", dir)
	os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func wantCode(t *testing.T, err error, code envelope.Code) *envelope.Error {
	t.Helper()
	var e *envelope.Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
	return e
}

func TestParseAcceptsMaxSlotsAndHookForms(t *testing.T) {
	f, err := Parse([]byte(`
max_slots = 3
pre-park = "./check.sh"

[post-create]
props = "cp ../local.properties ."
deps = "make deps"
`), Project, "/repo/.config/git-slot.toml")
	if err != nil {
		t.Fatal(err)
	}
	if f.MaxSlots == nil || *f.MaxSlots != 3 {
		t.Fatalf("max_slots: %v", f.MaxSlots)
	}
	want := []Hook{
		{Origin: Project, Phase: PostCreate, Name: "deps", Command: "make deps"},
		{Origin: Project, Phase: PostCreate, Name: "props", Command: "cp ../local.properties ."},
		{Origin: Project, Phase: PrePark, Name: "pre-park", Command: "./check.sh"},
	}
	if !reflect.DeepEqual(f.Hooks, want) {
		t.Fatalf("hooks\n got %+v\nwant %+v", f.Hooks, want)
	}
}

// TestParseRefusesUnknownKeys keeps base, remote, and pool_dir
// unrepresentable: any top-level key but max_slots and the 8 phases fails.
func TestParseMaxSlotsHasNoCeiling(t *testing.T) {
	f, err := Parse([]byte("max_slots = 5000\n"), Project, "f")
	if err != nil || *f.MaxSlots != 5000 {
		t.Fatalf("spec I5: any positive cap is valid: %v %v", f.MaxSlots, err)
	}
}

func TestParseRefusesUnknownKeys(t *testing.T) {
	for _, doc := range []string{`base = "main"`, `remote = "upstream"`, `pool_dir = "/tmp"`, `max-slots = 2`, "[hooks]\na = \"b\"", `post_create = "x"`} {
		_, err := Parse([]byte(doc), User, "/state/config.toml")
		e := wantCode(t, err, envelope.CodeUnknownConfigKey)
		if envelope.ExitCode(e.Code) != 2 {
			t.Fatalf("unknown_config_key must exit 2")
		}
		d := e.Details.(map[string]any)
		if d["file"] != "/state/config.toml" || d["key"] == "" {
			t.Fatalf("details must name file and key: %+v", d)
		}
	}
}

func TestParseRefusesBadValues(t *testing.T) {
	for name, doc := range map[string]string{
		"negative max_slots": `max_slots = -1`,
		"overflow max_slots": `max_slots = 99999999999999999999`,
		"string max_slots":   `max_slots = "3"`,
		"float max_slots":    `max_slots = 2.5`,
		"hook number":        "[post-create]\na = 1",
		"hook empty":         "[post-create]\na = \"\"",
		"hook array":         `post-create = ["a", "b"]`,
		"pipeline form":      "[[post-create]]\na = \"x\"",
		"nested table":       "[post-create.a]\nb = \"x\"",
		"hook bad name":      "[post-create]\n\"a b\" = \"x\"",
		"syntax":             `max_slots = `,
	} {
		_, err := Parse([]byte(doc), Project, "f")
		var e *envelope.Error
		if !errors.As(err, &e) || e.Code != envelope.CodeInvalidConfig {
			t.Errorf("%s: want invalid_config, got %v", name, err)
		}
	}
}

func TestParseSyntaxErrorNamesLine(t *testing.T) {
	_, err := Parse([]byte("max_slots = 3\n[post-create\n"), Project, "f")
	e := wantCode(t, err, envelope.CodeInvalidConfig)
	if d := e.Details.(map[string]any); d["line"] != 2 {
		t.Fatalf("want line 2 in details, got %+v", d)
	}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadMissingFilesIsEmptyConfig(t *testing.T) {
	dir := t.TempDir()
	c, err := Load(ProjectFile(dir), UserFile(filepath.Join(dir, "state")))
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxSlots != 0 || len(c.Hooks) != 0 {
		t.Fatalf("want empty config, got %+v", c)
	}
}

func TestLoadMergesUserAndProject(t *testing.T) {
	repo, state := t.TempDir(), t.TempDir()
	write(t, UserFile(state), "max_slots = 9\n[pre-assign]\nmine = \"u1\"\n")
	write(t, ProjectFile(repo), "max_slots = 3\n[pre-assign]\nteam = \"p1\"\n")
	c, err := Load(ProjectFile(repo), UserFile(state))
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxSlots != 3 {
		t.Fatalf("project max_slots must override the user's: %d", c.MaxSlots)
	}
	got := c.HooksFor(PreAssign)
	if len(got) != 2 || got[0].Origin != User || got[1].Origin != Project {
		t.Fatalf("user hooks run before project hooks: %+v", got)
	}

	write(t, ProjectFile(repo), "[post-park]\nx = \"y\"\n")
	c, err = Load(ProjectFile(repo), UserFile(state))
	if err != nil || c.MaxSlots != 9 {
		t.Fatalf("user max_slots applies when the project sets none: %+v %v", c, err)
	}
	if ProjectFile(repo) != filepath.Join(repo, ".config", "git-slot.toml") || UserFile(state) != filepath.Join(state, "config.toml") {
		t.Fatal("config file locations moved")
	}
}

func TestLoadReportsWhichFileIsBad(t *testing.T) {
	repo, state := t.TempDir(), t.TempDir()
	write(t, ProjectFile(repo), "base = \"main\"\n")
	_, err := Load(ProjectFile(repo), UserFile(state))
	e := wantCode(t, err, envelope.CodeUnknownConfigKey)
	if e.Details.(map[string]any)["file"] != ProjectFile(repo) {
		t.Fatalf("details.file: %+v", e.Details)
	}
}

func TestPhasesAreTheEightSpecPhases(t *testing.T) {
	want := []Phase{"pre-create", "post-create", "pre-assign", "post-assign", "pre-park", "post-park", "pre-remove", "post-remove"}
	if !reflect.DeepEqual(Phases(), want) {
		t.Fatalf("phases %v", Phases())
	}
}

func TestStateDir(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if d, err := StateDir(env(map[string]string{"GIT_SLOT_STATE_DIR": "/tmp/s"}), "/home/u"); err != nil || d != "/tmp/s" {
		t.Fatalf("override: %q %v", d, err)
	}
	if d, err := StateDir(env(nil), "/home/u"); err != nil || d != "/home/u/.git-slot" {
		t.Fatalf("default: %q %v", d, err)
	}
	_, err := StateDir(env(nil), "")
	wantCode(t, err, envelope.CodePreconditionFailed)
	_, err = StateDir(env(map[string]string{"GIT_SLOT_STATE_DIR": "rel/dir"}), "/home/u")
	wantCode(t, err, envelope.CodeInvalidConfig)
}

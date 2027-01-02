package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/registry"
)

// TestStdoutListIsTheSameCommandAsLs: agents type `list` where git-slot says
// `ls`. Every command that lists answers both with the same bytes and exit
// code, help and errors included, and goes by `ls` in what it prints.
func TestStdoutListIsTheSameCommandAsLs(t *testing.T) {
	w := newHookWorld(t)
	w.project(`[pre-park]`, `gate = "true"`)
	wantOK(t, w.do("assign", "feat", "--new-branch", "--no-hooks"))
	listing := 0
	for _, v := range Build().Verbs {
		last := len(v.Path) - 1
		if v.Path[last] != "ls" {
			continue
		}
		listing++
		list := append(append([]string{}, v.Path[:last]...), "list")
		for _, rest := range [][]string{nil, {"--pretty"}, {"--help"}, {"--help", "--pretty"}, {"--bogus"}, {"extra"}, {"--limit", "0"}, {"--limit", "1"}} {
			want := w.do(append(append([]string{}, v.Path...), rest...)...)
			if got := w.do(append(append([]string{}, list...), rest...)...); got != want {
				t.Errorf("%v %v:\n got %+v\nwant %+v", list, rest, got, want)
			}
		}
		if m := wantOK(t, w.do(list...)); m["meta"].(map[string]any)["command"] != v.ID() {
			t.Errorf("%v names itself %v, want %s", list, m["meta"], v.ID())
		}
		dotted := registry.Verb{Path: list}
		if got, want := w.do("schema", dotted.ID()), w.do("schema", v.ID()); got != want || want.code != 0 {
			t.Errorf("schema %s:\n got %+v\nwant %+v", dotted.ID(), got, want)
		}
	}
	if listing < 2 {
		t.Fatalf("found %d commands that list; want ls and hook ls at least", listing)
	}
	wantError(t, w.do("skill", "list"), 2, envelope.CodeUsage)
}

// TestSeamListAndLsNameOneCommand: both words reach a listing command however
// it is declared, and a word that names a command or a group of its own keeps
// that meaning.
func TestSeamListAndLsNameOneCommand(t *testing.T) {
	verb := func(path ...string) *registry.Verb {
		v := &registry.Verb{Path: path, Summary: "s"}
		v.Run = func(*registry.Env, registry.Input) (registry.Result, error) {
			return registry.Result{Data: v.ID()}, nil
		}
		return v
	}
	reg := func(groups []string, verbs ...*registry.Verb) *registry.Registry {
		r := &registry.Registry{Verbs: verbs}
		for _, g := range groups {
			r.Groups = append(r.Groups, registry.Group{Name: g, Summary: "s"})
		}
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		return r
	}
	both := reg([]string{"a", "b"}, verb("ls"), verb("a", "ls"), verb("a", "list"), verb("b", "list"))
	grouped := reg([]string{"list"}, verb("ls"), verb("list", "all"))
	w := newWorld(t)
	for _, c := range []struct {
		reg  *registry.Registry
		args []string
		want string
	}{
		{both, []string{"list"}, "ls"},
		{both, []string{"a", "ls"}, "a.ls"},
		{both, []string{"a", "list"}, "a.list"},
		{both, []string{"b", "list"}, "b.list"},
		{both, []string{"b", "ls"}, "b.list"},
		{grouped, []string{"ls"}, "ls"},
		{grouped, []string{"list", "all"}, "list.all"},
	} {
		if m := wantOK(t, w.run(c.reg, c.args...)); m["data"] != c.want {
			t.Errorf("%v ran %v, want %s", c.args, m["data"], c.want)
		}
	}
	wantError(t, w.run(grouped, "list"), 2, envelope.CodeUsage)
}

// TestSeamCrashDumpKeepsListAsACommandWord: a dump hides values, and `list`
// is none.
func TestSeamCrashDumpKeepsListAsACommandWord(t *testing.T) {
	w := newWorld(t)
	r := &registry.Registry{
		Groups: []registry.Group{{Name: "hook", Summary: "s"}},
		Verbs: []*registry.Verb{{Path: []string{"hook", "ls"}, Summary: "s", Run: func(*registry.Env, registry.Input) (registry.Result, error) {
			panic("kaboom")
		}}},
	}
	wantError(t, w.run(r, "hook", "list"), 1, envelope.CodeInternal)
	b, err := os.ReadFile(filepath.Join(w.env["GIT_SLOT_STATE_DIR"], "crash", "last-crash.json"))
	if err != nil {
		t.Fatal(err)
	}
	var dump map[string]any
	if err := json.Unmarshal(b, &dump); err != nil {
		t.Fatal(err)
	}
	if args, _ := json.Marshal(dump["args"]); string(args) != `["hook","list"]` {
		t.Fatalf("dump args: %s", args)
	}
}

package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/registry"
	"github.com/loaful/git-slot/internal/tui"
)

// fakeTerminal sends its keys once the interface has drawn ready (the
// listing has loaded) and collects what it draws.
type fakeTerminal struct {
	io.Reader
	mu     sync.Mutex
	drawn  bytes.Buffer
	closed bool
}

func (f *fakeTerminal) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.drawn.Write(p)
}

func (f *fakeTerminal) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeTerminal) screen() (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.drawn.String(), f.closed
}

func newFakeTerminal(ready string, keys ...string) *fakeTerminal {
	r, w := io.Pipe()
	f := &fakeTerminal{Reader: r}
	go func() {
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if s, _ := f.screen(); strings.Contains(s, ready) {
				break
			}
			if time.Now().After(end) {
				_ = w.Close()
				return
			}
		}
		for _, k := range keys {
			if _, err := w.Write([]byte(k)); err != nil {
				return
			}
		}
	}()
	return f
}

// runAtTerminal runs git-slot with stdout at a terminal and term as the
// controlling terminal.
func (w *world) runAtTerminal(t *testing.T, term io.ReadWriteCloser, args ...string) result {
	t.Helper()
	var out, errOut bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- Execute(Build(), Process{
			Args:    args,
			Getenv:  func(k string) string { return w.env[k] },
			Home:    w.home,
			Cwd:     w.cwd,
			Now:     time.Now,
			Streams: envelope.Streams{Out: &out, Err: &errOut, OutTTY: true},
			OpenTerminal: func() (io.ReadWriteCloser, error) {
				if term == nil {
					return nil, errors.New("open /dev/tty: device not configured")
				}
				return term, nil
			},
		})
	}()
	select {
	case code := <-done:
		return result{code: code, out: out.String(), err: errOut.String()}
	case <-time.After(30 * time.Second):
		t.Fatal("the tui did not finish")
		return result{}
	}
}

func TestTuiVerbNeedsATerminal(t *testing.T) {
	w := newWorld(t)
	wantError(t, w.run(Build(), "tui"), 2, envelope.CodeTTYRequired)
	// A bare git-slot off a terminal is a usage error, as before the tui.
	wantError(t, w.run(Build()), 2, envelope.CodeUsage)
	w.tty = true
	wantError(t, w.run(Build(), "tui", "--json"), 2, envelope.CodeTTYRequired)
	wantError(t, w.run(Build(), "--json"), 2, envelope.CodeUsage)
	for _, args := range [][]string{{"tui", "--no-input"}, {"--no-input"}} {
		if r := w.run(Build(), args...); r.code != 2 || r.out != "" {
			t.Errorf("%v at a terminal must refuse with exit 2 and nothing on stdout: %+v", args, r)
		}
	}
	// stdout is a terminal but there is no controlling terminal to draw on.
	for _, args := range [][]string{{"tui"}, {}} {
		r := w.run(Build(), args...)
		if r.code != 2 || r.out != "" || !strings.Contains(r.err, "tty_required") {
			t.Errorf("%v without a terminal to open: %+v", args, r)
		}
		r = w.runAtTerminal(t, nil, args...)
		if r.code != 2 || !strings.Contains(r.err, "tty_required") {
			t.Errorf("%v when /dev/tty fails to open: %+v", args, r)
		}
	}
}

func TestTuiVerbChoiceHandsThePathToTheShell(t *testing.T) {
	w := newRepoWorld(t)
	wantOK(t, w.do("assign", "feat"))
	cd := filepath.Join(t.TempDir(), "cd")
	if err := os.WriteFile(cd, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w.env["GIT_SLOT_CD_FILE"] = cd

	term := newFakeTerminal("slot-01", "j", "\r")
	r := w.runAtTerminal(t, term, "tui")
	if r.code != 0 || r.out != "" {
		t.Fatalf("choosing a slot exits 0 and prints nothing: %+v", r)
	}
	if b, _ := os.ReadFile(cd); string(b) != w.slot(1) {
		t.Fatalf("cd file holds %q, want %q", b, w.slot(1))
	}
	if drawn, closed := term.screen(); !closed || !strings.Contains(drawn, "feat") {
		t.Fatalf("the tui draws on the terminal it opened and closes it (closed=%v)", closed)
	}

	// A bare git-slot at a terminal is the tui; q leaves the cd file alone.
	if err := os.WriteFile(cd, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if r := w.runAtTerminal(t, newFakeTerminal("slot-01", "q")); r.code != 0 || r.out != "" {
		t.Fatalf("bare git-slot, q: %+v", r)
	}
	if b, _ := os.ReadFile(cd); len(b) != 0 {
		t.Fatalf("quitting wrote %q to the cd file", b)
	}

	// Without GIT_SLOT_CD_FILE a choice prints nothing extra.
	delete(w.env, "GIT_SLOT_CD_FILE")
	if r := w.runAtTerminal(t, newFakeTerminal("slot-01", "\r"), "tui"); r.code != 0 || r.out != "" || r.err != "" {
		t.Fatalf("a choice without a cd file: %+v", r)
	}
}

// withoutVerb is Build() minus one verb, the shape of a build that lacks it.
func withoutVerb(id string) *registry.Registry {
	r := Build()
	var keep []*registry.Verb
	for _, v := range r.Verbs {
		if v.ID() != id {
			keep = append(keep, v)
		}
	}
	r.Verbs = keep
	return r
}

func TestTuiBackendDrivesTheRegisteredVerbs(t *testing.T) {
	w := newRepoWorld(t)
	cd := filepath.Join(t.TempDir(), "cd")
	if err := os.WriteFile(cd, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w.env["GIT_SLOT_CD_FILE"] = cd
	env := &registry.Env{
		Getenv: func(k string) string { return w.env[k] }, Home: w.home,
		// -C carries the repository; the process runs elsewhere.
		Cwd: t.TempDir(), Dir: w.repo, Now: time.Now, Registry: withoutVerb("park"),
	}
	b := newVerbBackend(env)

	got, err := b.Assign("feat")
	if err != nil || got.Slot != 1 || got.Path != w.slot(1) || got.Branch != "feat" || !got.Changed {
		t.Fatalf("Assign: %+v %v", got, err)
	}
	if bs, _ := os.ReadFile(cd); len(bs) != 0 {
		t.Fatalf("the tui's own assign must not hand a cd to the shell: %q", bs)
	}
	l, err := b.List()
	if err != nil || l.Main != w.repo || l.Total != 1 || len(l.Items) != 1 {
		t.Fatalf("List: %+v %v", l, err)
	}
	if s := l.Items[0]; s.ID != 1 || s.Slot != "slot-01" || s.State != "attached" || s.Branch != "feat" || len(s.Head) != 40 || s.Path != w.slot(1) {
		t.Fatalf("List item: %+v", s)
	}

	if err := b.Park(1, false); !errors.Is(err, tui.ErrUnavailable) {
		t.Fatalf("park without a park verb: %v", err)
	}
	var e *envelope.Error
	if err := b.Remove(1); !errors.As(err, &e) || e.Code != envelope.CodeSlotNotFree || e.Message == "" {
		t.Fatalf("removing an attached slot: %v", err)
	}
	if _, err := b.Assign("bad..name"); !errors.As(err, &e) || e.Code != envelope.CodeInvalidInput {
		t.Fatalf("a hostile branch is refused by the verb: %v", err)
	}
}

func TestTuiBackendParkMapsToTheParkVerb(t *testing.T) {
	var got []string
	r := withoutVerb("park")
	r.Verbs = append(r.Verbs, &registry.Verb{
		Path: []string{"park"}, Summary: "park", Mutating: true,
		Args: []registry.Arg{{Name: "slot", Kind: "target", Required: true}},
		Flags: []registry.Flag{
			{Name: "discard", Kind: registry.FlagBool},
			{Name: "confirm", Kind: registry.FlagString, Input: "slot"},
		},
		Confirm: &registry.Confirm{Flag: "confirm", Target: "slot", When: "discard"},
		Run: func(_ *registry.Env, in registry.Input) (registry.Result, error) {
			got = append(got, in.Arg("slot")+" discard="+boolWord(in.Bool("discard"))+" confirm="+in.Str("confirm"))
			return registry.Result{Data: map[string]any{"changed": true}}, nil
		},
	})
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	w := newWorld(t)
	b := newVerbBackend(&registry.Env{Getenv: func(k string) string { return w.env[k] }, Home: w.home, Cwd: w.cwd, Now: time.Now, Registry: r})
	if err := b.Park(3, false); err != nil {
		t.Fatal(err)
	}
	// park's target may be a slot or a branch (spec: park <slot|branch>), so
	// the confirmation must be the very string the target is.
	if err := b.Park(3, true); err != nil {
		t.Fatalf("abandon must pass park's own confirmation gate: %v", err)
	}
	want := []string{"3 discard=false confirm=", "3 discard=true confirm=3"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("park argv: %q, want %q", got, want)
	}
}

func boolWord(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

package tui

import (
	"bytes"
	"errors"
	"io"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/loaful/git-slot/internal/envelope"
)

type call struct {
	verb, arg string
	slot      int
	discard   bool
}

// fakeBackend serves a fixed listing and records every call.
type fakeBackend struct {
	listing  Listing
	calls    []call
	assigned Assigned
	parkErr  error
	rmErr    error
}

func (f *fakeBackend) List() (Listing, error) {
	f.calls = append(f.calls, call{verb: "list"})
	return f.listing, nil
}

func (f *fakeBackend) Assign(branch string) (Assigned, error) {
	f.calls = append(f.calls, call{verb: "assign", arg: branch})
	return f.assigned, nil
}

func (f *fakeBackend) Park(slot int, discard bool) error {
	f.calls = append(f.calls, call{verb: "park", slot: slot, discard: discard})
	return f.parkErr
}

func (f *fakeBackend) Remove(slot int) error {
	f.calls = append(f.calls, call{verb: "remove", slot: slot})
	return f.rmErr
}

// actions are the calls other than list.
func (f *fakeBackend) actions() []call {
	var out []call
	for _, c := range f.calls {
		if c.verb != "list" {
			out = append(out, c)
		}
	}
	return out
}

const fullHead = "0123456789abcdef0123456789abcdef01234567"

func pool() Listing {
	return Listing{Main: "/r/repo", Total: 4, Items: []Slot{
		{ID: 1, Slot: "slot-01", State: "free", Head: fullHead, Path: "/r/repo.slots/slot-01", Problems: []Problem{}},
		{ID: 2, Slot: "slot-02", State: "attached", Branch: "feat/login", Head: "a1b2c3d4e5f6", Path: "/r/repo.slots/slot-02", Problems: []Problem{}},
		{ID: 3, Slot: "slot-03", State: "busy", Path: "/r/repo.slots/slot-03", Problems: []Problem{}},
		{ID: 4, Slot: "slot-04", State: "broken", Branch: "fix/x", Head: "ffffeeeeddddcccc", Path: "/r/repo.slots/slot-04", Problems: []Problem{
			{Code: "dirty", Member: ".", Message: "slot marked free has changes", NextAction: "git -C /r/repo.slots/slot-04 status"},
		}},
	}}
}

// drive feeds msg to m and runs every command it returns, feeding each
// result back, until no command is left. It stops at tea.Quit.
func drive(t *testing.T, m Model, msg tea.Msg) (Model, bool) {
	t.Helper()
	next, cmd := m.Update(msg)
	m = next.(Model)
	for cmd != nil {
		out := cmd()
		if _, quit := out.(tea.QuitMsg); quit {
			return m, true
		}
		if batch, ok := out.(tea.BatchMsg); ok {
			for _, c := range batch {
				if c == nil {
					continue
				}
				var quit bool
				if m, quit = drive(t, m, c()); quit {
					return m, true
				}
			}
			return m, false
		}
		if out == nil {
			return m, false
		}
		next, cmd = m.Update(out)
		m = next.(Model)
	}
	return m, false
}

func start(t *testing.T, b *fakeBackend) Model {
	t.Helper()
	m := New(b)
	cmd := m.Init()
	if cmd == nil {
		t.Fatal("Init must load the listing")
	}
	m, _ = drive(t, m, cmd())
	return m
}

func key(s string) tea.Msg {
	switch s {
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEscape}
	case "up":
		return tea.KeyPressMsg{Code: tea.KeyUp}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	case "backspace":
		return tea.KeyPressMsg{Code: tea.KeyBackspace}
	case "ctrl+c":
		return tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	}
	r := []rune(s)[0]
	if r >= 'A' && r <= 'Z' {
		// A terminal sends Shift+D as the base key with shift and text "D".
		return tea.KeyPressMsg{Code: r + ('a' - 'A'), Mod: tea.ModShift, Text: s}
	}
	return tea.KeyPressMsg{Code: r, Text: s}
}

func press(t *testing.T, m Model, keys ...string) (Model, bool) {
	t.Helper()
	var quit bool
	for _, k := range keys {
		if m, quit = drive(t, m, key(k)); quit {
			return m, true
		}
	}
	return m, false
}

func typeText(t *testing.T, m Model, text string) Model {
	t.Helper()
	for _, r := range text {
		var quit bool
		if m, quit = drive(t, m, tea.KeyPressMsg{Code: r, Text: string(r)}); quit {
			t.Fatalf("typing %q quit the interface", text)
		}
	}
	return m
}

var ansiSeq = regexp.MustCompile(`\x1b\[[0-9;:?]*[A-Za-z]`)

func view(m Model) string { return ansiSeq.ReplaceAllString(m.View().Content, "") }

// selected is the slot id the detail pane shows.
func selected(t *testing.T, m Model) string {
	t.Helper()
	v := view(m)
	re := regexp.MustCompile(`(?m)^\s*slot: (\S+)`)
	got := re.FindStringSubmatch(v)
	if got == nil {
		t.Fatalf("no detail pane in view:\n%s", v)
	}
	return got[1]
}

func TestTuiListNavigation(t *testing.T) {
	m := start(t, &fakeBackend{listing: pool()})
	if got := selected(t, m); got != "slot-00" {
		t.Fatalf("the main worktree is the first row, got %s", got)
	}
	m, _ = press(t, m, "j", "down")
	if got := selected(t, m); got != "slot-02" {
		t.Fatalf("j then down: %s", got)
	}
	m, _ = press(t, m, "k")
	if got := selected(t, m); got != "slot-01" {
		t.Fatalf("k: %s", got)
	}
	m, _ = press(t, m, "up", "up", "up")
	if got := selected(t, m); got != "slot-00" {
		t.Fatalf("up stops at the top: %s", got)
	}
	m, _ = press(t, m, "j", "j", "j", "j", "j", "j", "j")
	if got := selected(t, m); got != "slot-04" {
		t.Fatalf("down stops at the bottom: %s", got)
	}
}

func TestTuiChooseForCd(t *testing.T) {
	for _, k := range []string{"enter", "c"} {
		m := start(t, &fakeBackend{listing: pool()})
		m, _ = press(t, m, "j", "j")
		m, quit := press(t, m, k)
		if !quit {
			t.Fatalf("%s must quit", k)
		}
		c, ok := m.Chosen()
		if !ok || c.Slot != 2 || c.Path != "/r/repo.slots/slot-02" {
			t.Fatalf("%s chose %+v %v", k, c, ok)
		}
	}
	m := start(t, &fakeBackend{listing: pool()})
	m, _ = press(t, m, "enter")
	if c, ok := m.Chosen(); !ok || c.Slot != 0 || c.Path != "/r/repo" {
		t.Fatalf("choosing slot 0 is the main worktree: %+v", c)
	}
}

func TestTuiQuitChoosesNothing(t *testing.T) {
	for _, k := range []string{"q", "esc", "ctrl+c"} {
		b := &fakeBackend{listing: pool()}
		m, quit := press(t, start(t, b), "j", k)
		if !quit {
			t.Fatalf("%s must quit", k)
		}
		if _, ok := m.Chosen(); ok {
			t.Fatalf("%s must not choose a slot", k)
		}
		if len(b.actions()) != 0 {
			t.Fatalf("%s called the backend: %v", k, b.actions())
		}
	}
}

func TestTuiAssignPrompt(t *testing.T) {
	b := &fakeBackend{listing: pool(), assigned: Assigned{Slot: 2, SlotID: "slot-02", Path: "/r/repo.slots/slot-02", Branch: "fix/quick-jx", Changed: true}}
	m := start(t, b)
	m, _ = press(t, m, "a")
	// Every printable key is text in the prompt: j, x, q, c, D do nothing else.
	m = typeText(t, m, "fix/quick-jxqcD")
	m, _ = press(t, m, "backspace", "backspace", "backspace")
	if !strings.Contains(view(m), "fix/quick-jx") {
		t.Fatalf("prompt must echo the branch:\n%s", view(m))
	}
	if len(b.actions()) != 0 {
		t.Fatalf("typing called the backend: %v", b.actions())
	}
	m, quit := press(t, m, "enter")
	if quit {
		t.Fatal("assign must not quit")
	}
	if got := b.actions(); len(got) != 1 || got[0] != (call{verb: "assign", arg: "fix/quick-jx"}) {
		t.Fatalf("assign calls: %v", got)
	}
	if got := selected(t, m); got != "slot-02" {
		t.Fatalf("the assigned slot is selected after the refresh, got %s", got)
	}
	if !strings.Contains(view(m), "slot-02") || !strings.Contains(view(m), "fix/quick-jx") {
		t.Fatalf("status names the assignment:\n%s", view(m))
	}

	// esc cancels the prompt without quitting or calling the backend.
	m, _ = press(t, m, "a")
	m = typeText(t, m, "other")
	m, quit = press(t, m, "esc")
	if quit || len(b.actions()) != 1 {
		t.Fatalf("esc in the prompt: quit=%v calls=%v", quit, b.actions())
	}
	if _, quit = press(t, m, "q"); !quit {
		t.Fatal("after esc the list keys work again")
	}

	// An empty branch never reaches the backend.
	m, _ = press(t, start(t, b), "a", "enter")
	if len(b.actions()) != 1 {
		t.Fatalf("an empty branch called assign: %v", b.actions())
	}
}

func TestTuiParkDelivers(t *testing.T) {
	b := &fakeBackend{listing: pool()}
	m, _ := press(t, start(t, b), "j", "j", "p")
	if got := b.actions(); len(got) != 1 || got[0] != (call{verb: "park", slot: 2}) {
		t.Fatalf("p parks the selected slot with delivery: %v", got)
	}
	if !strings.Contains(view(m), "parked slot-02") {
		t.Fatalf("status:\n%s", view(m))
	}
}

func TestTuiAbandonConfirmsBySlotID(t *testing.T) {
	b := &fakeBackend{listing: pool()}
	m, _ := press(t, start(t, b), "j", "j", "D")
	if !strings.Contains(view(m), "slot-02") {
		t.Fatalf("the abandon prompt names the slot:\n%s", view(m))
	}
	for _, wrong := range []string{"3", "slot-01", "feat/login", "yes"} {
		m, _ = press(t, start(t, b), "j", "j", "D")
		m = typeText(t, m, wrong)
		m, _ = press(t, m, "enter")
		if len(b.actions()) != 0 {
			t.Fatalf("typing %q called the backend: %v", wrong, b.actions())
		}
		if !strings.Contains(view(m), "does not match") {
			t.Fatalf("a wrong id says so (%q):\n%s", wrong, view(m))
		}
	}
	m, _ = press(t, start(t, b), "j", "j", "D")
	m = typeText(t, m, "slot-02")
	m, _ = press(t, m, "enter")
	if got := b.actions(); len(got) != 1 || got[0] != (call{verb: "park", slot: 2, discard: true}) {
		t.Fatalf("a matching id abandons the slot: %v", got)
	}
	if !strings.Contains(view(m), "abandoned slot-02") {
		t.Fatalf("status:\n%s", view(m))
	}
}

func TestTuiRemoveConfirmsBySlotID(t *testing.T) {
	b := &fakeBackend{listing: pool()}
	m, _ := press(t, start(t, b), "j", "x")
	m = typeText(t, m, "2")
	m, _ = press(t, m, "enter")
	if len(b.actions()) != 0 {
		t.Fatalf("a wrong id removed a slot: %v", b.actions())
	}
	m, _ = press(t, start(t, b), "j", "x")
	m = typeText(t, m, "01")
	m, _ = press(t, m, "enter")
	if got := b.actions(); len(got) != 1 || got[0] != (call{verb: "remove", slot: 1}) {
		t.Fatalf("remove calls: %v", got)
	}
	if !strings.Contains(view(m), "removed slot-01") {
		t.Fatalf("status:\n%s", view(m))
	}
}

func TestTuiMainRowRefusesSlotActions(t *testing.T) {
	b := &fakeBackend{listing: pool()}
	m := start(t, b)
	for _, k := range []string{"p", "D", "x"} {
		var quit bool
		m, quit = press(t, m, k)
		if quit || len(b.actions()) != 0 {
			t.Fatalf("%s on slot 0: quit=%v calls=%v", k, quit, b.actions())
		}
		if !strings.Contains(view(m), "main worktree") {
			t.Fatalf("%s on slot 0 explains why:\n%s", k, view(m))
		}
	}
}

func TestTuiUnavailableVerb(t *testing.T) {
	b := &fakeBackend{listing: pool(), parkErr: ErrUnavailable}
	m, quit := press(t, start(t, b), "j", "p")
	if quit {
		t.Fatal("an unavailable action must not quit")
	}
	if v := view(m); !strings.Contains(v, "park is unavailable") {
		t.Fatalf("unavailable park must say so:\n%s", v)
	}
}

func TestTuiVerbErrorShowsItsNextAction(t *testing.T) {
	e := envelope.New(envelope.CodeSlotNotFree, "slot 2 is attached").WithNextAction("git-slot park 2")
	b := &fakeBackend{listing: pool(), rmErr: e}
	m, _ := press(t, start(t, b), "j", "j", "x")
	m = typeText(t, m, "2")
	m, _ = press(t, m, "enter")
	v := view(m)
	for _, want := range []string{"slot_not_free", "slot 2 is attached", "git-slot park 2"} {
		if !strings.Contains(v, want) {
			t.Fatalf("error status lacks %q:\n%s", want, v)
		}
	}
}

func TestTuiRefreshReloads(t *testing.T) {
	b := &fakeBackend{listing: pool()}
	m := start(t, b)
	b.listing.Items = b.listing.Items[:1]
	m, _ = press(t, m, "r")
	if v := view(m); strings.Contains(v, "slot-04") {
		t.Fatalf("r must reload the listing:\n%s", v)
	}
	if n := len(b.calls); n != 2 || b.calls[1].verb != "list" {
		t.Fatalf("r lists again: %v", b.calls)
	}
}

func TestTuiRendersEverySlotState(t *testing.T) {
	l := pool()
	l.Items = append(l.Items,
		Slot{ID: 5, Slot: "slot-05", State: "attached", Branch: "feat/rb", Head: "9999888877776666", Op: "rebase", Path: "/r/repo.slots/slot-05"},
		Slot{ID: 6, Slot: "slot-06", State: "attached", DetachedByUser: true, Head: "5555444433332222", Path: "/r/repo.slots/slot-06"},
		Slot{ID: 7, Slot: "slot-07", State: "frozen", Path: "/r/repo.slots/slot-07"},
	)
	l.Total, l.Truncated = 9, true
	m := start(t, &fakeBackend{listing: l})
	v := view(m)
	for _, want := range []string{
		"slot-00", "main", "/r/repo",
		"slot-01", "free", "0123456",
		"slot-02", "attached", "feat/login", "a1b2c3d",
		"slot-03", "busy",
		"slot-04", "broken", "fix/x", "dirty",
		"slot-05", "feat/rb", "rebase",
		"slot-06", "detached by user",
		"slot-07", "frozen",
		"7 of 9",
	} {
		if !strings.Contains(v, want) {
			t.Errorf("view lacks %q", want)
		}
	}
	if strings.Contains(v, fullHead) {
		t.Errorf("the list shows a short head, not %s", fullHead)
	}
	// Color is not the only signal: each state also has its own style.
	raw := m.View().Content
	for _, st := range []string{"free", "attached", "busy", "broken"} {
		if !regexp.MustCompile(`\x1b\[[0-9;:]*m` + st).MatchString(raw) {
			t.Errorf("state %s is not colored", st)
		}
	}
	m, _ = press(t, m, "j", "j", "j", "j")
	v = view(m)
	for _, want := range []string{"slot: slot-04", "dirty", "slot marked free has changes", "git -C /r/repo.slots/slot-04 status", "/r/repo.slots/slot-04"} {
		if !strings.Contains(v, want) {
			t.Errorf("detail of the broken slot lacks %q:\n%s", want, v)
		}
	}
	if t.Failed() {
		t.Logf("view:\n%s", v)
	}
}

func TestTuiListErrorIsShownAndRetryable(t *testing.T) {
	b := &erroringBackend{err: envelope.New(envelope.CodePreconditionFailed, "not in a git repository")}
	m := New(b)
	m, _ = drive(t, m, m.Init()())
	if v := view(m); !strings.Contains(v, "not in a git repository") {
		t.Fatalf("a list failure is shown:\n%s", v)
	}
	if _, quit := press(t, m, "q"); !quit {
		t.Fatal("q still quits after a list failure")
	}
}

type erroringBackend struct{ err error }

func (e *erroringBackend) List() (Listing, error)          { return Listing{}, e.err }
func (e *erroringBackend) Assign(string) (Assigned, error) { return Assigned{}, e.err }
func (e *erroringBackend) Park(int, bool) error            { return e.err }
func (e *erroringBackend) Remove(int) error                { return e.err }

// TestTuiBusyHoldsActionsAndQuit: while an action's command is still
// running, no second action starts and q does not quit; ctrl+c does.
func TestTuiBusyHoldsActionsAndQuit(t *testing.T) {
	b := &fakeBackend{listing: pool()}
	m := start(t, b)
	m, _ = press(t, m, "j")
	next, pending := m.Update(key("p"))
	m = next.(Model)
	if pending == nil {
		t.Fatal("p must start a command")
	}
	for _, k := range []string{"p", "x", "D", "a", "r", "enter", "c", "q", "esc"} {
		next, cmd := m.Update(key(k))
		m = next.(Model)
		if cmd != nil {
			if _, quit := cmd().(tea.QuitMsg); quit {
				t.Fatalf("%s quit while an action runs", k)
			}
			t.Fatalf("%s started another command while busy", k)
		}
	}
	if _, ok := m.Chosen(); ok {
		t.Fatal("enter chose a slot while busy")
	}
	if !strings.Contains(view(m), "ctrl+c") {
		t.Fatalf("a held q says how to force it:\n%s", view(m))
	}
	if _, cmd := m.Update(key("ctrl+c")); cmd == nil {
		t.Fatal("ctrl+c must quit even while busy")
	} else if _, quit := cmd().(tea.QuitMsg); !quit {
		t.Fatal("ctrl+c must quit even while busy")
	}
	// The pending command finishes; the model takes keys again.
	m, _ = drive(t, m, pending())
	if got := b.actions(); len(got) != 1 || got[0] != (call{verb: "park", slot: 1}) {
		t.Fatalf("exactly the first park ran: %v", got)
	}
	if _, quit := press(t, m, "q"); !quit {
		t.Fatal("q quits once the action is done")
	}
}

// syncBuffer is a writer the test can read while the program draws.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// waitFor polls until s holds want, so keys go out only after the frame
// that shows the listing has been drawn.
func (s *syncBuffer) waitFor(want string, d time.Duration) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if strings.Contains(s.String(), want) {
			return true
		}
	}
	return false
}

// TestTuiRunOverPipes runs the real Bubble Tea program on a pipe instead of
// a terminal: once the listing is drawn, j then enter chooses slot 1.
func TestTuiRunOverPipes(t *testing.T) {
	r, w := io.Pipe()
	out := &syncBuffer{}
	go func() {
		if !out.waitFor("slot-01", 10*time.Second) {
			_ = w.Close()
			return
		}
		_, _ = w.Write([]byte("j"))
		_, _ = w.Write([]byte("\r"))
	}()
	done := make(chan struct{})
	var (
		c   Choice
		ok  bool
		err error
	)
	go func() {
		c, ok, err = Run(&fakeBackend{listing: pool()}, r, out)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not finish")
	}
	_ = w.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("Run: %v", err)
	}
	if !ok || c.Slot != 1 || c.Path != "/r/repo.slots/slot-01" {
		t.Fatalf("chose %+v %v; drew %q", c, ok, out.String())
	}
}

// TestTuiShowsOnlySubmodulesOffTheirGitlink: the list and the detail name
// a submodule only when ls reports it moved from its gitlink or dirty.
func TestTuiShowsOnlySubmodulesOffTheirGitlink(t *testing.T) {
	l := pool()
	l.Items[1].Submodules = []Submodule{
		{Path: "libs/a", Head: "aaaaaaaaaaaa1111", Gitlink: "bbbbbbbbbbbb2222", Moved: true},
		{Path: "libs/b", Head: "cccccccccccc3333", Gitlink: "cccccccccccc3333", Dirty: true},
	}
	m := start(t, &fakeBackend{listing: l})
	v := view(m)
	for _, want := range []string{"submodule libs/a: at aaaaaaa, not bbbbbbb as the parent records", "submodule libs/b: has changes"} {
		if !strings.Contains(v, want) {
			t.Errorf("list lacks %q:\n%s", want, v)
		}
	}
	m, _ = press(t, m, "j", "j")
	if d := view(m); !strings.Contains(d, "slot: slot-02") || strings.Count(d, "submodule libs/a") != 2 {
		t.Errorf("detail of slot-02 lacks its drifted submodule:\n%s", d)
	}
	if v := view(start(t, &fakeBackend{listing: pool()})); strings.Contains(v, "submodule") {
		t.Errorf("a pool at its gitlinks shows a submodule:\n%s", v)
	}
}

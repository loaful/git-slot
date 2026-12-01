package tui

import (
	"errors"
	"fmt"
	"io"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/sanitize"
)

// Choice is the slot the user picked to cd into.
type Choice struct {
	Slot int
	Path string
}

// mode is what the keyboard drives: the list, or one of the prompts.
type mode int

const (
	modeList mode = iota
	modeAssign
	modeAbandon
	modeRemove
)

// stateMain is the pseudo state of row 0, the main worktree.
const stateMain = "main"

// Model is the Bubble Tea model. Backend calls run as commands, never inside
// Update, so a slow verb (assign may fetch) does not freeze the screen.
type Model struct {
	backend Backend
	// rows is the main worktree, then the listing's slots.
	rows      []Slot
	total     int
	truncated bool
	cursor    int
	mode      mode
	input     string
	// busy: a backend command is running; action keys wait for it.
	busy    bool
	loaded  bool
	status  string
	failed  bool
	chosen  *Choice
	width   int
	listErr error
}

// listedMsg carries a fresh listing, and the outcome of the action that
// preceded it, if any.
type listedMsg struct {
	listing Listing
	err     error
	// status and actErr report the action; selectID moves the cursor to
	// that slot (-1 keeps it where it is).
	status   string
	actErr   error
	selectID int
}

// New builds the model; Init loads the first listing.
func New(b Backend) Model { return Model{backend: b, busy: true} }

func (m Model) Init() tea.Cmd { return m.run(nil) }

// run performs act (nil for none) and then lists the pool again, in one
// command, so the screen always shows the state the action left behind.
func (m Model) run(act func() (status string, selectID int, err error)) tea.Cmd {
	b := m.backend
	return func() tea.Msg {
		msg := listedMsg{selectID: -1}
		if act != nil {
			msg.status, msg.selectID, msg.actErr = act()
		}
		msg.listing, msg.err = b.List()
		return msg
	}
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
	case listedMsg:
		return m.listed(msg), nil
	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
			return m, tea.Quit
		}
		if m.mode != modeList {
			return m.prompted(msg)
		}
		return m.listKey(msg.String())
	}
	return m, nil
}

func (m Model) listed(msg listedMsg) Model {
	m.busy, m.loaded = false, true
	m.listErr = msg.err
	if msg.err == nil {
		keep := m.selectedID()
		if msg.selectID >= 0 {
			keep = msg.selectID
		}
		m.rows = append([]Slot{{ID: 0, Slot: slotID(0), State: stateMain, Path: msg.listing.Main}}, msg.listing.Items...)
		m.total, m.truncated = msg.listing.Total, msg.listing.Truncated
		m.cursor = 0
		for i, r := range m.rows {
			if r.ID == keep {
				m.cursor = i
			}
		}
	}
	switch {
	case msg.actErr != nil:
		m.setError(msg.actErr)
	case msg.status != "":
		m.status, m.failed = msg.status, false
	case msg.err != nil:
		m.setError(msg.err)
	}
	return m
}

func (m *Model) setError(err error) {
	m.failed = true
	var e *envelope.Error
	switch {
	case errors.As(err, &e):
		m.status = fmt.Sprintf("error [%s]: %s", e.Code, e.Message)
		if e.NextAction != "" {
			m.status += "\nnext: " + e.NextAction
		}
	default:
		m.status = "error: " + err.Error()
	}
}

func (m Model) listKey(k string) (tea.Model, tea.Cmd) {
	switch k {
	case "q", "esc":
		// Quitting mid-action would kill a verb halfway (an assign that
		// fetches, a park); ctrl+c stays the way to force it.
		if m.busy && m.loaded {
			m.status, m.failed = "an action is still running; ctrl+c aborts it", true
			return m, nil
		}
		return m, tea.Quit
	case "up", "k":
		if m.cursor > 0 {
			m.cursor--
		}
		return m, nil
	case "down", "j":
		if m.cursor < len(m.rows)-1 {
			m.cursor++
		}
		return m, nil
	}
	if m.busy {
		return m, nil
	}
	sel, ok := m.selected()
	switch k {
	case "r":
		m.busy = true
		return m, m.run(nil)
	case "a":
		m.mode, m.input = modeAssign, ""
		return m, nil
	case "enter", "c":
		if !ok {
			return m, nil
		}
		m.chosen = &Choice{Slot: sel.ID, Path: sel.Path}
		return m, tea.Quit
	case "p", "D", "x":
		if !ok {
			return m, nil
		}
		if sel.ID == 0 {
			m.status, m.failed = "slot 0 is the main worktree: it is never parked or removed; enter cds into it", true
			return m, nil
		}
		if k == "p" {
			return m.park(sel, false)
		}
		m.mode, m.input = modeAbandon, ""
		if k == "x" {
			m.mode = modeRemove
		}
		return m, nil
	}
	return m, nil
}

// prompted edits the prompt's line: every printable key is text, enter
// submits, esc cancels.
func (m Model) prompted(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode, m.input = modeList, ""
		return m, nil
	case "enter":
		return m.submit()
	case "backspace":
		if r := []rune(m.input); len(r) > 0 {
			m.input = string(r[:len(r)-1])
		}
		return m, nil
	}
	if msg.Text != "" {
		m.input += msg.Text
	}
	return m, nil
}

func (m Model) submit() (tea.Model, tea.Cmd) {
	md, text := m.mode, strings.TrimSpace(m.input)
	m.mode, m.input = modeList, ""
	if md == modeAssign {
		if text == "" {
			return m, nil
		}
		b := m.backend
		m.busy = true
		return m, m.run(func() (string, int, error) {
			a, err := b.Assign(text)
			if err != nil {
				return "", -1, err
			}
			verb := "assigned"
			if !a.Changed {
				verb = "already holds"
			}
			return fmt.Sprintf("%s %s %s", slotID(a.Slot), verb, a.Branch), a.Slot, nil
		})
	}
	sel, ok := m.selected()
	if !ok {
		return m, nil
	}
	// The typed id must name the selected slot (3, 03, or slot-03); only
	// then does the backend pass the confirmation on to the verb.
	if n, valid := sanitize.SlotNumber(text); !valid || n != sel.ID {
		m.status, m.failed = fmt.Sprintf("%q does not match %s; nothing was changed", text, sel.Slot), true
		return m, nil
	}
	if md == modeAbandon {
		return m.park(sel, true)
	}
	b := m.backend
	m.busy = true
	return m, m.run(func() (string, int, error) {
		if err := b.Remove(sel.ID); err != nil {
			return "", -1, err
		}
		return "removed " + sel.Slot, -1, nil
	})
}

func (m Model) park(sel Slot, discard bool) (tea.Model, tea.Cmd) {
	b := m.backend
	m.busy = true
	return m, m.run(func() (string, int, error) {
		if err := b.Park(sel.ID, discard); err != nil {
			if errors.Is(err, ErrUnavailable) {
				return "", -1, fmt.Errorf("park is %w", err)
			}
			return "", -1, err
		}
		if discard {
			return "abandoned " + sel.Slot, -1, nil
		}
		return "parked " + sel.Slot, -1, nil
	})
}

func (m Model) selected() (Slot, bool) {
	if m.cursor < 0 || m.cursor >= len(m.rows) {
		return Slot{}, false
	}
	return m.rows[m.cursor], true
}

func (m Model) selectedID() int {
	if s, ok := m.selected(); ok {
		return s.ID
	}
	return -1
}

// Chosen is the slot picked for cd, if the user picked one.
func (m Model) Chosen() (Choice, bool) {
	if m.chosen == nil {
		return Choice{}, false
	}
	return *m.chosen, true
}

func slotID(n int) string { return fmt.Sprintf("slot-%02d", n) }

// Run draws on out, reads keys from in, and returns the slot the user chose.
func Run(b Backend, in io.Reader, out io.Writer) (Choice, bool, error) {
	// The window size is a fallback for output that is not a terminal; a
	// terminal reports its own.
	final, err := tea.NewProgram(New(b), tea.WithInput(in), tea.WithOutput(out), tea.WithWindowSize(80, 24)).Run()
	if err != nil {
		return Choice{}, false, err
	}
	c, ok := final.(Model).Chosen()
	return c, ok, nil
}

package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// stateStyles color each state; the state's name is always printed too, so
// color is never the only signal. An unknown state renders plain.
var stateStyles = map[string]lipgloss.Style{
	"free":     lipgloss.NewStyle().Foreground(lipgloss.Color("2")),
	"attached": lipgloss.NewStyle().Foreground(lipgloss.Color("4")),
	"busy":     lipgloss.NewStyle().Foreground(lipgloss.Color("3")),
	"broken":   lipgloss.NewStyle().Foreground(lipgloss.Color("1")).Bold(true),
	stateMain:  lipgloss.NewStyle().Foreground(lipgloss.Color("6")),
}

var (
	titleStyle  = lipgloss.NewStyle().Bold(true)
	cursorStyle = lipgloss.NewStyle().Reverse(true)
	dimStyle    = lipgloss.NewStyle().Faint(true)
	errStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	driftStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	okStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	detailStyle = lipgloss.NewStyle().Border(lipgloss.NormalBorder(), true, false, false, false).PaddingTop(0)
)

const shortHead = 7

func (m Model) View() tea.View {
	var b strings.Builder
	b.WriteString(titleStyle.Render("git-slot") + "\n\n")
	switch {
	case !m.loaded:
		b.WriteString(dimStyle.Render("loading slots...") + "\n")
	case m.listErr != nil && len(m.rows) == 0:
		b.WriteString(dimStyle.Render("no slots to show") + "\n")
	default:
		for i, r := range m.rows {
			line := listLine(r)
			if i == m.cursor {
				line = cursorStyle.Render(">") + " " + line
			} else {
				line = "  " + line
			}
			b.WriteString(line + "\n")
		}
		if m.truncated {
			fmt.Fprintf(&b, "%s\n", dimStyle.Render(fmt.Sprintf("(showing %d of %d slots)", len(m.rows)-1, m.total)))
		}
		if s, ok := m.selected(); ok {
			b.WriteString("\n" + detailStyle.Render(detail(s)) + "\n")
		}
	}
	b.WriteString("\n")
	if p := m.prompt(); p != "" {
		b.WriteString(p + "\n")
	}
	if m.status != "" {
		st := okStyle
		if m.failed {
			st = errStyle
		}
		b.WriteString(st.Render(m.status) + "\n")
	}
	if m.busy && m.loaded {
		b.WriteString(dimStyle.Render("working...") + "\n")
	}
	b.WriteString(dimStyle.Render(m.help()) + "\n")
	v := tea.NewView(b.String())
	v.AltScreen = true
	return v
}

func (m Model) prompt() string {
	sel, _ := m.selected()
	switch m.mode {
	case modeAssign:
		return "assign branch: " + m.input + "_"
	case modeAbandon:
		return fmt.Sprintf("abandon %s and discard its work? type %d to confirm: %s_", sel.Slot, sel.ID, m.input)
	case modeRemove:
		return fmt.Sprintf("remove %s? type %d to confirm: %s_", sel.Slot, sel.ID, m.input)
	}
	return ""
}

func (m Model) help() string {
	if m.mode != modeList {
		return "enter submit  esc cancel"
	}
	return "j/k move  enter/c cd  a assign  p park  D abandon  x remove  r refresh  q quit"
}

func styledState(state string) string {
	label := fmt.Sprintf("%-9s", state)
	if st, ok := stateStyles[state]; ok {
		return st.Render(label)
	}
	return label
}

func listLine(s Slot) string {
	what := s.Branch
	switch {
	case s.State == stateMain:
		what = s.Path
	case s.DetachedByUser:
		what = "(detached by user)"
	case what == "" && s.State == "free":
		what = dimStyle.Render("-")
	}
	if s.Op != "" {
		what += " [" + s.Op + "]"
	}
	head := s.Head
	if len(head) > shortHead {
		head = head[:shortHead]
	}
	line := fmt.Sprintf("%-8s %s %-7s %s", s.Slot, styledState(s.State), head, what)
	for _, p := range s.Problems {
		line += fmt.Sprintf("\n             %s: %s\n             fix: %s", errStyle.Render(p.Code), p.Message, p.NextAction)
	}
	for _, sm := range s.Submodules {
		line += "\n             " + driftStyle.Render("submodule "+sm.Path) + ": " + driftText(sm)
	}
	return line
}

// driftText says how a submodule differs from the commit its parent
// records, the only baseline the interface compares with.
func driftText(sm Submodule) string {
	var notes []string
	if sm.Moved {
		notes = append(notes, "at "+abbrev(sm.Head)+", not "+abbrev(sm.Gitlink)+" as the parent records")
	}
	if sm.Dirty {
		notes = append(notes, "has changes")
	}
	return strings.Join(notes, "; ")
}

func abbrev(sha string) string {
	if len(sha) > shortHead {
		return sha[:shortHead]
	}
	return sha
}

func detail(s Slot) string {
	var b strings.Builder
	fmt.Fprintf(&b, "slot: %s\nstate: %s\n", s.Slot, styledState(s.State))
	if s.Branch != "" {
		fmt.Fprintf(&b, "branch: %s\n", s.Branch)
	}
	if s.DetachedByUser {
		b.WriteString("branch: (detached by user; the slot is still theirs)\n")
	}
	if s.Op != "" {
		fmt.Fprintf(&b, "operation: %s in progress\n", s.Op)
	}
	if s.Head != "" {
		fmt.Fprintf(&b, "head: %s\n", s.Head)
	}
	fmt.Fprintf(&b, "path: %s\n", s.Path)
	for _, sm := range s.Submodules {
		fmt.Fprintf(&b, "%s: %s\n", driftStyle.Render("submodule "+sm.Path), driftText(sm))
	}
	for _, p := range s.Problems {
		member := ""
		if p.Member != "" && p.Member != "." {
			member = " (" + p.Member + ")"
		}
		fmt.Fprintf(&b, "%s%s: %s\n  fix: %s\n", errStyle.Render(p.Code), member, p.Message, p.NextAction)
	}
	return strings.TrimRight(b.String(), "\n")
}

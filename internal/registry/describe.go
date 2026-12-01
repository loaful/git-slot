package registry

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/sanitize"
)

func resolveDir(cwd, dir string) (string, error) {
	d := dir
	if d == "" {
		d = cwd
	}
	if !filepath.IsAbs(d) {
		if cwd == "" {
			return "", envelope.New(envelope.CodePreconditionFailed, "the working directory is unknown, so -C %q cannot be resolved", dir)
		}
		d = filepath.Join(cwd, d)
	}
	d = filepath.Clean(d)
	fi, err := os.Stat(d)
	if err != nil || !fi.IsDir() {
		return "", envelope.New(envelope.CodeNotFound, "directory %s does not exist", d).WithDetails(map[string]any{"dir": d})
	}
	return d, nil
}

// Signature renders "skill install [--dry-run]".
func (v *Verb) Signature() string {
	parts := append([]string(nil), v.Path...)
	for _, a := range v.Args {
		if a.Required {
			parts = append(parts, "<"+a.Name+">")
		} else {
			parts = append(parts, "["+a.Name+"]")
		}
	}
	for _, f := range v.Flags {
		s := f.primary()
		if f.Kind != FlagBool {
			s += " <" + valueName(f) + ">"
		}
		parts = append(parts, "["+s+"]")
	}
	return strings.Join(parts, " ")
}

func valueName(f Flag) string {
	switch f.Kind {
	case FlagString:
		return string(f.Input)
	case FlagDuration:
		return "duration"
	case FlagInt:
		return "n"
	}
	return ""
}

func flagLine(f Flag) string {
	s := strings.Join(f.Spellings(), ", ")
	if f.Kind != FlagBool {
		s += " <" + valueName(f) + ">"
	}
	help := f.Help
	if f.Default != "" {
		help += " (default " + f.Default + ")"
	}
	return fmt.Sprintf("  %-22s %s\n", s, help)
}

// HelpRoot is `git-slot --help`.
func (r *Registry) HelpRoot() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s keeps a pool of warm git worktrees (slots) and hands one to each branch.\n\n", Program)
	fmt.Fprintf(&b, "Usage: %s [global flags] <command> [args]\n\nCommands:\n", Program)
	done := map[string]bool{}
	for _, v := range r.Verbs {
		if len(v.Path) == 1 {
			fmt.Fprintf(&b, "  %-22s %s\n", v.Path[0], v.Summary)
			continue
		}
		g := v.Path[0]
		if done[g] {
			continue
		}
		done[g] = true
		fmt.Fprintf(&b, "  %-22s %s\n", g+" "+strings.Join(r.groupNames(g), "|"), r.group(g).Summary)
	}
	b.WriteString("\nGlobal flags:\n")
	for _, f := range GlobalFlags {
		b.WriteString(flagLine(f))
	}
	fmt.Fprintf(&b, "\nOff a terminal (or with --json) every command prints one JSON envelope on stdout.\n")
	fmt.Fprintf(&b, "Machine-readable commands: %s schema; exit codes: %s schema errors.\n", Program, Program)
	fmt.Fprintf(&b, "Help for one command: %s <command> --help\n", Program)
	return b.String()
}

// HelpGroup is `git-slot <group> --help`.
func (r *Registry) HelpGroup(name string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s: %s\n\nCommands:\n", Program, name, r.group(name).Summary)
	for _, v := range r.GroupVerbs(name) {
		def := ""
		if v.GroupDefault {
			def = " (default)"
		}
		fmt.Fprintf(&b, "  %-22s %s%s\n", v.Path[1], v.Summary, def)
	}
	fmt.Fprintf(&b, "\nHelp for one command: %s %s <command> --help\n", Program, name)
	return b.String()
}

// HelpVerb is `git-slot <verb> --help`: usage, args with their kinds,
// flags, guardrails, and examples.
func (v *Verb) HelpVerb() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n\n%s\n", Program, v.Signature(), v.Summary)
	if len(v.Args) > 0 {
		b.WriteString("\nArguments:\n")
		for _, a := range v.Args {
			fmt.Fprintf(&b, "  %-22s %s (%s: %s)\n", "<"+a.Name+">", a.Help, a.Kind, a.Kind.Describe())
		}
	}
	if len(v.Flags) > 0 {
		b.WriteString("\nFlags:\n")
		for _, f := range v.Flags {
			b.WriteString(flagLine(f))
		}
	}
	if c := v.Confirm; c != nil {
		target := "the value it acts on"
		switch {
		case c.Resolved != "":
			target = c.Resolved
		case c.Target != "":
			target = "<" + c.Target + ">"
		}
		when := ""
		if c.When != "" {
			when = " with --" + c.When
		}
		fmt.Fprintf(&b, "\nConfirmation: %s needs --%s repeating %s; -y/--yes does not count.\n", strings.TrimSpace(strings.Join(v.Path, " ")+when), c.Flag, target)
	}
	if len(v.Guardrails) > 0 {
		b.WriteString("\nGuardrails:\n")
		for _, g := range v.Guardrails {
			fmt.Fprintf(&b, "  - %s\n", g)
		}
	}
	if len(v.Examples) > 0 {
		b.WriteString("\nExamples:\n")
		for _, e := range v.Examples {
			fmt.Fprintf(&b, "  %s\n", e)
		}
	}
	return b.String()
}

// ArgSchema and FlagSchema are the machine forms of Arg and Flag.
type ArgSchema struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Required bool   `json:"required"`
	Help     string `json:"help"`
}

type FlagSchema struct {
	Name      string   `json:"name"`
	Spellings []string `json:"spellings"`
	Kind      FlagKind `json:"kind"`
	Input     string   `json:"input,omitempty"`
	Default   string   `json:"default,omitempty"`
	Min       *int     `json:"min,omitempty"`
	Max       *int     `json:"max,omitempty"`
	Help      string   `json:"help"`
}

func flagSchema(f Flag) FlagSchema {
	s := FlagSchema{Name: f.Name, Spellings: f.Spellings(), Kind: f.Kind, Input: string(f.Input), Default: f.Default, Help: f.Help}
	if f.Kind == FlagInt {
		lo, hi := f.Min, f.Max
		s.Min = &lo
		if hi != 0 {
			s.Max = &hi
		}
	}
	return s
}

// VerbSchema is the machine description of one verb.
type VerbSchema struct {
	ID             string       `json:"id"`
	Command        string       `json:"command"`
	Usage          string       `json:"usage"`
	Summary        string       `json:"summary"`
	Mutating       bool         `json:"mutating"`
	Idempotent     bool         `json:"idempotent"`
	SupportsDryRun bool         `json:"supports_dry_run"`
	Output         Output       `json:"output"`
	Interactive    bool         `json:"interactive"`
	Confirm        *Confirm     `json:"confirm,omitempty"`
	Args           []ArgSchema  `json:"args"`
	Flags          []FlagSchema `json:"flags"`
	Guardrails     []string     `json:"guardrails"`
	Examples       []string     `json:"examples"`
}

func (v *Verb) schema() VerbSchema {
	out := v.Output
	if out == "" {
		out = OutputEnvelope
	}
	s := VerbSchema{
		ID: v.ID(), Command: v.Command(), Usage: Program + " " + v.Signature(), Summary: v.Summary,
		Mutating: v.Mutating, Idempotent: v.Idempotent || !v.Mutating, SupportsDryRun: v.SupportsDryRun(),
		Output: out, Interactive: v.Interactive, Confirm: v.Confirm,
		Args: []ArgSchema{}, Flags: []FlagSchema{}, Guardrails: nonNil(v.Guardrails), Examples: nonNil(v.Examples),
	}
	for _, a := range v.Args {
		s.Args = append(s.Args, ArgSchema{Name: a.Name, Kind: string(a.Kind), Required: a.Required, Help: a.Help})
	}
	for _, f := range v.Flags {
		s.Flags = append(s.Flags, flagSchema(f))
	}
	return s
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Schema is `git-slot schema`: every verb, the global flags, the input
// kinds, and how results and errors are printed.
type Schema struct {
	Name            string            `json:"name"`
	Version         string            `json:"version"`
	EnvelopeVersion int               `json:"envelope_version"`
	ErrorMode       string            `json:"error_mode"`
	GlobalFlags     []FlagSchema      `json:"global_flags"`
	InputKinds      map[string]string `json:"input_kinds"`
	Commands        []VerbSchema      `json:"commands"`
}

// ErrorsSchema is `git-slot schema errors`.
type ErrorsSchema struct {
	ExitCodes []envelope.ExitClass `json:"exit_codes"`
	Codes     []envelope.CodeInfo  `json:"codes"`
}

// SchemaAll describes the whole registry.
func (r *Registry) SchemaAll(version string) Schema {
	s := Schema{
		Name: Program, Version: version, EnvelopeVersion: envelope.Version,
		ErrorMode:   "stdout_envelope: every result, failures included, is one JSON envelope on stdout; stderr stays empty. Exception: a verb whose output is \"text\" (meant for eval) prints its text on stdout and, on failure, human diagnostics on stderr with stdout empty, unless --json",
		GlobalFlags: []FlagSchema{}, InputKinds: map[string]string{}, Commands: []VerbSchema{},
	}
	for _, f := range GlobalFlags {
		s.GlobalFlags = append(s.GlobalFlags, flagSchema(f))
	}
	for _, k := range sanitize.Kinds() {
		s.InputKinds[string(k)] = k.Describe()
	}
	for _, v := range r.Verbs {
		s.Commands = append(s.Commands, v.schema())
	}
	return s
}

// SchemaErrors is the exit-code and error-code table.
func SchemaErrors() ErrorsSchema {
	return ErrorsSchema{ExitCodes: envelope.ExitClasses(), Codes: envelope.Codes()}
}

// SchemaOf describes one target: "errors", a verb id ("skill.install"), a
// verb's words joined by "." or a group name (its verbs).
func (r *Registry) SchemaOf(target string) (any, error) {
	if target == "errors" {
		return SchemaErrors(), nil
	}
	if v := r.Find(strings.Split(target, ".")...); v != nil {
		return v.schema(), nil
	}
	if r.group(target) != nil {
		var out []VerbSchema
		for _, v := range r.GroupVerbs(target) {
			out = append(out, v.schema())
		}
		return map[string]any{"commands": out}, nil
	}
	var ids []string
	for _, v := range r.Verbs {
		ids = append(ids, v.ID())
	}
	return nil, Usage([]string{"schema"}, "no command %q to describe; targets: errors, %s", target, strings.Join(ids, ", "))
}

// SkillSection is one generated block of SKILL.md.
type SkillSection struct {
	Name string
	Body string
}

// SkillSections renders the parts of SKILL.md that must match the binary:
// commands, global flags, and exit codes.
func (r *Registry) SkillSections() []SkillSection {
	var cmds strings.Builder
	for _, v := range r.Verbs {
		var tags []string
		if v.Mutating {
			tags = append(tags, "mutating")
		} else {
			tags = append(tags, "read-only")
		}
		if v.SupportsDryRun() {
			tags = append(tags, "--dry-run")
		}
		if v.Confirm != nil {
			tags = append(tags, "needs --"+v.Confirm.Flag)
		}
		fmt.Fprintf(&cmds, "- `%s %s` — %s (%s)\n", Program, v.Signature(), v.Summary, strings.Join(tags, ", "))
		for _, a := range v.Args {
			fmt.Fprintf(&cmds, "  - `<%s>` (%s): %s\n", a.Name, a.Kind, a.Help)
		}
		for _, f := range v.Flags {
			fmt.Fprintf(&cmds, "  - `%s`: %s\n", strings.Join(f.Spellings(), "`, `"), f.Help)
		}
	}
	var globals strings.Builder
	for _, f := range GlobalFlags {
		name := strings.Join(f.Spellings(), "`, `")
		if f.Kind != FlagBool {
			name += " <" + valueName(f) + ">"
		}
		fmt.Fprintf(&globals, "- `%s`: %s\n", name, f.Help)
	}
	var exits strings.Builder
	exits.WriteString("| exit | class | meaning |\n|---|---|---|\n")
	for _, c := range envelope.ExitClasses() {
		fmt.Fprintf(&exits, "| %d | %s | %s |\n", c.Exit, c.Name, c.Meaning)
	}
	exits.WriteString("\n| code | exit | retryable | meaning |\n|---|---|---|---|\n")
	for _, c := range envelope.Codes() {
		fmt.Fprintf(&exits, "| `%s` | %d | %t | %s |\n", c.Code, c.Exit, c.Retryable, c.Description)
	}
	return []SkillSection{
		{Name: "commands", Body: cmds.String()},
		{Name: "global-flags", Body: globals.String()},
		{Name: "exit-codes", Body: exits.String()},
	}
}

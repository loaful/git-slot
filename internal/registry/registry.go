// Package registry is the single declaration of every git-slot command.
// Parsing, input validation, the confirmation and terminal gates, the help
// tiers, `git-slot schema`, and the generated sections of SKILL.md are all
// derived from it, so they cannot drift apart. A later verb is one more
// table entry.
package registry

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/git-slot/internal/config"
	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/sanitize"
)

// Program is the binary's name in help, schema, and next_action commands.
const Program = "git-slot"

// FlagKind is the value type of a flag.
type FlagKind string

const (
	FlagBool     FlagKind = "bool"
	FlagString   FlagKind = "string"
	FlagDuration FlagKind = "duration"
	FlagInt      FlagKind = "int"
)

// Flag declares one option. A one-letter Name is spelled -N, a longer one
// --name; Short adds a one-letter alias.
type Flag struct {
	Name  string   `json:"name"`
	Short string   `json:"short,omitempty"`
	Kind  FlagKind `json:"kind"`
	// Input validates a FlagString value.
	Input   sanitize.Kind `json:"input,omitempty"`
	Default string        `json:"default,omitempty"`
	// Min and Max bound a FlagInt (Max 0: no upper bound).
	Min  int    `json:"min,omitempty"`
	Max  int    `json:"max,omitempty"`
	Help string `json:"help"`
}

// Spellings are the command-line forms of the flag.
func (f Flag) Spellings() []string {
	out := []string{"--" + f.Name}
	if len(f.Name) == 1 {
		out = []string{"-" + f.Name}
	}
	if f.Short != "" {
		out = append([]string{"-" + f.Short}, out...)
	}
	return out
}

func (f Flag) primary() string { s := f.Spellings(); return s[len(s)-1] }

// Arg declares one positional argument; its Kind validates the value.
type Arg struct {
	Name     string        `json:"name"`
	Kind     sanitize.Kind `json:"kind"`
	Required bool          `json:"required"`
	Help     string        `json:"help"`
}

// Confirm gates a catastrophic verb (R6): it runs only when Flag carries
// the target's name. -y/--yes never counts.
type Confirm struct {
	// Flag is the string flag that carries the confirmation.
	Flag string `json:"flag"`
	// Target is the arg whose value the confirmation must repeat; "" means
	// the flag's value is itself the thing confirmed (a digest).
	Target string `json:"target,omitempty"`
	// When is a bool flag that turns the gate on (park --discard); "" means
	// always.
	When string `json:"when,omitempty"`
	// Resolved, when set, moves the check into the verb's handler: the
	// confirmation repeats what Target resolves to (the slot that holds a
	// branch), which only the handler knows. It says what that is, for
	// help and schema. The handler calls Verb.Confirmation.
	Resolved string `json:"resolved,omitempty"`
}

// Output selects how a successful verb prints off a terminal.
type Output string

const (
	// OutputEnvelope prints one JSON envelope off a TTY (the default).
	OutputEnvelope Output = "envelope"
	// OutputText prints the verb's text even off a TTY, unless --json: for
	// output meant for eval (shell-init).
	OutputText Output = "text"
)

// Verb is one command.
type Verb struct {
	// Path is the command words: {"version"} or {"skill", "install"}.
	Path       []string
	Summary    string
	Mutating   bool
	Idempotent bool
	Args       []Arg
	Flags      []Flag
	Confirm    *Confirm
	Output     Output
	// Interactive verbs draw on the terminal; they are refused off a TTY,
	// under --no-input, and with --json.
	Interactive bool
	// Bare runs this verb for a bare `git-slot` at an interactive terminal.
	Bare bool
	// GroupDefault runs this verb when only its group's name is given.
	GroupDefault bool
	Guardrails   []string
	Examples     []string
	Run          func(env *Env, in Input) (Result, error)
	Text         envelope.Renderer
	// CdTarget names the directory a successful run leads to, or "". The
	// dispatcher hands it to the `slot` shell function (shell-init) through
	// $GIT_SLOT_CD_FILE, unless the verb declares and gets --no-cd.
	CdTarget func(data any) string
}

// ID is the dotted command id ("skill.install").
func (v *Verb) ID() string { return strings.Join(v.Path, ".") }

// Command is the command as typed ("git-slot skill install").
func (v *Verb) Command() string { return Program + " " + strings.Join(v.Path, " ") }

func (v *Verb) flag(name string) *Flag {
	for i := range v.Flags {
		if v.Flags[i].Name == name {
			return &v.Flags[i]
		}
	}
	return nil
}

// SupportsDryRun says the verb declares --dry-run.
func (v *Verb) SupportsDryRun() bool { return v.flag("dry-run") != nil }

// Group names the first word shared by several verbs.
type Group struct {
	Name    string
	Summary string
}

// Registry holds every group and verb in display order.
type Registry struct {
	Groups []Group
	Verbs  []*Verb
}

// Result is what a verb returns on success. With an error, Data is a
// partial result (the target was reached, an attachment failed).
type Result struct {
	Data     any
	Warnings []string
	// Incomplete marks data known to be partial (meta.complete=false).
	Incomplete bool
	// LogPath is the hook output log (meta.log_path); a verb sets it, with
	// or without an error, whenever it ran a hook.
	LogPath string
}

// Env is what a verb may touch outside its input. Every resolution is lazy,
// so verbs that need no repository, config, or home (schema, version) work
// with none.
type Env struct {
	Getenv func(string) string
	// Home is $HOME; it may be "".
	Home string
	// Cwd is the process's working directory.
	Cwd string
	// Dir is -C as given; "" means Cwd.
	Dir string
	Now func() time.Time
	// TTY says stdout is a terminal.
	TTY      bool
	NoInput  bool
	Registry *Registry
	// OpenTerminal opens the controlling terminal for an interactive verb;
	// nil means there is none.
	OpenTerminal func() (io.ReadWriteCloser, error)
	// Ctx is the invocation context; nil means context.Background().
	Ctx context.Context
}

// Context returns e.Ctx when set, else context.Background().
func (e *Env) Context() context.Context {
	if e != nil && e.Ctx != nil {
		return e.Ctx
	}
	return context.Background()
}

// WorkDir resolves -C against Cwd and requires an existing directory.
func (e *Env) WorkDir() (string, error) {
	return resolveDir(e.Cwd, e.Dir)
}

// StateDir is $GIT_SLOT_STATE_DIR or ~/.git-slot.
func (e *Env) StateDir() (string, error) { return config.StateDir(e.Getenv, e.Home) }

// Globals are the flags every command accepts, anywhere before "--".
type Globals struct {
	Dir     string
	JSON    bool
	Pretty  bool
	NoInput bool
	Help    bool
	// Yes is -y/--yes: accepted and ignored; it never satisfies --confirm.
	Yes bool
}

// GlobalFlags declares the global flags for parsing, help, and schema.
var GlobalFlags = []Flag{
	{Name: "C", Kind: FlagString, Input: sanitize.Path, Help: "run as if git-slot started in this directory (like git -C)"},
	{Name: "json", Kind: FlagBool, Help: "print one JSON envelope on stdout even at a terminal"},
	{Name: "pretty", Kind: FlagBool, Help: "print human text: data on stdout, diagnostics on stderr, even off a terminal"},
	{Name: "no-input", Kind: FlagBool, Help: "never prompt or open the terminal UI; fail with exit 2 instead"},
	{Name: "help", Short: "h", Kind: FlagBool, Help: "show help for the command"},
	{Name: "yes", Short: "y", Kind: FlagBool, Help: "accepted and ignored; it never confirms a destructive action (use --confirm)"},
}

// Input is a parsed, validated invocation of one verb.
type Input struct {
	given     map[string]bool
	args      map[string]string
	strs      map[string]string
	bools     map[string]bool
	durations map[string]time.Duration
	ints      map[string]int
}

// Arg returns a positional argument, or "".
func (in Input) Arg(name string) string { return in.args[name] }

// Str returns a string flag, or its default.
func (in Input) Str(name string) string { return in.strs[name] }

// Bool reports whether a bool flag was given.
func (in Input) Bool(name string) bool { return in.bools[name] }

// Duration returns a duration flag, or its default.
func (in Input) Duration(name string) time.Duration { return in.durations[name] }

// Int returns an int flag, or its default.
func (in Input) Int(name string) int { return in.ints[name] }

// Invocation is a parsed command line. Verb is nil when no command was
// named; Help asks for the help of Verb, Group, or the root.
type Invocation struct {
	Verb    *Verb
	Group   string
	Input   Input
	Globals Globals
}

// Validate checks the declarations once; a failure is a bug in the table.
func (r *Registry) Validate() error {
	ids := map[string]bool{}
	groups := map[string]bool{}
	for _, g := range r.Groups {
		groups[g.Name] = true
	}
	defaults := map[string]int{}
	bare := 0
	globals := map[string]bool{}
	for _, f := range GlobalFlags {
		for _, s := range f.Spellings() {
			globals[s] = true
		}
	}
	for _, v := range r.Verbs {
		id := v.ID()
		switch {
		case len(v.Path) == 0 || len(v.Path) > 2:
			return fmt.Errorf("verb %q: path must have 1 or 2 words", id)
		case ids[id]:
			return fmt.Errorf("duplicate verb %q", id)
		case v.Run == nil:
			return fmt.Errorf("%s: no Run", id)
		case len(v.Path) == 2 && !groups[v.Path[0]]:
			return fmt.Errorf("%s: group %q is not declared", id, v.Path[0])
		case len(v.Path) == 1 && groups[v.Path[0]]:
			return fmt.Errorf("%s: a verb cannot share its group's name", id)
		case v.GroupDefault && len(v.Path) != 2:
			return fmt.Errorf("%s: only a grouped verb can be its group's default", id)
		case v.Path[0] == "errors":
			return fmt.Errorf("%s: \"errors\" is reserved for `schema errors`", id)
		case v.Output != "" && v.Output != OutputEnvelope && v.Output != OutputText:
			return fmt.Errorf("%s: unknown output %q", id, v.Output)
		}
		for _, w := range v.Path {
			if sanitize.Check(sanitize.Name, w) != "" {
				return fmt.Errorf("%s: path word %q is not a command name", id, w)
			}
		}
		ids[id] = true
		if v.GroupDefault {
			defaults[v.Path[0]]++
		}
		if v.Bare {
			bare++
			if !v.Interactive {
				return fmt.Errorf("%s: a bare verb must be interactive", id)
			}
		}
		optional := false
		for _, a := range v.Args {
			if sanitize.Kind(a.Kind).Describe() == "" {
				return fmt.Errorf("%s <%s>: undeclared input kind %q", id, a.Name, a.Kind)
			}
			if a.Required && optional {
				return fmt.Errorf("%s <%s>: a required arg cannot follow an optional one", id, a.Name)
			}
			optional = optional || !a.Required
		}
		for _, f := range v.Flags {
			if err := f.validate(); err != nil {
				return fmt.Errorf("%s: %v", id, err)
			}
			for _, s := range f.Spellings() {
				if globals[s] {
					return fmt.Errorf("%s: flag %s shadows a global flag", id, s)
				}
			}
		}
		if f := v.flag("dry-run"); f != nil && f.Kind != FlagBool {
			return fmt.Errorf("%s: --dry-run must be a bool flag", id)
		}
		if c := v.Confirm; c != nil {
			if f := v.flag(c.Flag); f == nil || f.Kind != FlagString {
				return fmt.Errorf("%s: confirm flag --%s must be a declared string flag", id, c.Flag)
			}
			if c.When != "" {
				if f := v.flag(c.When); f == nil || f.Kind != FlagBool {
					return fmt.Errorf("%s: confirm.when --%s must be a declared bool flag", id, c.When)
				}
			}
			if c.Target != "" && v.arg(c.Target) == nil {
				return fmt.Errorf("%s: confirm target <%s> is not a declared arg", id, c.Target)
			}
			if c.Resolved != "" && c.Target == "" {
				return fmt.Errorf("%s: a handler-resolved confirmation needs a target arg", id)
			}
		}
	}
	for g, n := range defaults {
		if n > 1 {
			return fmt.Errorf("group %s has %d default verbs", g, n)
		}
	}
	if bare > 1 {
		return fmt.Errorf("%d verbs are marked Bare", bare)
	}
	return nil
}

func (f Flag) validate() error {
	switch f.Kind {
	case FlagBool:
		if f.Default != "" {
			return fmt.Errorf("--%s: a bool flag has no default", f.Name)
		}
	case FlagString:
		if f.Input.Describe() == "" {
			return fmt.Errorf("--%s: a string flag needs an input kind", f.Name)
		}
		if f.Default != "" && sanitize.Check(f.Input, f.Default) != "" {
			return fmt.Errorf("--%s: default %q fails its input kind", f.Name, f.Default)
		}
	case FlagDuration:
		if f.Default != "" {
			if _, err := parseDuration(f.Default); err != nil {
				return fmt.Errorf("--%s: default %v", f.Name, err)
			}
		}
	case FlagInt:
		if f.Default == "" {
			return fmt.Errorf("--%s: an int flag needs a default", f.Name)
		}
		if _, err := f.parseInt(f.Default); err != nil {
			return fmt.Errorf("--%s: default %v", f.Name, err)
		}
	default:
		return fmt.Errorf("--%s: unknown kind %q", f.Name, f.Kind)
	}
	if len(f.Short) > 1 || len(f.Name) < 1 {
		return fmt.Errorf("--%s: bad name or short alias", f.Name)
	}
	return nil
}

func parseDuration(s string) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%q is not a duration such as 500ms, 10s, or 2m", s)
	}
	return d, nil
}

func (f Flag) parseInt(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < f.Min || (f.Max != 0 && n > f.Max) {
		if f.Max != 0 {
			return 0, fmt.Errorf("must be an integer from %d to %d, got %q", f.Min, f.Max, s)
		}
		return 0, fmt.Errorf("must be an integer of at least %d, got %q", f.Min, s)
	}
	return n, nil
}

func (v *Verb) arg(name string) *Arg {
	for i := range v.Args {
		if v.Args[i].Name == name {
			return &v.Args[i]
		}
	}
	return nil
}

// listWords are the two words for a command that lists; each stands in for
// the other where it names nothing itself.
var listWords = map[string]string{"list": "ls", "ls": "list"}

// Find returns the verb with this path, or nil. It is the one lookup of a
// command, so `list` and `ls` name the same verb everywhere: a verb declared
// with one answers to the other, unless that word names a verb or group of
// its own. Help, schema, and the envelope show the declared word.
func (r *Registry) Find(path ...string) *Verb {
	if v := r.exact(path); v != nil || len(path) == 0 {
		return v
	}
	last := len(path) - 1
	other, ok := listWords[path[last]]
	if !ok || (last == 0 && r.group(path[0]) != nil) {
		return nil
	}
	return r.exact(append(append([]string(nil), path[:last]...), other))
}

func (r *Registry) exact(path []string) *Verb {
	id := strings.Join(path, ".")
	for _, v := range r.Verbs {
		if v.ID() == id {
			return v
		}
	}
	return nil
}

func (r *Registry) group(name string) *Group {
	for i := range r.Groups {
		if r.Groups[i].Name == name {
			return &r.Groups[i]
		}
	}
	return nil
}

func (r *Registry) groupDefault(name string) *Verb {
	for _, v := range r.Verbs {
		if v.GroupDefault && v.Path[0] == name {
			return v
		}
	}
	return nil
}

// GroupVerbs lists a group's verbs in declaration order.
func (r *Registry) GroupVerbs(name string) []*Verb {
	var out []*Verb
	for _, v := range r.Verbs {
		if len(v.Path) == 2 && v.Path[0] == name {
			out = append(out, v)
		}
	}
	return out
}

// IsCommandPrefix reports whether words name a verb or begin one's path.
func (r *Registry) IsCommandPrefix(words ...string) bool {
	if len(words) == 0 {
		return false
	}
	if r.Find(words...) != nil {
		return true
	}
	for _, v := range r.Verbs {
		if len(words) <= len(v.Path) && strings.Join(v.Path[:len(words)], ".") == strings.Join(words, ".") {
			return true
		}
	}
	return false
}

// BareVerb is the verb a bare interactive `git-slot` runs, or nil.
func (r *Registry) BareVerb() *Verb {
	for _, v := range r.Verbs {
		if v.Bare {
			return v
		}
	}
	return nil
}

// Usage builds a usage error whose next_action is the help that fixes it.
func Usage(helpPath []string, format string, a ...any) *envelope.Error {
	cmd := strings.TrimSpace(Program+" "+strings.Join(helpPath, " ")) + " --help"
	return envelope.New(envelope.CodeUsage, format, a...).WithHint("run `" + cmd + "`").WithNextAction(cmd)
}

func invalidInput(helpPath []string, what string, kind sanitize.Kind, why string) *envelope.Error {
	e := envelope.New(envelope.CodeInvalidInput, "%s %s; expected %s", what, why, kind.Describe()).
		WithDetails(map[string]any{"field": what, "kind": string(kind), "reason": why})
	cmd := strings.TrimSpace(Program+" "+strings.Join(helpPath, " ")) + " --help"
	return e.WithHint("run `" + cmd + "`").WithNextAction(cmd)
}

// Parse turns the command line into an invocation. Globals are read
// anywhere before "--"; on error, the returned Globals still say how to
// print it.
func (r *Registry) Parse(words []string) (Invocation, error) {
	var inv Invocation
	rest, err := splitGlobals(words, &inv.Globals)
	if err != nil {
		return inv, err
	}
	if len(rest) == 0 {
		return inv, nil
	}
	w0 := rest[0]
	if strings.HasPrefix(w0, "-") {
		return inv, Usage(nil, "unknown flag %q before the command (only global flags go there)", w0)
	}
	switch {
	case r.Find(w0) != nil:
		inv.Verb, rest = r.Find(w0), rest[1:]
	case r.group(w0) != nil:
		inv.Group = w0
		if len(rest) > 1 && r.Find(w0, rest[1]) != nil {
			inv.Verb, rest = r.Find(w0, rest[1]), rest[2:]
		} else if d := r.groupDefault(w0); d != nil && !inv.Globals.Help {
			inv.Verb, rest = d, rest[1:]
		} else if inv.Globals.Help {
			return inv, nil
		} else if len(rest) > 1 {
			return inv, Usage([]string{w0}, "unknown command %q for %s %s", rest[1], Program, w0)
		} else {
			return inv, Usage([]string{w0}, "%s %s needs a command: %s", Program, w0, strings.Join(r.groupNames(w0), ", "))
		}
	default:
		return inv, Usage(nil, "unknown command %q; commands: %s", w0, strings.Join(r.topNames(), ", "))
	}
	if inv.Globals.Help {
		return inv, nil
	}
	inv.Input, err = inv.Verb.parse(rest)
	return inv, err
}

func (r *Registry) topNames() []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range r.Verbs {
		if !seen[v.Path[0]] {
			seen[v.Path[0]] = true
			out = append(out, v.Path[0])
		}
	}
	return out
}

func (r *Registry) groupNames(g string) []string {
	var out []string
	for _, v := range r.GroupVerbs(g) {
		out = append(out, v.Path[1])
	}
	return out
}

func globalFor(w string) (*Flag, string, bool) {
	name, val, hasVal := strings.Cut(w, "=")
	for i := range GlobalFlags {
		for _, s := range GlobalFlags[i].Spellings() {
			if s == name {
				return &GlobalFlags[i], val, hasVal
			}
		}
	}
	return nil, "", false
}

func splitGlobals(words []string, g *Globals) ([]string, error) {
	// --json and --pretty decide how every error prints, so read them
	// before anything else can fail.
	for _, w := range words {
		if w == "--" {
			break
		}
		g.JSON = g.JSON || w == "--json"
		g.Pretty = g.Pretty || w == "--pretty"
	}
	var rest []string
	for i := 0; i < len(words); i++ {
		w := words[i]
		if w == "--" {
			return append(rest, words[i:]...), nil
		}
		f, val, hasVal := globalFor(w)
		if f == nil {
			rest = append(rest, w)
			continue
		}
		if f.Kind == FlagBool {
			if hasVal {
				return nil, Usage(nil, "%s takes no value", f.primary())
			}
			switch f.Name {
			case "json":
				g.JSON = true
			case "pretty":
				g.Pretty = true
			case "no-input":
				g.NoInput = true
			case "help":
				g.Help = true
			case "yes":
				g.Yes = true
			}
			continue
		}
		if !hasVal {
			if i+1 >= len(words) {
				return nil, Usage(nil, "%s needs a value", f.primary())
			}
			i++
			val = words[i]
		}
		if why := sanitize.Check(f.Input, val); why != "" {
			return nil, invalidInput(nil, f.primary(), f.Input, why)
		}
		g.Dir = val
	}
	if g.JSON && g.Pretty {
		return nil, Usage(nil, "--json and --pretty are exclusive")
	}
	return rest, nil
}

func (v *Verb) parse(words []string) (Input, error) {
	in := Input{given: map[string]bool{}, args: map[string]string{}, strs: map[string]string{}, bools: map[string]bool{}, durations: map[string]time.Duration{}, ints: map[string]int{}}
	seen := map[string]bool{}
	var pos []string
	for i := 0; i < len(words); i++ {
		w := words[i]
		if w == "--" {
			pos = append(pos, words[i+1:]...)
			break
		}
		if !strings.HasPrefix(w, "-") || w == "-" {
			pos = append(pos, w)
			continue
		}
		name, val, hasVal := strings.Cut(w, "=")
		var f *Flag
		for j := range v.Flags {
			for _, s := range v.Flags[j].Spellings() {
				if s == name {
					f = &v.Flags[j]
				}
			}
		}
		if f == nil {
			return in, Usage(v.Path, "unknown flag %q for %s", name, v.Command())
		}
		if seen[f.Name] {
			return in, Usage(v.Path, "%s given twice", f.primary())
		}
		seen[f.Name] = true
		in.given[f.Name] = true
		if f.Kind == FlagBool {
			if hasVal {
				return in, Usage(v.Path, "%s takes no value", f.primary())
			}
			in.bools[f.Name] = true
			continue
		}
		if !hasVal {
			if i+1 >= len(words) {
				return in, Usage(v.Path, "%s needs a value", f.primary())
			}
			i++
			val = words[i]
		}
		if err := in.set(v, f, val); err != nil {
			return in, err
		}
	}
	for _, f := range v.Flags {
		if !seen[f.Name] && f.Default != "" {
			if err := in.set(v, &f, f.Default); err != nil {
				return in, err
			}
		}
	}
	for _, a := range v.Args {
		if len(pos) == 0 {
			if a.Required {
				return in, Usage(v.Path, "missing <%s> for %s", a.Name, v.Command())
			}
			break
		}
		if why := sanitize.Check(a.Kind, pos[0]); why != "" {
			return in, invalidInput(v.Path, "<"+a.Name+">", a.Kind, why)
		}
		in.args[a.Name], pos = pos[0], pos[1:]
	}
	if len(pos) > 0 {
		return in, Usage(v.Path, "unexpected argument %q for %s", pos[0], v.Command())
	}
	return in, nil
}

func (in Input) set(v *Verb, f *Flag, val string) error {
	switch f.Kind {
	case FlagString:
		if why := sanitize.Check(f.Input, val); why != "" {
			return invalidInput(v.Path, f.primary(), f.Input, why)
		}
		in.strs[f.Name] = val
	case FlagDuration:
		d, err := parseDuration(val)
		if err != nil {
			return Usage(v.Path, "%s: %v", f.primary(), err)
		}
		in.durations[f.Name] = d
	case FlagInt:
		n, err := f.parseInt(val)
		if err != nil {
			return Usage(v.Path, "%s %v", f.primary(), err)
		}
		in.ints[f.Name] = n
	}
	return nil
}

// Gate enforces what the declaration promises before Run: an interactive
// verb needs a terminal, and a confirmed verb needs --confirm naming its
// target (a --dry-run preview needs none).
func (v *Verb) Gate(in Input, g Globals, tty bool) error {
	if v.Interactive && (!tty || g.NoInput || g.JSON) {
		return envelope.New(envelope.CodeTTYRequired, "%s draws on the terminal; it needs an interactive TTY without --json or --no-input", v.Command()).
			WithHint("agents read the same state with the non-interactive commands; see `" + Program + " schema`").
			WithNextAction(Program + " schema")
	}
	c := v.Confirm
	if c == nil || c.Resolved != "" {
		return nil
	}
	target := "<" + c.Flag + ">"
	if c.Target != "" {
		target = in.Arg(c.Target)
	}
	if e := v.Confirmation(in, g.Dir, target); e != nil {
		return e
	}
	return nil
}

// Confirmation checks the verb's --confirm against target, the value it
// must repeat; dir is -C as given. It is nil when the confirmation holds,
// is not needed (its When flag is off), or the run is a --dry-run preview.
// The error's next_action is the same invocation with the right value, and
// its details are a map a handler may add to. Gate calls it with the
// target arg; a verb with Confirm.Resolved calls it from its handler.
func (v *Verb) Confirmation(in Input, dir, target string) *envelope.Error {
	c := v.Confirm
	if c == nil || (c.When != "" && !in.Bool(c.When)) || in.Bool("dry-run") {
		return nil
	}
	got := in.Str(c.Flag)
	next := v.rebuild(in, dir, c.Flag, target)
	switch {
	case got == "":
		return envelope.New(envelope.CodeConfirmationRequired, "%s needs --%s %s; -y/--yes does not confirm it", v.Command(), c.Flag, target).
			WithNextAction(next).WithDetails(map[string]any{"flag": "--" + c.Flag, "target": target})
	case c.Target != "" && !sameTarget(got, target):
		return envelope.New(envelope.CodeConfirmationMismatch, "--%s %q does not match %s", c.Flag, got, target).
			WithNextAction(next).WithDetails(map[string]any{"flag": "--" + c.Flag, "target": target, "got": got})
	}
	return nil
}

// sameTarget compares a confirmation with its target. When both parse as
// slots they compare by number, so 3, 03, and slot-03 all confirm slot 3.
func sameTarget(got, target string) bool {
	g, okG := sanitize.SlotNumber(got)
	t, okT := sanitize.SlotNumber(target)
	if okG && okT {
		return g == t
	}
	return got == target
}

// rebuild renders the invocation with --flag set to value, for
// next_action: -C (dir) and every flag the caller gave are kept,
// shell-quoted.
func (v *Verb) rebuild(in Input, dir, flag, value string) string {
	words := []string{Program}
	if dir != "" {
		words = append(words, "-C", sanitize.ShellWord(dir))
	}
	words = append(words, v.Path...)
	for _, a := range v.Args {
		if s, ok := in.args[a.Name]; ok {
			words = append(words, sanitize.ShellWord(s))
		}
	}
	for _, f := range v.Flags {
		switch {
		case f.Name == flag:
			words = append(words, f.primary(), sanitize.ShellWord(value))
		case !in.given[f.Name]:
		case f.Kind == FlagBool:
			words = append(words, f.primary())
		case f.Kind == FlagString:
			words = append(words, f.primary(), sanitize.ShellWord(in.strs[f.Name]))
		case f.Kind == FlagDuration:
			words = append(words, f.primary(), in.durations[f.Name].String())
		case f.Kind == FlagInt:
			words = append(words, f.primary(), strconv.Itoa(in.ints[f.Name]))
		}
	}
	return strings.Join(words, " ")
}

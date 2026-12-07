package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/registry"
)

// Process is everything an invocation reads from the operating system.
// Main fills it from the real process; tests build their own.
type Process struct {
	Args    []string
	Getenv  func(string) string
	Home    string
	Cwd     string
	Now     func() time.Time
	Streams envelope.Streams
	// OpenTerminal opens the controlling terminal for the tui; nil means
	// there is none, so tests never draw on a real one.
	OpenTerminal func() (io.ReadWriteCloser, error)
	// Ctx bounds the invocation; nil means context.Background().
	Ctx context.Context
}

// Main runs the real process and returns its exit status.
func Main() int {
	home, _ := os.UserHomeDir()
	cwd, _ := os.Getwd()
	return Execute(Build(), Process{
		Args:    os.Args[1:],
		Getenv:  os.Getenv,
		Home:    home,
		Cwd:     cwd,
		Now:     time.Now,
		Streams: envelope.Process(),
		OpenTerminal: func() (io.ReadWriteCloser, error) {
			return os.OpenFile("/dev/tty", os.O_RDWR, 0)
		},
	})
}

// HelpText is the data of a --help request.
type HelpText struct {
	Text string `json:"text"`
}

func textHelp(d any) string { return d.(HelpText).Text }

// Execute runs one invocation against reg and returns the exit status. It
// prints exactly one result: an envelope off a terminal or with --json,
// text with --pretty or at a terminal.
func Execute(reg *registry.Registry, p Process) (code int) {
	format := envelope.FormatJSON
	if p.Streams.OutTTY {
		format = envelope.FormatText
	}
	meta := envelope.MetaFor("", p.Now(), true)
	meta.TraceID = traceID(p.Getenv)
	defer func() {
		if r := recover(); r != nil {
			code = crashed(reg, p, meta, format, r)
		}
	}()
	write := func(r envelope.Response, render envelope.Renderer) int {
		r.Meta = meta
		return envelope.Write(p.Streams, format, r, render)
	}
	fail := func(err error) int { return write(envelope.Response{Err: envelope.As(err)}, nil) }

	inv, err := reg.Parse(p.Args)
	g := inv.Globals
	switch {
	case g.JSON:
		format = envelope.FormatJSON
	case g.Pretty:
		format = envelope.FormatText
	}
	// A text-output verb's stdout is meant for eval, so even its errors stay
	// off stdout unless --json asks for the envelope.
	if inv.Verb != nil && inv.Verb.Output == registry.OutputText && !g.JSON {
		format = envelope.FormatText
	}
	if err != nil {
		return fail(err)
	}
	if g.Help {
		text := reg.HelpRoot()
		switch {
		case inv.Verb != nil:
			meta.Command = inv.Verb.ID()
			text = inv.Verb.HelpVerb()
		case inv.Group != "":
			meta.Command = inv.Group
			text = reg.HelpGroup(inv.Group)
		}
		return write(envelope.Response{Data: HelpText{Text: text}}, textHelp)
	}
	verb := inv.Verb
	interactive := p.Streams.OutTTY && !g.NoInput && !g.JSON
	if verb == nil {
		if bare := reg.BareVerb(); bare != nil && interactive {
			verb = bare
		} else {
			return fail(registry.Usage(nil, "missing command; run `%s --help` for the list, or `%s schema` for JSON", registry.Program, registry.Program))
		}
	}
	meta.Command = verb.ID()
	if err := verb.Gate(inv.Input, g, p.Streams.OutTTY); err != nil {
		return fail(err)
	}
	env := &registry.Env{
		Getenv: p.Getenv, Home: p.Home, Cwd: p.Cwd, Dir: g.Dir, Now: p.Now,
		TTY: p.Streams.OutTTY, NoInput: g.NoInput, Registry: reg, OpenTerminal: p.OpenTerminal, Ctx: p.Ctx,
	}
	res, err := verb.Run(env, inv.Input)
	// A verb that reached its target hands off its directory, also when an
	// attachment did not complete (exit 7, data present).
	if err == nil || (res.Data != nil && envelope.As(err).ExitStatus() == envelope.ExitIncomplete) {
		res.Warnings = append(res.Warnings, handOffCd(verb, inv.Input, res.Data, p.Getenv)...)
	}
	meta.Complete = !res.Incomplete
	meta.LogPath = res.LogPath
	r := envelope.Response{Data: res.Data, Warnings: res.Warnings}
	if err != nil {
		r.Err = envelope.As(err)
	}
	return write(r, verb.Text)
}

// cdFileEnv names the file the `slot` shell function (shell-init) creates
// before it runs git-slot and reads afterwards to cd.
const cdFileEnv = "GIT_SLOT_CD_FILE"

// handOffCd writes the directory a verb's result leads to into the cd file,
// for a successful run that is not a preview and was not given --no-cd. It
// only writes a file that exists: git-slot never creates one. A failed write
// is a warning; the verb itself succeeded.
func handOffCd(v *registry.Verb, in registry.Input, data any, getenv func(string) string) []string {
	file := getenv(cdFileEnv)
	if v.CdTarget == nil || file == "" || in.Bool("no-cd") || in.Bool("dry-run") {
		return nil
	}
	dir := v.CdTarget(data)
	if dir == "" {
		return nil
	}
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_TRUNC, 0)
	if err == nil {
		_, err = f.WriteString(dir)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		return []string{fmt.Sprintf("could not hand %s to the shell through %s: %v", dir, cdFileEnv, err)}
	}
	return nil
}

// traceID is GIT_SLOT_TRACE_ID, else AGENT_TRACE_ID; never a flag.
func traceID(getenv func(string) string) string {
	if v := getenv("GIT_SLOT_TRACE_ID"); v != "" {
		return v
	}
	return getenv("AGENT_TRACE_ID")
}

// crashed turns a panic into an internal error (exit 1; Go's own panic exit
// 2 would read as a usage error) and leaves a dump in the state directory
// when there is one. The dump keeps command words, not values.
func crashed(reg *registry.Registry, p Process, meta envelope.Meta, format envelope.Format, r any) int {
	e := envelope.New(envelope.CodeInternal, "git-slot crashed: %v", r)
	env := registry.Env{Getenv: p.Getenv, Home: p.Home}
	if dir, err := env.StateDir(); err == nil {
		path := filepath.Join(dir, "crash", "last-crash.json")
		if err := writeCrash(path, map[string]any{
			"ts": p.Now().UTC().Format(time.RFC3339), "args": redact(reg, p.Args), "panic": fmt.Sprint(r),
			"stack": string(debug.Stack()), "trace_id": meta.TraceID, "version": version,
		}); err == nil {
			e.WithHint("crash dump: " + path)
		}
	}
	meta.Complete = false
	return envelope.Write(p.Streams, format, envelope.Response{Meta: meta, Err: e}, nil)
}

// redact keeps flag names and the command words, and hides every value.
func redact(reg *registry.Registry, args []string) []string {
	out := make([]string, 0, len(args))
	var path []string
	for _, a := range args {
		switch {
		case strings.HasPrefix(a, "-"):
			name, _, _ := strings.Cut(a, "=")
			out = append(out, name)
		case reg.IsCommandPrefix(append(path, a)...):
			path = append(path, a)
			out = append(out, a)
		default:
			out = append(out, "<redacted>")
		}
	}
	return out
}

func writeCrash(path string, dump map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(dump, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

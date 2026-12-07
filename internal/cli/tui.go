package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/gitx"
	"github.com/loaful/git-slot/internal/registry"
	"github.com/loaful/git-slot/internal/tui"
)

// TuiResult is `git-slot tui`'s data: the slot chosen for cd, if any.
type TuiResult struct {
	Chosen bool   `json:"chosen"`
	Slot   int    `json:"slot"`
	Path   string `json:"path,omitempty"`
}

func tuiVerb() *registry.Verb {
	return &registry.Verb{
		Path: []string{"tui"}, Summary: "browse the pool on the terminal; cd into, assign, park, or remove a slot",
		Mutating: true, Interactive: true, Bare: true,
		Guardrails: []string{
			"draws on /dev/tty; stdout gets nothing, so `slot` (shell-init) can run it",
			"every action runs the same verb an agent would (ls, assign, park, remove) with its own checks; abandon and remove ask you to type the slot id",
			"choosing a slot (enter or c) writes its path to $GIT_SLOT_CD_FILE when set",
			"tty_required (exit 2) without a terminal, or with --json or --no-input",
		},
		Examples: []string{"git-slot", "git-slot tui"},
		Run:      runTui,
		// The interface was the output; nothing more goes to stdout.
		Text:     func(any) string { return "" },
		CdTarget: func(d any) string { return d.(TuiResult).Path },
	}
}

func runTui(env *registry.Env, _ registry.Input) (registry.Result, error) {
	if env.OpenTerminal == nil {
		return registry.Result{}, envelope.New(envelope.CodeTTYRequired, "no controlling terminal to draw on")
	}
	term, err := env.OpenTerminal()
	if err != nil {
		return registry.Result{}, envelope.New(envelope.CodeTTYRequired, "cannot open the controlling terminal: %v", err)
	}
	defer term.Close()
	backend := newVerbBackend(env)
	defer backend.Close()
	c, chosen, err := tui.Run(backend, term, term)
	if err != nil {
		return registry.Result{}, envelope.New(envelope.CodeInternal, "the terminal interface failed: %v", err)
	}
	if !chosen {
		return registry.Result{Data: TuiResult{}}, nil
	}
	return registry.Result{Data: TuiResult{Chosen: true, Slot: c.Slot, Path: c.Path}}, nil
}

// verbBackend is tui.Backend over the registered verbs: each call runs one
// verb in process with --json, exactly as an agent would invoke it, and
// decodes its envelope. The verbs keep every check (input kinds, --confirm,
// locks); the interface adds none of its own to the pool.
type verbBackend struct {
	reg  *registry.Registry
	proc Process
	dir  string

	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

var _ tui.Backend = (*verbBackend)(nil)

func newVerbBackend(env *registry.Env) *verbBackend {
	getenv := env.Getenv
	// Bubble Tea owns SIGINT and SIGTERM so terminal restoration finishes before
	// exit; Close cancels ctx and waits for any active git subprocess cleanup.
	ctx, cancel := context.WithCancel(gitx.WithoutInterruptSignals(env.Context()))
	return &verbBackend{
		reg: env.Registry, dir: env.Dir, ctx: ctx, cancel: cancel,
		proc: Process{
			// The interface's own assign must not hand a cd to the shell; only
			// the slot the user chooses does.
			Getenv: func(k string) string {
				if k == cdFileEnv {
					return ""
				}
				return getenv(k)
			},
			Home: env.Home, Cwd: env.Cwd, Now: env.Now,
		},
	}
}

// Close cancels every in-flight verb and waits for its subprocess cleanup to
// complete before the TUI exits.
func (b *verbBackend) Close() {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	b.cancel()
	b.wg.Wait()
}

// call runs one verb and decodes its data into out (nil: ignore the data).
func (b *verbBackend) call(out any, args ...string) error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return context.Canceled
	}
	b.wg.Add(1)
	b.mu.Unlock()
	defer b.wg.Done()

	var stdout, stderr bytes.Buffer
	p := b.proc
	p.Ctx = b.ctx
	p.Args = append([]string{"--json"}, args...)
	if b.dir != "" {
		p.Args = append([]string{"--json", "-C", b.dir}, args...)
	}
	p.Streams = envelope.Streams{Out: &stdout, Err: &stderr}
	Execute(b.reg, p)
	var env struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error *envelope.Error `json:"error"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		return fmt.Errorf("git-slot %s printed no envelope: %v", args[0], err)
	}
	if !env.OK {
		if env.Error == nil {
			return fmt.Errorf("git-slot %s failed without an error", args[0])
		}
		return env.Error
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(env.Data, out); err != nil {
		return fmt.Errorf("git-slot %s data: %v", args[0], err)
	}
	return nil
}

// listLimit is ls's own upper bound, so the interface shows the whole pool
// and still says when it is cut.
const listLimit = "500"

func (b *verbBackend) List() (tui.Listing, error) {
	var l tui.Listing
	err := b.call(&l, "ls", "--limit", listLimit)
	return l, err
}

func (b *verbBackend) Assign(branch string) (tui.Assigned, error) {
	var a tui.Assigned
	err := b.call(&a, "assign", "--", branch)
	return a, err
}

// Park and Remove name the slot by its number both as the target and as
// --confirm, so the verb's confirmation gate matches whatever input kind
// its target has.
func (b *verbBackend) Park(slot int, discard bool) error {
	if b.reg.Find("park") == nil {
		return tui.ErrUnavailable
	}
	n := strconv.Itoa(slot)
	args := []string{"park", n}
	if discard {
		args = append(args, "--discard", "--confirm", n)
	}
	return b.call(nil, args...)
}

func (b *verbBackend) Remove(slot int) error {
	n := strconv.Itoa(slot)
	return b.call(nil, "remove", n, "--confirm", n)
}

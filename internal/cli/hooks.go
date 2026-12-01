package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/loaful/git-slot/internal/config"
	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/hook"
	"github.com/loaful/git-slot/internal/lock"
	"github.com/loaful/git-slot/internal/registry"
	"github.com/loaful/git-slot/internal/sanitize"
	"github.com/loaful/git-slot/internal/slot"
)

// A mutating verb runs its hooks in this order (spec 3.1):
//
//  1. Before anything else that could write, verifyHooks loads both config
//     files and refuses (exit 6) when any project hook of any phase the
//     verb can run is unapproved.
//  2. When the verb has pre-* hooks, a preflight runs the verb itself with
//     a Gate that records the plan under the slot lock and stops before
//     the first write. The lock is released; the pre-* hooks then run on
//     that plan with no lock held, and a non-zero exit rejects (exit 5).
//  3. The real run's Gate compares the plan under its lock with the one
//     the hooks saw, every field (origin's commits included); any
//     difference is plan_changed (exit 5, retryable), nothing written.
//  4. post-* hooks run on the result once the verb succeeded; a failure
//     is hook_failed, exit 7 (changed as the result says). assign's
//     post-create runs inside assign, on the new free slot: its failure is
//     exit 5 and the slot stays free.
//
// --dry-run and --no-hooks run no hooks and need no approval.

// verbPhases are the phases each mutating verb can run.
var verbPhases = map[string][]config.Phase{
	"assign": {config.PreCreate, config.PostCreate, config.PreAssign, config.PostAssign},
	"park":   {config.PrePark, config.PostPark},
	"remove": {config.PreRemove, config.PostRemove},
}

var noHooksFlag = registry.Flag{Name: "no-hooks", Kind: registry.FlagBool, Help: "run no hook (user or project) and skip their approval check"}

// errPlanned stops a preflight run at its Gate; it never leaves this file.
var errPlanned = errors.New("preflight plan recorded")

// hookContext is what verbs need to run hooks: the state dir, the merged
// config, and the repository identity approvals are keyed on.
type hookContext struct {
	stateDir string
	cfg      config.Config
	repoID   string
}

func loadHookContext(env *registry.Env, repo *slot.Repo) (hookContext, error) {
	stateDir, err := env.StateDir()
	if err != nil {
		return hookContext{}, err
	}
	cfg, err := config.Load(config.ProjectFile(repo.Main), config.UserFile(stateDir))
	if err != nil {
		return hookContext{}, err
	}
	id, err := hook.RepoIdentity(repo.CommonDir)
	if err != nil {
		return hookContext{}, err
	}
	return hookContext{stateDir: stateDir, cfg: cfg, repoID: id}, nil
}

// verifyHooks returns the runner for verb's phases, or nil when the run is
// a dry run or --no-hooks. It writes nothing.
func verifyHooks(env *registry.Env, in registry.Input, hc hookContext, verb string) (*hook.Runner, error) {
	if in.Bool("dry-run") || in.Bool("no-hooks") {
		return nil, nil
	}
	return hook.Verify(hc.stateDir, hc.repoID, hc.cfg, verb, env.Now, verbPhases[verb]...)
}

// openHooks is verifyHooks for a verb that needs the config only for its
// hooks: a dry run or --no-hooks reads no config at all.
func openHooks(env *registry.Env, in registry.Input, repo *slot.Repo, verb string) (*hook.Runner, error) {
	if in.Bool("dry-run") || in.Bool("no-hooks") {
		return nil, nil
	}
	hc, err := loadHookContext(env, repo)
	if err != nil {
		return nil, err
	}
	return verifyHooks(env, in, hc, verb)
}

// preflight runs a verb with a Gate that records its plan and stops; any
// other outcome is the verb's own error (a refusal, a lock timeout).
func preflight[P any](run func(gate func(P) error) error) (P, error) {
	var plan P
	err := run(func(p P) error { plan = p; return errPlanned })
	switch {
	case errors.Is(err, errPlanned):
		return plan, nil
	case err != nil:
		return plan, err
	}
	return plan, envelope.New(envelope.CodeInternal, "the preflight run finished without reaching its gate")
}

// planChanged is the refusal when the plan under the lock is not the one
// the pre-* hooks approved.
func planChanged(slotID string, approved, now any) error {
	return envelope.New(envelope.CodePlanChanged, "%s changed after the pre-* hooks approved the plan; nothing was changed", slotID).
		WithHint("another process moved the slot or the branch meanwhile; retry to plan again and rerun the hooks").
		WithDetails(map[string]any{"approved": approved, "now": now})
}

// postFailed marks a post-* hook failure as having changed state when the
// verb did.
func postFailed(err error, changed bool) error {
	e := envelope.As(err)
	if changed {
		e.MarkChanged()
	}
	return e
}

func assignEvent(phase config.Phase, main string, p slot.AssignPlan, data any) hook.Event {
	return hook.Event{Phase: phase, SlotID: p.SlotID, Path: p.Path, Main: main, Branch: p.Branch,
		Initialized: p.SubmodulesInitialized, Uninitialized: p.SubmodulesUninitialized, Data: data}
}

func createEvent(phase config.Phase, main string, c slot.CreateResult, data any) hook.Event {
	return hook.Event{Phase: phase, SlotID: c.SlotID, Path: c.Path, Main: main, Branch: c.Branch,
		Initialized: c.SubmodulesInitialized, Uninitialized: c.SubmodulesUninitialized, Data: data}
}

func removeEvent(phase config.Phase, main string, p slot.RemovePlan, data any) hook.Event {
	return hook.Event{Phase: phase, SlotID: p.SlotID, Path: p.Path, Main: main,
		Initialized: p.SubmodulesInitialized, Uninitialized: p.SubmodulesUninitialized, Data: data}
}

// parkEvent reads the slot's submodules when the hook runs: before park
// they are the members it releases, after it those of the commit it
// released the slot at.
func parkEvent(ctx context.Context, repo *slot.Repo, phase config.Phase, p slot.ParkPlan, data any) (hook.Event, error) {
	init, uninit, err := repo.SubmodulePaths(ctx, p.Slot)
	return hook.Event{Phase: phase, SlotID: p.SlotID, Path: p.Path, Main: repo.Main, Branch: p.Branch,
		Initialized: init, Uninitialized: uninit, Data: data}, err
}

// assignCreated is assign's post-create step: a failure leaves the new
// slot free, so it exits 5 and points at the hook to rerun.
func assignCreated(ctx context.Context, hooks *hook.Runner, main string) func(slot.CreateResult) error {
	return func(c slot.CreateResult) error {
		err := hooks.Run(ctx, createEvent(config.PostCreate, main, c, c))
		if err == nil {
			return nil
		}
		if e := envelope.As(err); e.Code == envelope.CodeHookFailed {
			return e.WithExit(5).WithNextAction(sanitize.Command(registry.Program, "hook", "run", string(config.PostCreate), c.SlotID))
		}
		return err
	}
}

// hookVerbs are `hook ls | run | approve`.
func hookVerbs() []*registry.Verb {
	return []*registry.Verb{
		{
			Path: []string{"hook", "ls"}, Summary: "list every configured hook with its phase, source (user or project), command, digest, and whether it is approved",
			GroupDefault: true,
			Guardrails: []string{
				"user hooks come from <state-dir>/config.toml and need no approval; project hooks from <repo>/.config/git-slot.toml need `hook approve`",
				"a digest is sha256 over the repository (its git common dir), phase, name, and command text: editing the command makes a new, unapproved hook",
			},
			Examples: []string{"git-slot hook ls", "git-slot hook ls --json"},
			Run:      runHookLs, Text: textHookLs,
		},
		{
			Path: []string{"hook", "run"}, Summary: "run one phase's hooks against a slot, fed what that phase's dry run reports for it",
			Mutating: true,
			Args: []registry.Arg{
				{Name: "phase", Kind: sanitize.Name, Required: true, Help: "one of " + phaseList()},
				{Name: "slot", Kind: sanitize.Slot, Required: true, Help: "the slot (3, 03, or slot-03)"},
			},
			Guardrails: []string{
				"git-slot itself changes nothing; the hooks may",
				"stdin is the plan (pre-*) or the dry-run result (post-*) of the phase's verb for this slot; create phases get the slot as it is now; assign phases need a slot that holds a branch",
				"project hooks still need approval (exit 6); a failing hook is hook_rejected (pre-*) or hook_failed (post-*), both exit 5",
			},
			Examples: []string{"git-slot hook run post-create 3", "git-slot hook run pre-park slot-02 --json"},
			Run:      runHookRun, Text: textHookRun,
		},
		{
			Path: []string{"hook", "approve"}, Summary: "approve one project hook by the digest `hook ls` shows",
			Mutating: true, Idempotent: true,
			Flags: []registry.Flag{
				{Name: "confirm", Kind: registry.FlagString, Input: sanitize.Digest, Help: "the digest to approve (64 hex characters from `hook ls`); -y/--yes does not approve"},
			},
			Confirm: &registry.Confirm{Flag: "confirm"},
			Guardrails: []string{
				"approves exactly the digest given, and only one of this repository's current project hooks (else not_found, exit 4)",
				"approving an approved digest reports changed: false; approvals live in <state-dir>/approvals.json (0600)",
			},
			Examples: []string{"git-slot hook approve --confirm <digest>"},
			Run:      runHookApprove, Text: textHookApprove,
		},
	}
}

func phaseList() string {
	var out []string
	for _, p := range config.Phases() {
		out = append(out, string(p))
	}
	return strings.Join(out, ", ")
}

// HookList is `hook ls`'s data.
type HookList struct {
	Items []hook.Entry `json:"items"`
	Total int          `json:"total"`
}

func runHookLs(env *registry.Env, _ registry.Input) (registry.Result, error) {
	_, hc, err := openHookContext(env)
	if err != nil {
		return registry.Result{}, err
	}
	items, err := hook.List(hc.stateDir, hc.repoID, hc.cfg)
	if err != nil {
		return registry.Result{}, err
	}
	return registry.Result{Data: HookList{Items: items, Total: len(items)}}, nil
}

func textHookLs(d any) string {
	l := d.(HookList)
	if l.Total == 0 {
		return "no hooks configured\n"
	}
	var b strings.Builder
	for _, h := range l.Items {
		approved := "no"
		if h.Approved {
			approved = "yes"
		}
		fmt.Fprintf(&b, "%-12s %-16s %-8s approved=%-3s %s\n    $ %s\n", h.Phase, h.Name, h.Source, approved, h.Digest, h.Command)
	}
	return b.String()
}

func openHookContext(env *registry.Env) (*slot.Repo, hookContext, error) {
	repo, err := openRepo(context.Background(), env)
	if err != nil {
		return nil, hookContext{}, err
	}
	hc, err := loadHookContext(env, repo)
	return repo, hc, err
}

// HookApproval is `hook approve`'s data.
type HookApproval struct {
	Hook    hook.Entry `json:"hook"`
	Changed bool       `json:"changed"`
}

func runHookApprove(env *registry.Env, in registry.Input) (registry.Result, error) {
	_, hc, err := openHookContext(env)
	if err != nil {
		return registry.Result{}, err
	}
	e, changed, err := hook.Approve(hc.stateDir, hc.repoID, hc.cfg, in.Str("confirm"), env.Now())
	if err != nil {
		return registry.Result{}, err
	}
	return registry.Result{Data: HookApproval{Hook: e, Changed: changed}}, nil
}

func textHookApprove(d any) string {
	a := d.(HookApproval)
	verb := "approved"
	if !a.Changed {
		verb = "already approved"
	}
	return fmt.Sprintf("%s %s %s (%s)\n    $ %s\n", verb, a.Hook.Phase, a.Hook.Name, a.Hook.Digest, a.Hook.Command)
}

// HookRun is `hook run`'s data.
type HookRun struct {
	Phase  config.Phase `json:"phase"`
	SlotID string       `json:"slot_id"`
	Hooks  int          `json:"hooks"`
}

func runHookRun(env *registry.Env, in registry.Input) (registry.Result, error) {
	phase := config.Phase(in.Arg("phase"))
	if !isPhase(phase) {
		return registry.Result{}, registry.Usage([]string{"hook", "run"}, "unknown phase %q; phases: %s", phase, phaseList())
	}
	n, _ := sanitize.SlotNumber(in.Arg("slot"))
	ctx, cancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer cancel()
	repo, hc, err := openHookContext(env)
	if err != nil {
		return registry.Result{}, err
	}
	hooks, err := hook.Verify(hc.stateDir, hc.repoID, hc.cfg, "hook.run", env.Now, phase)
	if err != nil {
		return registry.Result{}, err
	}
	defer hooks.Close()
	ev, err := dryRunEvent(ctx, repo, phase, n)
	if err != nil {
		return registry.Result{}, err
	}
	count := len(hc.cfg.HooksFor(phase))
	out := registry.Result{Data: HookRun{Phase: phase, SlotID: slot.ID(n), Hooks: count}}
	if err := hooks.Run(ctx, ev); err != nil {
		out.LogPath = hooks.LogPath()
		// hook run reaches no target besides the hook itself: a post-*
		// failure is exit 5, like a pre-* rejection.
		if e := envelope.As(err); e.Code == envelope.CodeHookFailed {
			return out, e.WithExit(5)
		}
		return out, err
	}
	out.LogPath = hooks.LogPath()
	return out, nil
}

func textHookRun(d any) string {
	r := d.(HookRun)
	return fmt.Sprintf("ran %d %s hook(s) for %s\n", r.Hooks, r.Phase, r.SlotID)
}

func isPhase(p config.Phase) bool {
	for _, q := range config.Phases() {
		if p == q {
			return true
		}
	}
	return false
}

// dryRunEvent is the event `hook run` feeds phase's hooks for slot n: the
// plan (pre-*) or result (post-*) of that phase's verb in a dry run, which
// writes nothing.
func dryRunEvent(ctx context.Context, repo *slot.Repo, phase config.Phase, n int) (hook.Event, error) {
	pre := strings.HasPrefix(string(phase), "pre-")
	switch phase {
	case config.PreCreate, config.PostCreate:
		c, err := repo.CreateData(ctx, n)
		return createEvent(phase, repo.Main, c, c), err
	case config.PreAssign, config.PostAssign:
		c, err := repo.CreateData(ctx, n)
		if err != nil {
			return hook.Event{}, err
		}
		if c.Branch == "" {
			return hook.Event{}, envelope.New(envelope.CodePreconditionFailed, "%s holds no branch; assign hooks need one", c.SlotID).
				WithDetails(map[string]any{"slot": n})
		}
		res, _, err := repo.Assign(ctx, slot.AssignRequest{Branch: c.Branch, Slot: &n, DryRun: true, Wait: lock.DefaultWait})
		if pre {
			return assignEvent(phase, repo.Main, res.AssignPlan, res.AssignPlan), err
		}
		return assignEvent(phase, repo.Main, res.AssignPlan, res), err
	case config.PrePark, config.PostPark:
		res, _, err := repo.Park(ctx, slot.ParkRequest{Target: slot.ID(n), DryRun: true, Wait: lock.DefaultWait})
		if err != nil {
			return hook.Event{}, err
		}
		var data any = res
		if pre {
			data = res.ParkPlan
		}
		return parkEvent(ctx, repo, phase, res.ParkPlan, data)
	default: // remove
		res, err := repo.Remove(ctx, slot.RemoveRequest{Slot: n, DryRun: true, Wait: lock.DefaultWait})
		if pre {
			return removeEvent(phase, repo.Main, res.RemovePlan, res.RemovePlan), err
		}
		return removeEvent(phase, repo.Main, res.RemovePlan, res), err
	}
}

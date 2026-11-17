package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/est7/git-slot/internal/config"
	"github.com/est7/git-slot/internal/envelope"
	"github.com/est7/git-slot/internal/lock"
	"github.com/est7/git-slot/internal/registry"
	"github.com/est7/git-slot/internal/sanitize"
	"github.com/est7/git-slot/internal/slot"
)

// slotVerbs are the pool verbs: assign, ls, path, remove.
func slotVerbs() []*registry.Verb {
	wait := registry.Flag{Name: "wait", Kind: registry.FlagDuration, Default: lock.DefaultWait.String(), Help: "how long to wait for another git-slot to release a lock before resource_locked"}
	return []*registry.Verb{
		{
			Path: []string{"assign"}, Summary: "give a branch a slot: the slot already holding it, else the lowest free slot, else a new one",
			Mutating: true, Idempotent: true,
			Args: []registry.Arg{{Name: "branch", Kind: sanitize.Branch, Required: true, Help: "the local branch; created --no-track from the start point when it does not exist"}},
			Flags: []registry.Flag{
				{Name: "from", Kind: registry.FlagString, Input: sanitize.Rev, Help: "start a new branch here instead of origin's default branch"},
				{Name: "slot", Kind: registry.FlagString, Input: sanitize.Slot, Help: "use this free slot instead of the lowest one"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "report the slot, start point, and per-submodule plan (materialize and anchor actions) the run would apply; change nothing"},
				wait,
				{Name: "timeout", Kind: registry.FlagDuration, Default: "2m", Help: "give up when the whole command (network included) takes longer"},
				{Name: "no-cd", Kind: registry.FlagBool, Help: "do not hand the slot's path to the `slot` shell function (GIT_SLOT_CD_FILE)"},
			},
			Guardrails: []string{
				"rerunning for a branch a slot already holds returns that slot with changed: false",
				"never hands out a slot that is busy, attached, or broken; a slot the user detached by hand stays theirs",
				"the branch is the local one when it exists, else a new one at origin/<branch> when origin has it, else a new one at --from or origin's default branch (asked of origin; offline, the local origin/HEAD with warning stale_base_source; a refused login is remote_auth, exit 3); a new branch never tracks an upstream",
				"every success echoes start_point {ref, sha, source}; --wait bounds the wait for pool.lock and for the slot that holds the branch",
				"pool_full (exit 5) when max_slots slots exist and none is free",
				"active submodules (slot 0's config decides) are cloned into the slot and put on the same branch --no-track: created at the parent's recorded commit, kept when the branch contains it, fast-forwarded when behind; a diverged one is anchor_conflict and a changed one dirty (exit 5, nothing changed); a failed clone is submodules_incomplete (exit 7) and rerunning retries it",
			},
			Examples: []string{"git-slot assign feat/login", "git-slot assign fix/crash --from v2.3.1", "git-slot assign feat/login --dry-run --json"},
			Run:      runAssign, Text: textAssign,
			CdTarget: func(d any) string { return d.(slot.AssignResult).Path },
		},
		{
			Path: []string{"ls"}, Summary: "list the pool's slots with their derived state, branch, head, path, and problems",
			Flags: []registry.Flag{
				{Name: "changes", Kind: registry.FlagBool, Help: "add each slot's changed paths (at most 20, with count and truncated)"},
				{Name: "fields", Kind: registry.FlagString, Input: sanitize.Fields, Help: "keep only these item fields: " + strings.Join(rowFields(), ",")},
				{Name: "limit", Kind: registry.FlagInt, Default: "20", Min: 1, Max: 500, Help: "list at most this many slots; total and truncated say how many exist"},
			},
			Guardrails: []string{
				"state is derived on every call from git and the slot locks: busy, free, attached, or broken",
				"each problem of a broken slot carries the next_action that fixes it",
			},
			Examples: []string{"git-slot ls", "git-slot ls --fields id,state,branch --json", "git-slot ls --changes"},
			Run:      runLs, Text: textLs,
		},
		{
			Path: []string{"path"}, Summary: "print the directory of a slot, of the slot holding a branch, or of slot 0 (the main worktree)",
			Args:       []registry.Arg{{Name: "target", Kind: sanitize.Target, Required: true, Help: "0, a slot (3, slot-03), or a branch name"}},
			Guardrails: []string{"a number is always read as a slot; not_found (exit 4) when nothing matches"},
			Examples:   []string{"git-slot path 0", "git-slot path feat/login", `cd "$(git-slot path 3 --pretty)"`},
			Run:        runPath, Text: textPath,
		},
		{
			Path: []string{"remove"}, Summary: "delete a free slot's worktree; slot 0 and slots that are not free are refused",
			Mutating: true,
			Args:     []registry.Arg{{Name: "slot", Kind: sanitize.Slot, Required: true, Help: "the slot to delete (3, 03, or slot-03)"}},
			Flags: []registry.Flag{
				{Name: "confirm", Kind: registry.FlagString, Input: sanitize.Slot, Help: "repeat the slot to confirm; -y/--yes does not"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "check that the slot could be removed; change nothing"},
			},
			Confirm: &registry.Confirm{Flag: "confirm", Target: "slot"},
			Guardrails: []string{
				"only a free slot (detached, clean, nothing stranded) goes, through git's non-force worktree remove",
				"its ignored files (build caches) go with it",
				"a slot with submodules goes too: its submodule directories are emptied and its module stores deleted, unless a store holds local branches (precondition_failed) or a submodule path passes a symlink",
			},
			Examples: []string{"git-slot remove 3 --dry-run", "git-slot remove 3 --confirm 3"},
			Run:      runRemove, Text: textRemove,
		},
	}
}

// openRepo finds the repository at -C (or the working directory).
func openRepo(ctx context.Context, env *registry.Env) (*slot.Repo, error) {
	dir, err := env.WorkDir()
	if err != nil {
		return nil, err
	}
	return slot.Open(ctx, dir, nil)
}

func withTimeout(in registry.Input) (context.Context, context.CancelFunc) {
	if d := in.Duration("timeout"); d > 0 {
		return context.WithTimeout(context.Background(), d)
	}
	return context.WithCancel(context.Background())
}

func slotFlag(in registry.Input) *int {
	v := in.Str("slot")
	if v == "" {
		return nil
	}
	n, _ := sanitize.SlotNumber(v)
	return &n
}

func runAssign(env *registry.Env, in registry.Input) (registry.Result, error) {
	ctx, cancel := withTimeout(in)
	defer cancel()
	repo, err := openRepo(ctx, env)
	if err != nil {
		return registry.Result{}, err
	}
	stateDir, err := env.StateDir()
	if err != nil {
		return registry.Result{}, err
	}
	cfg, err := config.Load(config.ProjectFile(repo.Main), config.UserFile(stateDir))
	if err != nil {
		return registry.Result{}, err
	}
	res, warnings, err := repo.Assign(ctx, slot.AssignRequest{
		Branch: in.Arg("branch"), From: in.Str("from"), Slot: slotFlag(in),
		DryRun: in.Bool("dry-run"), Wait: in.Duration("wait"), MaxSlots: cfg.MaxSlots,
	})
	if err != nil {
		return registry.Result{}, err
	}
	out := registry.Result{Data: res, Warnings: warnings}
	if n := len(res.SubmodulesUninitialized); n > 0 {
		// The slot holds the branch; the clones that failed are what is
		// missing (exit 7), and rerunning assign retries them.
		out.Incomplete = true
		e := envelope.New(envelope.CodeSubmodulesIncomplete, "%s holds %s, but %d active submodule(s) could not be cloned: %s", res.SlotID, res.Branch, n, strings.Join(res.SubmodulesUninitialized, ", ")).
			WithNextAction(sanitize.Command(registry.Program, "assign", res.Branch)).
			WithDetails(map[string]any{"submodules_uninitialized": res.SubmodulesUninitialized, "submodules": res.Submodules})
		if res.Changed {
			e.MarkChanged()
		}
		return out, e
	}
	return out, nil
}

func textAssign(d any) string {
	r := d.(slot.AssignResult)
	verb := "assigned"
	switch {
	case r.DryRun:
		verb = "would assign"
	case !r.Changed:
		verb = "already holds"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s %s\n%s\n", slot.ID(r.Slot), verb, r.Branch, r.Path)
	for _, sm := range r.Submodules {
		line := "  " + sm.Path + ": " + sm.State
		if sm.Action != "" && sm.Action != slot.ActionNone {
			line += " (" + sm.Action + ")"
		}
		if sm.Reason != "" {
			line += ": " + sm.Reason
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}

// LsData is `git-slot ls`'s data.
type LsData struct {
	// Main is slot 0, the main worktree; it is never in items.
	Main      string `json:"main"`
	Items     []any  `json:"items"`
	Total     int    `json:"total"`
	Truncated bool   `json:"truncated"`
}

// rowFields are the names --fields accepts: the JSON keys of slot.Row.
func rowFields() []string {
	b, _ := json.Marshal(slot.Row{Changes: &slot.Changes{}})
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func runLs(env *registry.Env, in registry.Input) (registry.Result, error) {
	var fields []string
	if f := in.Str("fields"); f != "" {
		fields = strings.Split(f, ",")
		known := rowFields()
		for _, name := range fields {
			if !contains(known, name) {
				return registry.Result{}, registry.Usage([]string{"ls"}, "unknown field %q; fields: %s", name, strings.Join(known, ","))
			}
		}
	}
	ctx := context.Background()
	repo, err := openRepo(ctx, env)
	if err != nil {
		return registry.Result{}, err
	}
	all, err := repo.List(ctx, in.Bool("changes"))
	if err != nil {
		return registry.Result{}, err
	}
	shown := all
	if limit := in.Int("limit"); len(shown) > limit {
		shown = shown[:limit]
	}
	out := LsData{Main: repo.Main, Items: make([]any, 0, len(shown)), Total: len(all), Truncated: len(shown) < len(all)}
	for _, row := range shown {
		out.Items = append(out.Items, project(row, fields))
	}
	return registry.Result{Data: out}, nil
}

// project keeps only fields of row (all of them when fields is empty).
func project(row slot.Row, fields []string) any {
	if len(fields) == 0 {
		return row
	}
	b, _ := json.Marshal(row)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	out := make(map[string]any, len(fields))
	for _, f := range fields {
		if v, ok := m[f]; ok {
			out[f] = v
		}
	}
	return out
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func textLs(d any) string {
	ls := d.(LsData)
	var b strings.Builder
	fmt.Fprintf(&b, "slot 0 (main)  %s\n", ls.Main)
	for _, it := range ls.Items {
		row, ok := it.(slot.Row)
		if !ok {
			j, _ := json.Marshal(it)
			fmt.Fprintf(&b, "%s\n", j)
			continue
		}
		what := row.Branch
		if row.DetachedByUser {
			what = "(detached by user)"
		}
		if row.Op != slot.OpNone {
			what += " [" + string(row.Op) + "]"
		}
		fmt.Fprintf(&b, "%-8s %-8s %-28s %s\n", row.Slot, row.State, what, row.Path)
		for _, p := range row.Problems {
			fmt.Fprintf(&b, "         %s: %s\n         fix: %s\n", p.Code, p.Message, p.NextAction)
		}
		if row.Changes != nil && row.Changes.Count > 0 {
			fmt.Fprintf(&b, "         %d changed: %s\n", row.Changes.Count, strings.Join(row.Changes.Paths, ", "))
		}
	}
	if ls.Truncated {
		fmt.Fprintf(&b, "(%d of %d slots; pass --limit)\n", len(ls.Items), ls.Total)
	}
	return b.String()
}

func runPath(env *registry.Env, in registry.Input) (registry.Result, error) {
	ctx := context.Background()
	repo, err := openRepo(ctx, env)
	if err != nil {
		return registry.Result{}, err
	}
	loc, err := repo.Locate(ctx, in.Arg("target"))
	if err != nil {
		return registry.Result{}, err
	}
	return registry.Result{Data: loc}, nil
}

func textPath(d any) string { return d.(slot.Location).Path }

func runRemove(env *registry.Env, in registry.Input) (registry.Result, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	repo, err := openRepo(ctx, env)
	if err != nil {
		return registry.Result{}, err
	}
	n, _ := sanitize.SlotNumber(in.Arg("slot"))
	res, err := repo.Remove(ctx, n, in.Bool("dry-run"), lock.DefaultWait)
	if err != nil {
		return registry.Result{}, err
	}
	return registry.Result{Data: res}, nil
}

func textRemove(d any) string {
	r := d.(slot.RemoveResult)
	if r.DryRun {
		return fmt.Sprintf("would remove %s %s", r.SlotID, r.Path)
	}
	return fmt.Sprintf("removed %s %s", r.SlotID, r.Path)
}

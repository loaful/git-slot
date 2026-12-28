package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/loaful/git-slot/internal/config"
	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/lock"
	"github.com/loaful/git-slot/internal/registry"
	"github.com/loaful/git-slot/internal/sanitize"
	"github.com/loaful/git-slot/internal/slot"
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
				{Name: "new-branch", Kind: registry.FlagBool, Help: "only create a new branch: refuse branch_exists when a local branch, origin's namesake, or a worktree holding it exists; submodule origins are not asked for it, so each submodule's branch starts at the commit its parent records unless the submodule already has a local branch of that name"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "report the slot, start point, and per-submodule plan (materialize and anchor actions) the run would apply; change nothing"},
				wait,
				{Name: "timeout", Kind: registry.FlagDuration, Default: "2m", Help: "give up when the whole command (network included) takes longer"},
				{Name: "no-cd", Kind: registry.FlagBool, Help: "do not hand the slot's path to the `slot` shell function (GIT_SLOT_CD_FILE)"},
				noHooksFlag,
			},
			Guardrails: []string{
				"rerunning for a branch a slot already holds returns that slot with changed: false",
				"never hands out a slot that is busy, attached, or broken; a slot the user detached by hand stays theirs",
				"the branch is the local one when it exists, else a new one at origin/<branch> when origin has it (asked of origin now; --dry-run asks without fetching), else a new one at --from or origin's default branch (asked of origin; offline, the local origin/HEAD with warning stale_base_source; a refused login is remote_auth, exit 3); a new branch never tracks an upstream",
				"every success echoes start_point {ref, sha, source}; --wait bounds the wait for pool.lock and for the slot that holds the branch",
				"pool_full (exit 5) when max_slots slots exist and none is free",
				"data.attached is true once the slot's mark says attached, and data.lease names that occupancy: minted when a slot is attached, the same on every rerun for that occupancy, never minted by --dry-run; an error after the slot changed (exit 1, 5, or 7) still returns data, so attached says whether the slot is held",
				"--new-branch refuses branch_exists (exit 5, nothing changed) when the branch exists locally, at origin (asked now; offline, the local origin/<branch>), or in any worktree, checked before any slot, checkout, mark, or hook, again under pool.lock, and again (origin included, nothing fetched, then the worktrees) under the slot lock before the first write, and the worktrees once more right before the switch; a branch another process creates after those checks is refused at the switch, and an unborn checkout of it is refused when that last worktree read sees it (one started after that read is outside the guarantee); a slot assign created for it stays free (changed: true, data.attached false); without --new-branch, an existing branch is taken as it is",
				"active submodules (slot 0's config decides) are cloned into the slot and put on the same branch --no-track: the submodule's local branch, else its origin/<branch>, else created at the parent's recorded commit; kept when that branch contains the commit, fast-forwarded when behind; a diverged one (or a checked-out branch without the commit) is anchor_conflict and a changed one dirty (exit 5, nothing changed); a clean submodule on another branch is moved to it, one detached away from the recorded commit is refused; a submodule with no local copy (this slot's store or slot 0's) whose origin cannot be cloned (no access, unreachable) is skipped: exit 0, state uninitialized with skipped: true, no warning; any other failed clone or heal is submodules_incomplete (exit 7); rerunning retries either",
				"the text output names a submodule only when its HEAD is not the commit the parent records or it has changes, or it failed; data.submodules lists every one with head and gitlink",
				"a .gitmodules submodule name that is not a plain relative path is refused (precondition_failed) before any write",
				hookGuardrail("pre-create and post-create (only when it creates a slot), pre-assign, post-assign") + "; a failing post-create leaves the new slot free (hook_failed, exit 5)",
			},
			Examples: []string{"git-slot assign feat/login", "git-slot assign fix/crash --from v2.3.1", "git-slot assign feat/login --dry-run --json"},
			Run:      runAssign, Text: textAssign,
			CdTarget: func(d any) string { return d.(slot.AssignResult).Path },
		},
		{
			Path: []string{"park"}, Summary: "release a slot back to free: deliver its work (the default) or abandon it with --discard",
			Mutating: true, Idempotent: true,
			Args: []registry.Arg{{Name: "target", Kind: sanitize.Target, Required: true, Help: "a slot (3, slot-03) or the branch a slot holds"}},
			Flags: []registry.Flag{
				{Name: "discard", Kind: registry.FlagBool, Help: "abandon: drop the slot's changes and unpushed commits (ignored files stay); needs --confirm"},
				{Name: "confirm", Kind: registry.FlagString, Input: sanitize.Slot, Help: "with --discard, repeat the slot the target resolves to (3, slot-03); -y/--yes does not"},
				{Name: "lease", Kind: registry.FlagString, Input: sanitize.Lease, Help: "park only the occupancy assign returned this lease for; another occupancy, or a free slot, is lease_mismatch"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "report the plan (members, release targets, delivery, paths an abandon discards) or the refusal; change nothing and fetch nothing"},
				wait,
				{Name: "timeout", Kind: registry.FlagDuration, Default: "2m", Help: "give up when the whole command (network included) takes longer"},
				noHooksFlag,
			},
			Confirm: &registry.Confirm{Flag: "confirm", Target: "target", When: "discard", Resolved: "the slot <target> resolves to (a branch confirms by its slot)"},
			Guardrails: []string{
				"parking a free slot reports changed: false; slot 0, a busy one (resource_locked after --wait), and a broken one (slot_not_free) are refused, except a slot broken only by the branches its members are on",
				"a slot whose branch was changed with git instead of assign is released all the same: a submodule on another branch, or detached, is judged like any other while it is at the commit the parent records (upstream_default does not stop a park either), but one at another commit is refused (slot_not_free, slot_broken with --lease), and so is one that keeps, on a branch it left, commits no origin has (unpushed_commits, with those branches in details.members[].left_behind)",
				"--discard also releases a slot broken by gitlink_not_in_branch",
				"--dry-run fetches nothing: a commit R' records that this slot's store of the submodule lacks is read in slot 0's; when neither has it, the dry run refuses unpushed_commits, says that it cannot tell, and error.next_action fetches it",
				"a refusal's message is one line for the slot: what is in the way, and the members it is in (at most 3 named); details lists each of them once, and error.next_action is set when one command settles them all",
				"before touching any worktree or branch, it fetches origin's default tip R' (and, for each submodule that is not already at the commit R' records or whose origin is not known to have that commit, its origin branches and that commit) and checks the whole slot: every member (parent and initialized submodule) clean with no operation in progress, and each member's commits on an origin ref, inside the commit it is released at (for a submodule, only when that submodule's origin has that commit), or squash-merged there byte for byte (exactly one merge base with that commit, a non-empty net change since it, and the identical entry, mode and content or absence, at every path that change touched; whitespace counts, a directory is not a file's absence, and no attribute, merge driver, replace ref, or graft is read, nor a partial clone's missing object fetched: one missing refuses); what R' records for each submodule is read the same way, and when local replace refs or grafts make R' show other gitlinks, park refuses precondition_failed; a submodule is also refused when origin is not proven to have the commit it would be released at, however published its tip is; otherwise dirty or unpushed_commits (exit 5) names each member and its commits, and no worktree, branch, or mark changes",
				"then it detaches every submodule at the commit R' records and the parent at R', deletes each member's branch only while it is still at the checked tip, and marks the slot free; data.released is true once the mark is free, also on exit 7",
				"--lease <L> is compared with the slot's mark under the slot lock before any fetch, hook, or write, and again after the pre-park hooks: a slot released, reassigned, removed and recreated, or free since is lease_mismatch (exit 5, nothing changed, no post-park hook); a slot under the lease that is too broken to release is slot_broken (exit 5); the lease survives branch switches inside the slot, and a match applies the ordinary park rules",
				"--discard --confirm <slot> first drops untracked files and then tracked changes in every member (git clean -fd, never -x, under the ignore rules the plan saw, then git restore: ignored files such as build caches stay, and a file the restored .gitignore stops ignoring is kept and named in a warning), then releases the same way, dropping unpushed commits; without --confirm it exits 2 listing every path it would discard",
				"a submodule R' no longer declares keeps its directory, reported as orphan_dir in ls; cleanliness checks skip it",
				"in a repository with no origin remote configured, R' is the tip of the branch slot 0 has checked out (start_point.source slot0; an unborn or detached slot 0 is base_unset): a member's commits count as delivered only when R' (for a submodule, the commit R' records) contains them or holds them by the exact rule, never because a tracking ref or a submodule's own origin reaches them; a submodule's R' commit must be reachable from a branch, tag, or remote-tracking ref in slot 0's store of it; the slot is detached at R' and marked free, and every member's branch ref is kept; slot 0's branch is read again (original objects only) after the slot is marked free, and one that no longer contains R' restores the mark, switches the slot back, and refuses plan_changed (exit 5); a configured origin that does not answer keeps the offline rules",
				"a switch that would overwrite an ignored file refuses (git_failed) and switches back what moved",
				hookGuardrail("pre-park, post-park") + "; --confirm is checked before any hook runs",
			},
			Examples: []string{"git-slot park feat/login", "git-slot park 3 --dry-run", "git-slot park feat/login --discard --confirm 3"},
			Run:      runPark, Text: textPark,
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
				"an attached slot's submodules[] lists only the initialized submodules whose HEAD is not the commit the parent records (moved) or that have changes (dirty); an uninitialized one never makes a slot broken",
				"a submodule clone that a cancelled assign stopped before its fetch ended (HEAD still git clone's refs/heads/.invalid placeholder, no ref, nothing staged) is interrupted_clone; it leaves a free slot free, and the next assign that takes the slot finishes the clone; in an attached slot it is broken until assign of the slot's branch finishes it. Any other submodule whose HEAD names no commit (an orphan branch, or a store that keeps refs or staged files) is unborn_head (broken), and git-slot does not touch it",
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
				noHooksFlag,
			},
			Confirm: &registry.Confirm{Flag: "confirm", Target: "slot"},
			Guardrails: []string{
				"only a free slot (detached, clean, nothing stranded) goes, through git's non-force worktree remove",
				"its ignored files (build caches) go with it",
				"a slot with submodules goes too: its submodule directories (active or not) are emptied and its module stores deleted, after proving each holds nothing that exists only there: no change, staged blob, or operation (dirty), no local branch, and no HEAD, tag, or other ref at a commit neither a remote-tracking ref nor slot 0 reaches (precondition_failed); a tag whose exact object origin or slot 0 has under the same name holds nothing",
				"refuses (precondition_failed) a slot directory that is a symlink, resolves outside the pool, or whose .git is not its own, and any submodule path through a symlink",
				"refuses (precondition_failed) a submodule directory the slot never cloned (active or not) that holds any file, since git tracks nothing there; an empty one goes",
				hookGuardrail("pre-remove, post-remove (run from slot 0)"),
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

func withTimeout(env *registry.Env, in registry.Input) (context.Context, context.CancelFunc) {
	base := env.Context()
	if d := in.Duration("timeout"); d > 0 {
		return context.WithTimeout(base, d)
	}
	return context.WithCancel(base)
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
	ctx, cancel := withTimeout(env, in)
	defer cancel()
	repo, err := openRepo(ctx, env)
	if err != nil {
		return registry.Result{}, err
	}
	hc, err := loadHookContext(env, repo)
	if err != nil {
		return registry.Result{}, err
	}
	hooks, err := verifyHooks(env, in, hc, "assign")
	if err != nil {
		return registry.Result{}, err
	}
	defer hooks.Close()
	req := slot.AssignRequest{
		Branch: in.Arg("branch"), From: in.Str("from"), Slot: slotFlag(in), NewBranch: in.Bool("new-branch"),
		DryRun: in.Bool("dry-run"), Wait: in.Duration("wait"), MaxSlots: hc.cfg.MaxSlots,
	}
	failed := func(err error) (registry.Result, error) { return registry.Result{LogPath: hooks.LogPath()}, err }
	if hooks.Has(config.PreCreate) || hooks.Has(config.PreAssign) {
		pre, err := preflight(func(gate func(slot.AssignPlan) error) error {
			r := req
			r.Gate = gate
			_, _, err := repo.Assign(ctx, r)
			return err
		})
		if err != nil {
			return failed(err)
		}
		if pre.CreatedSlot {
			if err := hooks.Run(ctx, assignEvent(config.PreCreate, repo.Main, pre, pre)); err != nil {
				return failed(err)
			}
		}
		if err := hooks.Run(ctx, assignEvent(config.PreAssign, repo.Main, pre, pre)); err != nil {
			return failed(err)
		}
		req.Gate = func(now slot.AssignPlan) error {
			if !slot.SamePlan(pre, now) {
				return planChanged(now.SlotID, pre, now)
			}
			return nil
		}
	}
	if hooks.Has(config.PostCreate) {
		req.Created = assignCreated(ctx, hooks, repo.Main)
	}
	res, warnings, err := repo.Assign(ctx, req)
	if err != nil {
		if res.Attached || envelope.As(err).Changed {
			// The slot changed: data says whether it is attached.
			return registry.Result{Data: res, Warnings: warnings, Incomplete: true, LogPath: hooks.LogPath()}, err
		}
		return failed(err)
	}
	out := registry.Result{Data: res, Warnings: warnings}
	if err := hooks.Run(ctx, assignEvent(config.PostAssign, repo.Main, res.AssignPlan, res)); err != nil {
		out.LogPath = hooks.LogPath()
		out.Incomplete = true
		return out, postFailed(err, res.Changed)
	}
	out.LogPath = hooks.LogPath()
	var missing []string
	for _, sm := range res.Submodules {
		// A skipped submodule (no local copy, origin refused or did not
		// answer) is left out on purpose: data still lists it, but it does
		// not make the assign incomplete.
		if (sm.State == slot.SubUninitialized && !sm.Skipped) || sm.State == slot.SubUnanchored {
			missing = append(missing, sm.Path)
		}
	}
	if n := len(missing); n > 0 {
		// The slot holds the branch; the clones (or heals) that failed are
		// what is missing (exit 7), and rerunning assign retries them.
		out.Incomplete = true
		e := envelope.New(envelope.CodeSubmodulesIncomplete, "%s holds %s, but %d active submodule(s) could not be cloned or checked out: %s", res.SlotID, res.Branch, n, strings.Join(missing, ", ")).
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
		if line := assignedSubLine(sm); line != "" {
			b.WriteString("  " + sm.Path + ": " + line + "\n")
		}
	}
	return b.String()
}

// assignedSubLine is what assign's text says about one submodule: nothing
// when it sits at the commit its parent records and is clean (the parent's
// gitlink is the baseline), and nothing for an inactive or skipped one.
// It speaks only for a submodule whose HEAD moved away from the gitlink,
// one with changes, one left unanchored, or a clone that failed.
func assignedSubLine(sm slot.SubmoduleResult) string {
	switch sm.State {
	case slot.SubInactive:
		return ""
	case slot.SubUninitialized:
		if sm.Skipped {
			return ""
		}
		return "not cloned: " + sm.Reason
	case slot.SubUnanchored:
		return "unanchored: " + sm.Reason
	}
	var notes []string
	if sm.Head != "" && sm.Gitlink != "" && sm.Head != sm.Gitlink {
		notes = append(notes, "at "+short(sm.Head)+", not "+short(sm.Gitlink)+" as the parent records")
	}
	if sm.Dirty {
		notes = append(notes, "has changes")
	}
	if len(notes) == 0 {
		return ""
	}
	return strings.Join(notes, "; ")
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
	ctx := env.Context()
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
		for _, sm := range row.Submodules {
			fmt.Fprintf(&b, "         submodule %s: %s\n", sm.Path, driftText(sm))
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

// driftText says how a submodule differs from the commit its parent
// records.
func driftText(d slot.SubmoduleDrift) string {
	var notes []string
	if d.Moved {
		notes = append(notes, "at "+short(d.Head)+", not "+short(d.Gitlink)+" as the parent records")
	}
	if d.Dirty {
		notes = append(notes, "has changes")
	}
	return strings.Join(notes, "; ")
}

func runPath(env *registry.Env, in registry.Input) (registry.Result, error) {
	ctx := env.Context()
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

func runPark(env *registry.Env, in registry.Input) (registry.Result, error) {
	ctx, cancel := withTimeout(env, in)
	defer cancel()
	repo, err := openRepo(ctx, env)
	if err != nil {
		return registry.Result{}, err
	}
	hooks, err := openHooks(env, in, repo, "park")
	if err != nil {
		return registry.Result{}, err
	}
	defer hooks.Close()
	failed := func(err error) (registry.Result, error) { return registry.Result{LogPath: hooks.LogPath()}, err }
	confirm := parkConfirmation(env, in)
	req := slot.ParkRequest{
		Target: in.Arg("target"), Discard: in.Bool("discard"), DryRun: in.Bool("dry-run"), Wait: in.Duration("wait"), Lease: in.Str("lease"),
		Gate: func(p slot.ParkPlan, _ error) error { return confirm(p) },
	}
	if hooks.Has(config.PrePark) {
		type planned struct {
			plan    slot.ParkPlan
			refusal error
		}
		pre, err := preflight(func(gate func(planned) error) error {
			r := req
			r.Gate = func(p slot.ParkPlan, refusal error) error {
				if err := confirm(p); err != nil {
					return err
				}
				return gate(planned{p, refusal})
			}
			_, _, err := repo.Park(ctx, r)
			return err
		})
		if err == nil {
			err = pre.refusal
		}
		if err != nil {
			return failed(err)
		}
		ev, err := parkEvent(ctx, repo, config.PrePark, pre.plan, pre.plan)
		if err == nil {
			err = hooks.Run(ctx, ev)
		}
		if err != nil {
			return failed(err)
		}
		req.Gate = func(now slot.ParkPlan, _ error) error {
			if err := confirm(now); err != nil {
				return err
			}
			if !slot.SamePlan(pre.plan, now) {
				return planChanged(now.SlotID, pre.plan, now)
			}
			return nil
		}
	}
	res, warnings, err := repo.Park(ctx, req)
	if err != nil {
		if res.Released || envelope.As(err).Changed {
			// Released with a branch kept (exit 7), or changed before the
			// release: data.released says which.
			return registry.Result{Data: res, Warnings: warnings, Incomplete: true, LogPath: hooks.LogPath()}, err
		}
		return failed(err)
	}
	out := registry.Result{Data: res, Warnings: warnings}
	if hooks.Has(config.PostPark) {
		ev, err := parkEvent(ctx, repo, config.PostPark, res.ParkPlan, res)
		if err == nil {
			err = hooks.Run(ctx, ev)
		}
		out.LogPath = hooks.LogPath()
		if err != nil {
			out.Incomplete = true
			return out, postFailed(err, res.Changed)
		}
	}
	return out, nil
}

// parkConfirmation checks park's --confirm against the slot the plan
// names (a branch target confirms by its slot).
func parkConfirmation(env *registry.Env, in registry.Input) func(slot.ParkPlan) error {
	verb := env.Registry.Find("park")
	return func(p slot.ParkPlan) error {
		if e := verb.Confirmation(in, env.Dir, slot.ID(p.Slot)); e != nil {
			// Say everything an abandon loses: the paths it discards and
			// the commits that no origin has once the branches go.
			dropped := []map[string]any{}
			for _, m := range p.Members {
				if m.Delivered == "" && len(m.Unpushed) > 0 {
					dropped = append(dropped, map[string]any{"member": m.Path, "branch": m.Branch, "unpushed": m.Unpushed, "truncated": m.Truncated})
				}
			}
			d := e.Details.(map[string]any)
			d["paths"], d["commits"] = p.Discard, dropped
			return e
		}
		return nil
	}
}

func textPark(d any) string {
	r := d.(slot.ParkResult)
	var b strings.Builder
	switch {
	case !r.Changed:
		fmt.Fprintf(&b, "%s is already free\n", r.SlotID)
	case r.DryRun:
		fmt.Fprintf(&b, "would %s %s and release it at %s\n", r.Outcome, r.SlotID, short(r.StartPoint.SHA))
	default:
		fmt.Fprintf(&b, "%s: %s, released at %s\n", r.SlotID, r.Outcome, short(r.Head))
	}
	if r.Changed && r.StartPoint.Source == slot.SourceSlot0 {
		fmt.Fprintf(&b, "  no origin: released onto slot 0's %s, branches kept\n", strings.TrimPrefix(r.StartPoint.Ref, "refs/heads/"))
	}
	for _, m := range r.Members {
		if m.Path != "." && quietSubmodule(m) {
			continue
		}
		line := "  " + m.Path
		if m.Branch != "" {
			line += " (" + m.Branch + ")"
		}
		line += " -> " + short(m.Target)
		if m.Path != "." && m.Tip != m.Target && !m.Orphan {
			line += ", was at " + short(m.Tip)
		}
		if m.Delivered != "" {
			line += ", delivered: " + m.Delivered
		} else if len(m.Unpushed) > 0 {
			line += fmt.Sprintf(", %d unpushed commit(s) dropped", len(m.Unpushed))
		}
		if m.Orphan {
			line += ", orphan dir kept"
		}
		b.WriteString(line + "\n")
	}
	if len(r.Discard) > 0 {
		verb := "discarded"
		if r.DryRun {
			verb = "would discard"
		}
		fmt.Fprintf(&b, "%s: %s\n", verb, strings.Join(r.Discard, ", "))
	}
	return b.String()
}

// quietSubmodule: park's text leaves out a submodule whose tip already is
// the commit the parent records for it (the gitlink is the baseline), with
// nothing dropped and no orphan dir kept.
func quietSubmodule(m slot.ParkMember) bool {
	return m.Tip == m.Target && !m.Orphan && (m.Delivered != "" || len(m.Unpushed) == 0)
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// defaultTimeout bounds a verb that has no --timeout.
const defaultTimeout = 2 * time.Minute

func runRemove(env *registry.Env, in registry.Input) (registry.Result, error) {
	ctx, cancel := context.WithTimeout(env.Context(), defaultTimeout)
	defer cancel()
	repo, err := openRepo(ctx, env)
	if err != nil {
		return registry.Result{}, err
	}
	hooks, err := openHooks(env, in, repo, "remove")
	if err != nil {
		return registry.Result{}, err
	}
	defer hooks.Close()
	failed := func(err error) (registry.Result, error) { return registry.Result{LogPath: hooks.LogPath()}, err }
	n, _ := sanitize.SlotNumber(in.Arg("slot"))
	req := slot.RemoveRequest{Slot: n, DryRun: in.Bool("dry-run"), Wait: lock.DefaultWait}
	if hooks.Has(config.PreRemove) {
		pre, err := preflight(func(gate func(slot.RemovePlan) error) error {
			r := req
			r.Gate = gate
			_, err := repo.Remove(ctx, r)
			return err
		})
		if err == nil {
			err = hooks.Run(ctx, removeEvent(config.PreRemove, repo.Main, pre, pre))
		}
		if err != nil {
			return failed(err)
		}
		req.Gate = func(now slot.RemovePlan) error {
			if !slot.SamePlan(pre, now) {
				return planChanged(now.SlotID, pre, now)
			}
			return nil
		}
	}
	res, err := repo.Remove(ctx, req)
	if err != nil {
		return failed(err)
	}
	out := registry.Result{Data: res}
	if err := hooks.Run(ctx, removeEvent(config.PostRemove, repo.Main, res.RemovePlan, res)); err != nil {
		out.LogPath = hooks.LogPath()
		out.Incomplete = true
		return out, postFailed(err, res.Changed)
	}
	out.LogPath = hooks.LogPath()
	return out, nil
}

func textRemove(d any) string {
	r := d.(slot.RemoveResult)
	if r.DryRun {
		return fmt.Sprintf("would remove %s %s", r.SlotID, r.Path)
	}
	return fmt.Sprintf("removed %s %s", r.SlotID, r.Path)
}

// hookGuardrail is the hook line of a mutating verb's guardrails.
func hookGuardrail(phases string) string {
	return "runs hooks " + phases + ": every project hook it could run must be approved first (hook_unapproved, exit 6, nothing written); a failing pre-* hook is hook_rejected (exit 5, nothing written), a plan that changed before the lock is plan_changed (exit 5, retryable), a failing post-* hook after success is hook_failed (exit 7); hook output goes to meta.log_path; --dry-run and --no-hooks run none"
}

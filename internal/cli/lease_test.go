package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/git-slot/internal/envelope"
)

// The lease fence, exclusive create, and committed phase (goal OWL-37 07).
// Every case drives the CLI through the registry and reads only JSON, so it
// also runs against a build that predates these contracts and fails there
// at its behavioral assertion.

const (
	codeLeaseMismatch = envelope.Code("lease_mismatch")
	codeBranchExists  = envelope.Code("branch_exists")
)

// leaseOf is the lease a result reports, or "" (reported as an error).
func leaseOf(t *testing.T, d map[string]any) string {
	t.Helper()
	l, _ := d["lease"].(string)
	if len(l) != 32 {
		t.Errorf("result carries no 32-hex lease: %v", d["lease"])
	}
	return l
}

// orNone stands in for a lease a result lacked, so the case still reaches
// the park it is about.
func orNone(l string) string {
	if l == "" {
		return strings.Repeat("0", 32)
	}
	return l
}

// TestParkLeaseRefusesSuccessorOfSameSlotPathAndBranch: assign, park, then
// assign the same branch again hands out the same slot, path, and branch.
// Neither the slot id nor the branch name tells the two occupancies apart;
// the first one's lease does, and a park fenced on it changes nothing.
func TestParkLeaseRefusesSuccessorOfSameSlotPathAndBranch(t *testing.T) {
	w := newRepoWorld(t)
	first := data(t, w.do("assign", "epic/x"))
	stale := orNone(leaseOf(t, first))
	data(t, w.do("park", "epic/x"))
	second := data(t, w.do("assign", "epic/x"))
	if second["slot"] != first["slot"] || second["path"] != first["path"] || second["branch"] != first["branch"] || second["created_branch"] != true {
		t.Fatalf("fixture: the successor must reuse slot, path, and branch: %v then %v", first, second)
	}
	held := orNone(leaseOf(t, second))
	if held == stale {
		t.Errorf("the successor got the predecessor's lease %s", held)
	}
	before := w.snapshot(1, w.slot(1))

	e := wantError(t, w.do("park", "1", "--lease", stale), 5, codeLeaseMismatch)
	if d, _ := e["details"].(map[string]any); d == nil || d["state"] != "attached" || d["branch"] != "epic/x" {
		t.Fatalf("lease_mismatch details: %v", e)
	}
	if got := w.snapshot(1, w.slot(1)); got != before {
		t.Fatalf("a stale lease changed the slot:\n%s\nwant\n%s", got, before)
	}
	wantError(t, w.do("park", "epic/x", "--lease", stale, "--dry-run"), 5, codeLeaseMismatch)
	if row := rows(t, w.do("ls", "--fields", "slot,state,lease"))[0]; row["lease"] != held || row["state"] != "attached" {
		t.Fatalf("ls lease: %v, want %s", row, held)
	}

	res := data(t, w.do("park", "1", "--lease", held))
	if res["released"] != true || res["changed"] != true {
		t.Fatalf("park under the held lease: %v", res)
	}
	// The occupancy is over: the same lease no longer matches a free slot.
	wantError(t, w.do("park", "1", "--lease", held), 5, codeLeaseMismatch)
	if row := rows(t, w.do("ls"))[0]; row["state"] != "free" || row["lease"] != "" {
		t.Fatalf("after release: %v", row)
	}
}

// TestParkLeaseRefusedAfterRemoveAndRecreate: removing a free slot and
// assigning again recreates slot-01 at the same path; the old lease names
// nothing there.
func TestParkLeaseRefusedAfterRemoveAndRecreate(t *testing.T) {
	w := newRepoWorld(t)
	stale := orNone(leaseOf(t, data(t, w.do("assign", "epic/y"))))
	data(t, w.do("park", "epic/y"))
	data(t, w.do("remove", "1", "--confirm", "1"))
	again := data(t, w.do("assign", "epic/y"))
	if again["slot"] != float64(1) || again["created_slot"] != true {
		t.Fatalf("fixture: assign must recreate slot 1: %v", again)
	}
	before := w.snapshot(1, w.slot(1))
	wantError(t, w.do("park", "1", "--lease", stale), 5, codeLeaseMismatch)
	if got := w.snapshot(1, w.slot(1)); got != before {
		t.Fatalf("a stale lease changed the recreated slot:\n%s\nwant\n%s", got, before)
	}
	if res := data(t, w.do("park", "1", "--lease", orNone(leaseOf(t, again)))); res["released"] != true {
		t.Fatalf("the recreated slot's own lease: %v", res)
	}
}

// TestParkLeaseFollowsTheOccupancyAcrossBranchSwitches: the lead switches
// the slot to another branch (and detaches it); the lease still names the
// occupancy and releases it under the ordinary park rules.
func TestParkLeaseFollowsTheOccupancyAcrossBranchSwitches(t *testing.T) {
	w := newRepoWorld(t)
	held := orNone(leaseOf(t, data(t, w.do("assign", "epic/z"))))
	s := w.slot(1)
	w.git(s, "switch", "-q", "-c", "feat/slice")
	w.commit(s, "slice work")
	w.git(s, "push", "-q", "origin", "feat/slice")
	if row := rows(t, w.do("ls"))[0]; row["branch"] != "feat/slice" || row["lease"] != held {
		t.Fatalf("after the switch: %v, want lease %s", row, held)
	}
	// An idempotent assign of the branch the slot now holds keeps the lease.
	if again := data(t, w.do("assign", "feat/slice")); again["changed"] != false || again["lease"] != held || again["attached"] != true {
		t.Fatalf("idempotent assign: %v", again)
	}
	res := data(t, w.do("park", "1", "--lease", held))
	if res["released"] != true || res["branch"] != "feat/slice" {
		t.Fatalf("park after the switch: %v", res)
	}
	if b := w.git(s, "branch", "--show-current"); b != "" {
		t.Fatalf("the slot stayed on %q", b)
	}
}

// TestDetachedLeaseReleasesASlotTheUserDetached: a slot the lead detached
// by hand is still its occupancy.
func TestDetachedLeaseReleasesASlotTheUserDetached(t *testing.T) {
	w := newRepoWorld(t)
	held := orNone(leaseOf(t, data(t, w.do("assign", "epic/d"))))
	w.git(w.slot(1), "switch", "-q", "--detach")
	if row := rows(t, w.do("ls"))[0]; row["detached_by_user"] != true || row["lease"] != held {
		t.Fatalf("detached by user: %v", row)
	}
	wantError(t, w.do("park", "1", "--lease", strings.Repeat("ab", 16)), 5, codeLeaseMismatch)
	if res := data(t, w.do("park", "1", "--lease", held)); res["released"] != true {
		t.Fatalf("park of the detached slot: %v", res)
	}
}

// TestHookLeaseComparedAgainAfterPrePark: the pre-park hook runs outside
// the slot lock; when the occupancy changes while it runs, the park after
// it refuses lease_mismatch, changes nothing, and runs no post-park hook.
func TestHookLeaseComparedAgainAfterPrePark(t *testing.T) {
	w := newHookWorld(t)
	held := orNone(leaseOf(t, data(t, w.do("assign", "feat"))))
	other := "git-slot:attached lease=" + strings.Repeat("cd", 16)
	swap := fmt.Sprintf("git -C '%s' worktree unlock '%s' && git -C '%s' worktree lock --reason '%s' '%s'", w.repo, w.slot(1), w.repo, other, w.slot(1))
	w.project(hookLine("pre-park", "swap", swap), hookLine("post-park", "dump", w.cmd("post-park", 0)))
	w.approveAll()
	r := w.do("park", "1", "--lease", held)
	wantError(t, r, 5, codeLeaseMismatch)
	if m := envelopeOf(t, r); m["changed"] != false {
		t.Fatalf("lease_mismatch after the hook changed state: %v", m)
	}
	if _, err := os.Stat(filepath.Join(w.out, "post-park")); !os.IsNotExist(err) {
		t.Fatalf("a post-park hook ran after lease_mismatch: %v", err)
	}
	if b := w.git(w.slot(1), "branch", "--show-current"); b != "feat" || strings.TrimSpace(w.mark(1)) != other {
		t.Fatalf("the slot changed: branch %q mark %q", b, w.mark(1))
	}
}

// TestHookExit7ResultsCarryTheLeaseAndCommittedFlags: a failing post-assign
// or post-park hook exits 7 after the target state was committed; the data
// says so (attached, released) and carries the lease, which then releases
// the slot.
func TestHookExit7ResultsCarryTheLeaseAndCommittedFlags(t *testing.T) {
	w := newHookWorld(t)
	w.project(hookLine("post-assign", "dump", w.cmd("post-assign", 2)), hookLine("post-park", "dump", w.cmd("post-park", 4)))
	w.approveAll()
	r := w.do("assign", "feat")
	wantError(t, r, 7, envelope.CodeHookFailed)
	d, _ := envelopeOf(t, r)["data"].(map[string]any)
	if d == nil || d["attached"] != true || d["slot_id"] != "slot-01" {
		t.Fatalf("exit-7 assign data: %v", d)
	}
	held := orNone(leaseOf(t, d))
	r = w.do("park", "1", "--lease", held)
	wantError(t, r, 7, envelope.CodeHookFailed)
	d, _ = envelopeOf(t, r)["data"].(map[string]any)
	if d == nil || d["released"] != true || d["changed"] != true {
		t.Fatalf("exit-7 park data: %v", d)
	}
	if row := rows(t, w.do("ls"))[0]; row["state"] != "free" {
		t.Fatalf("the slot is released: %v", row)
	}
}

// TestHookChangedAssignErrorReturnsItsData: a post-create hook failure
// leaves a new slot free (exit 5, changed: true); the data names that slot
// and says it is not attached, so the caller knows what changed.
func TestHookChangedAssignErrorReturnsItsData(t *testing.T) {
	w := newHookWorld(t)
	w.project(hookLine("post-create", "dump", w.cmd("post-create", 3)))
	w.approveAll()
	r := w.do("assign", "feat")
	wantError(t, r, 5, envelope.CodeHookFailed)
	m := envelopeOf(t, r)
	d, _ := m["data"].(map[string]any)
	if m["changed"] != true || d == nil || d["attached"] != false || d["slot_id"] != "slot-01" || d["lease"] != "" {
		t.Fatalf("changed assign error: %v", m)
	}
	if row := rows(t, w.do("ls"))[0]; row["state"] != "free" {
		t.Fatalf("the new slot stays free: %v", row)
	}
}

// poolState is what a refused --new-branch must leave as it was: every
// ref, the worktree list, and the pool directory.
func (w *repoWorld) poolState() string {
	w.t.Helper()
	entries, _ := os.ReadDir(filepath.Join(w.root, "repo.slots"))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return w.git(w.repo, "for-each-ref", "--format=%(refname) %(objectname)") + "\n" +
		w.git(w.repo, "worktree", "list", "--porcelain") + "\npool=" + strings.Join(names, ",")
}

// TestPlainNewBranchRefusesAnyExistingBranch: --new-branch creates only a
// branch that exists nowhere: not locally, not at origin, not held by a
// worktree (a slot, or slot 0). Each refusal is branch_exists with nothing
// changed, in a dry run too, and no pre-assign hook runs.
func TestPlainNewBranchRefusesAnyExistingBranch(t *testing.T) {
	w := newHookWorld(t)
	w.user(hookLine("pre-assign", "dump", w.cmd("pre-assign", 0)), hookLine("pre-create", "dump", w.cmd("pre-create", 0)))
	held := data(t, w.do("assign", "held"))
	w.git(w.repo, "branch", "local", "origin/main")
	w.git(w.repo, "push", "-q", "origin", "main:refs/heads/remote-only")
	_ = os.RemoveAll(w.out)
	for _, tc := range []struct{ branch, reason string }{
		{"local", "branch"},
		{"remote-only", "origin_branch"},
		{"held", "holder"},
		{"main", "holder"},
	} {
		before := w.poolState()
		for _, args := range [][]string{{"assign", tc.branch, "--new-branch"}, {"assign", tc.branch, "--new-branch", "--dry-run"}} {
			r := w.do(args...)
			e := wantError(t, r, 5, codeBranchExists)
			if d, _ := e["details"].(map[string]any); d == nil || d["reason"] != tc.reason || d["branch"] != tc.branch {
				t.Errorf("%v: details %v, want reason %s", args, e["details"], tc.reason)
			}
			if envelopeOf(t, r)["changed"] != false {
				t.Errorf("%v reported a change", args)
			}
			if got := w.poolState(); got != before {
				t.Fatalf("%v changed the repository:\n%s\nwant\n%s", args, got, before)
			}
		}
	}
	if _, err := os.Stat(w.out); !os.IsNotExist(err) {
		t.Fatalf("a hook ran before branch_exists: %v", err)
	}
	// The idempotent path still works without the flag, and a new name
	// with it.
	if again := data(t, w.do("assign", "held")); again["changed"] != false || again["lease"] != held["lease"] {
		t.Fatalf("plain assign of the held branch: %v", again)
	}
	fresh := data(t, w.do("assign", "brand-new", "--new-branch"))
	if fresh["created_branch"] != true || fresh["attached"] != true || fresh["slot"] != float64(2) {
		t.Fatalf("--new-branch of a new name: %v", fresh)
	}
}

// TestPlainVersionPublishesCapabilities: a caller gates on capabilities,
// never on the version string (a local build reports 0.1.0-dev).
func TestPlainVersionPublishesCapabilities(t *testing.T) {
	d := data(t, newWorld(t).run(Build(), "version", "--json"))
	got := map[string]bool{}
	caps, _ := d["capabilities"].([]any)
	for _, c := range caps {
		s, _ := c.(string)
		got[s] = true
	}
	for _, want := range []string{"lease_fence", "exclusive_assign", "committed_phase"} {
		if !got[want] {
			t.Errorf("capability %s missing: %v", want, d["capabilities"])
		}
	}
}

// TestHookNewBranchNamesakeAppearingLateIsNeverFetched: origin gains the
// namesake while the pre-assign hook runs. The assign after the hook
// refuses branch_exists without fetching it into refs/remotes, and --from
// naming the same commit does not mask it.
func TestHookNewBranchNamesakeAppearingLateIsNeverFetched(t *testing.T) {
	w := newHookWorld(t)
	// Pushed from another clone, so the repository records no tracking ref.
	other := filepath.Join(w.root, "other")
	w.git(w.root, "clone", "-q", w.origin, other)
	w.user(hookLine("pre-assign", "publish", fmt.Sprintf("git -C '%s' push -q origin main:refs/heads/late", other)))
	r := w.do("assign", "late", "--new-branch", "--from", "main")
	e := wantError(t, r, 5, codeBranchExists)
	if d, _ := e["details"].(map[string]any); d == nil || d["reason"] != "origin_branch" {
		t.Fatalf("details: %v", e["details"])
	}
	if m := envelopeOf(t, r); m["changed"] != false {
		t.Fatalf("a refused --new-branch changed state: %v", m)
	}
	if refs := w.git(w.repo, "for-each-ref", "refs/remotes/origin/late", "refs/heads/late"); refs != "" {
		t.Fatalf("the refusal left refs: %s", refs)
	}
	if _, err := os.Stat(filepath.Join(w.root, "repo.slots")); !os.IsNotExist(err) {
		t.Fatalf("the refusal created the pool: %v", err)
	}
}

// TestPlainNewBranchIgnoresAStaleTrackingRef: origin deleted the branch,
// but the local refs/remotes/origin/<b> was never pruned. Origin answers,
// so the stale ref does not make the name taken.
func TestPlainNewBranchIgnoresAStaleTrackingRef(t *testing.T) {
	w := newRepoWorld(t)
	w.git(w.repo, "push", "-q", "origin", "main:refs/heads/recycled")
	w.git(w.repo, "fetch", "-q", "origin")
	other := filepath.Join(w.root, "other")
	w.git(w.root, "clone", "-q", w.origin, other)
	w.git(other, "push", "-q", "origin", ":refs/heads/recycled")
	if w.git(w.repo, "for-each-ref", "refs/remotes/origin/recycled") == "" {
		t.Fatal("fixture: the tracking ref must stay")
	}
	res := data(t, w.do("assign", "recycled", "--new-branch"))
	if res["created_branch"] != true || res["attached"] != true {
		t.Fatalf("assign of a name origin no longer has: %v", res)
	}
	if sp, _ := res["start_point"].(map[string]any); sp == nil || sp["source"] != "remote" {
		t.Fatalf("start point: %v", res["start_point"])
	}
}

// TestHookNewBranchCreatedAfterTheChecksLeavesAFreeSlot: another process
// creates the branch after every check passed (here a post-create hook).
// The switch refuses it as branch_exists; the slot assign created stays
// free, and the result says so (changed: true, attached: false).
func TestHookNewBranchCreatedAfterTheChecksLeavesAFreeSlot(t *testing.T) {
	w := newHookWorld(t)
	w.user(hookLine("post-create", "race", fmt.Sprintf("git -C '%s' branch racer main", w.repo)))
	r := w.do("assign", "racer", "--new-branch")
	wantError(t, r, 5, codeBranchExists)
	m := envelopeOf(t, r)
	d, _ := m["data"].(map[string]any)
	if m["changed"] != true || d == nil || d["attached"] != false || d["created_slot"] != true || d["slot_id"] != "slot-01" {
		t.Fatalf("late conflict: %v", m)
	}
	if row := rows(t, w.do("ls"))[0]; row["state"] != "free" {
		t.Fatalf("the slot assign created: %v", row)
	}
	if b := w.git(w.repo, "rev-parse", "racer"); b != w.git(w.repo, "rev-parse", "main") {
		t.Fatalf("the other process's branch moved: %s", b)
	}
}

// TestHookNewBranchUnbornHolderAppearingLateIsRefused: another worktree
// starts an unborn branch of the same name while origin is asked (here an
// upload-pack wrapper, on origin's second query) or after the slot exists
// (a post-create hook). git switch -c would not refuse it, so assign reads
// the holders again: before any write (nothing changed), and right before
// the switch (the slot it created stays free).
func TestHookNewBranchUnbornHolderAppearingLateIsRefused(t *testing.T) {
	setup := func(t *testing.T) (*hookWorld, string) {
		w := newHookWorld(t)
		ext := filepath.Join(w.root, "ext")
		w.git(w.repo, "worktree", "add", "-q", "--detach", ext)
		return w, ext
	}
	holders := func(w *hookWorld, b string) int {
		n := 0
		for _, line := range strings.Split(w.git(w.repo, "worktree", "list", "--porcelain"), "\n") {
			if line == "branch refs/heads/"+b {
				n++
			}
		}
		return n
	}
	t.Run("while origin is asked", func(t *testing.T) {
		w, ext := setup(t)
		count := filepath.Join(w.root, "asked")
		wrapper := filepath.Join(w.root, "upload-pack")
		script := fmt.Sprintf("#!/bin/sh\necho >> '%s'\nif [ \"$(wc -l < '%s')\" -eq 2 ]; then env -u GIT_DIR -u GIT_WORK_TREE git -C '%s' switch -q --orphan late; fi\nexec git-upload-pack \"$@\"\n", count, count, ext)
		if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		w.git(w.repo, "config", "remote.origin.uploadpack", wrapper)
		r := w.do("assign", "late", "--new-branch", "--from", "HEAD")
		e := wantError(t, r, 5, codeBranchExists)
		if d, _ := e["details"].(map[string]any); d == nil || d["reason"] != "holder" {
			t.Fatalf("details: %v", e["details"])
		}
		if m := envelopeOf(t, r); m["changed"] != false {
			t.Fatalf("changed: %v", m)
		}
		if _, err := os.Stat(filepath.Join(w.root, "repo.slots")); !os.IsNotExist(err) {
			t.Fatalf("the refusal created the pool: %v", err)
		}
		if n := holders(w, "late"); n != 1 {
			t.Fatalf("%d worktrees hold late", n)
		}
	})
	t.Run("after the slot exists", func(t *testing.T) {
		w, ext := setup(t)
		w.user(hookLine("post-create", "race", fmt.Sprintf("git -C '%s' switch -q --orphan late", ext)))
		r := w.do("assign", "late", "--new-branch")
		wantError(t, r, 5, codeBranchExists)
		m := envelopeOf(t, r)
		if d, _ := m["data"].(map[string]any); m["changed"] != true || d == nil || d["attached"] != false {
			t.Fatalf("late holder: %v", m)
		}
		if row := rows(t, w.do("ls"))[0]; row["state"] != "free" {
			t.Fatalf("slot: %v", row)
		}
		if n := holders(w, "late"); n != 1 {
			t.Fatalf("%d worktrees hold late", n)
		}
	})
}

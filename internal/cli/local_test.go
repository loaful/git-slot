package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/git-slot/internal/envelope"
)

// Local release (goal OWL-37 07): in a repository with no origin remote,
// park releases onto the branch slot 0 has checked out and keeps every
// branch ref; a configured origin that does not answer keeps the offline
// rules.

// newLocalWorld is a repoWorld whose repository has no origin remote and a
// slot holding feat, assigned from slot 0's main.
func newLocalWorld(t *testing.T) *repoWorld {
	t.Helper()
	w := newRepoWorld(t)
	w.git(w.repo, "remote", "remove", "origin")
	data(t, w.do("assign", "feat", "--from", "main"))
	return w
}

// TestParkLocalReleasesMergedWorkAndKeepsRefs: work merged into slot 0's
// main (a merge commit, or a squash with the same content) is delivered;
// the slot is detached at main's tip and marked free, and feat stays.
func TestParkLocalReleasesMergedWorkAndKeepsRefs(t *testing.T) {
	for _, how := range []string{"merge", "squash"} {
		t.Run(how, func(t *testing.T) {
			w := newLocalWorld(t)
			tip := w.commitFiles(w.slot(1), "feature", map[string]string{"f.txt": "f\n"})
			if how == "merge" {
				w.git(w.repo, "merge", "-q", "--no-ff", "-m", "merge feat", "feat")
			} else {
				w.git(w.repo, "merge", "-q", "--squash", "feat")
				w.git(w.repo, "commit", "-q", "-m", "squash feat")
			}
			main := w.git(w.repo, "rev-parse", "main")
			res := data(t, w.do("park", "feat"))
			sp, _ := res["start_point"].(map[string]any)
			if res["released"] != true || res["head"] != main || sp == nil || sp["source"] != "slot0" || sp["ref"] != "refs/heads/main" || sp["sha"] != main {
				t.Fatalf("local release: %v", res)
			}
			if got := w.git(w.repo, "rev-parse", "refs/heads/feat"); got != tip {
				t.Fatalf("feat was not kept at its tip: %s", got)
			}
			if got := w.git(w.slot(1), "rev-parse", "HEAD"); got != main {
				t.Fatalf("slot head %s, want %s", got, main)
			}
			if row := rows(t, w.do("ls"))[0]; row["state"] != "free" {
				t.Fatalf("slot: %v", row)
			}
			if strings.TrimSpace(w.mark(1)) != "git-slot:free" {
				t.Fatalf("mark: %q", w.mark(1))
			}
			// The kept ref does not stop the slot from taking it again.
			if again := data(t, w.do("assign", "feat")); again["head"] != tip {
				t.Fatalf("reassign of the kept branch: %v", again)
			}
		})
	}
}

// TestParkLocalRefusesWhatIsNotDelivered: unmerged work, a dirty slot, and
// a slot 0 that is detached or unborn are refused, and nothing changes.
func TestParkLocalRefusesWhatIsNotDelivered(t *testing.T) {
	t.Run("unmerged", func(t *testing.T) {
		w := newLocalWorld(t)
		w.commitFiles(w.slot(1), "feature", map[string]string{"f.txt": "f\n"})
		w.wantKept(t, "feat")
	})
	t.Run("dirty", func(t *testing.T) {
		w := newLocalWorld(t)
		writeExact(t, filepath.Join(w.slot(1), "wip.txt"), "wip\n")
		before := w.snapshot(1, w.slot(1))
		wantError(t, w.do("park", "feat"), 5, envelope.CodeDirty)
		if got := w.snapshot(1, w.slot(1)); got != before {
			t.Fatalf("a refused park changed the slot:\n%s", got)
		}
	})
	for name, prep := range map[string][]string{
		"detached slot 0": {"switch", "-q", "--detach", "main"},
		"unborn slot 0":   {"switch", "-q", "--orphan", "fresh"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newLocalWorld(t)
			w.git(w.repo, prep...)
			before := w.snapshot(1, w.slot(1))
			e := wantError(t, w.do("park", "feat"), 5, envelope.CodeBaseUnset)
			if e["next_action"] == nil {
				t.Fatalf("base_unset without next_action: %v", e)
			}
			if got := w.snapshot(1, w.slot(1)); got != before {
				t.Fatalf("a refused park changed the slot:\n%s", got)
			}
		})
	}
}

// TestHookParkLocalBaseMovedBackSwitchesTheSlotBack: slot 0's main is
// moved back past the merge while park runs (a post-checkout hook fires
// on park's detach). Park switches the slot back to feat and refuses
// plan_changed: the slot keeps its branch, lease, and work.
func TestHookParkLocalBaseMovedBackSwitchesTheSlotBack(t *testing.T) {
	w := newLocalWorld(t)
	lease := w.mark(1)
	before := w.git(w.repo, "rev-parse", "main")
	tip := w.commitFiles(w.slot(1), "feature", map[string]string{"f.txt": "f\n"})
	w.git(w.repo, "merge", "-q", "--no-ff", "-m", "merge feat", "feat")
	once := filepath.Join(w.root, "fired")
	hook := filepath.Join(w.repo, ".git", "hooks", "post-checkout")
	writeExact(t, hook, fmt.Sprintf("#!/bin/sh\n[ -e '%s' ] && exit 0\n: > '%s'\ngit update-ref refs/heads/main %s\n", once, once, before))
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	r := w.do("park", "feat")
	wantError(t, r, 5, envelope.CodePlanChanged)
	if m := envelopeOf(t, r); m["changed"] == true {
		t.Fatalf("a switched-back park says it changed the slot: %v", m)
	}
	if b := w.git(w.slot(1), "branch", "--show-current"); b != "feat" {
		t.Fatalf("slot on %q, want feat", b)
	}
	if got := w.git(w.slot(1), "rev-parse", "HEAD"); got != tip {
		t.Fatalf("slot head %s, want %s", got, tip)
	}
	if w.mark(1) != lease {
		t.Fatalf("mark %q, want %q", w.mark(1), lease)
	}
	if row := rows(t, w.do("ls"))[0]; row["state"] != "attached" || row["branch"] != "feat" {
		t.Fatalf("slot: %v", row)
	}
}

// TestParkOfflineOriginKeepsTheRemoteRules: a configured origin that does
// not answer is not "no origin": park releases at the local origin/HEAD
// with stale_base_source and deletes the branch as before.
func TestParkOfflineOriginKeepsTheRemoteRules(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "feat"))
	tip := w.git(w.repo, "rev-parse", "origin/main")
	w.git(w.repo, "remote", "set-url", "origin", filepath.Join(w.root, "gone.git"))
	m := wantOK(t, w.do("park", "feat"))
	res := m["data"].(map[string]any)
	sp := res["start_point"].(map[string]any)
	if sp["source"] != "local" || sp["sha"] != tip || fmt.Sprint(m["warnings"]) != "[stale_base_source]" {
		t.Fatalf("offline park: %v warnings %v", res, m["warnings"])
	}
	if refs := w.git(w.repo, "for-each-ref", "refs/heads/feat"); refs != "" {
		t.Fatalf("offline park kept the branch: %s", refs)
	}
}

// TestSubmoduleParkLocalReleasesAtSlot0Gitlinks: with no parent origin,
// each submodule is released at the commit slot 0's main records, which a
// ref in slot 0's store of that submodule reaches.
func TestSubmoduleParkLocalReleasesAtSlot0Gitlinks(t *testing.T) {
	w := newSubWorld(t)
	w.git(w.repo, "remote", "remove", "origin")
	data(t, w.do("assign", "feat", "--from", "main"))
	res := data(t, w.do("park", "feat"))
	if res["released"] != true || res["start_point"].(map[string]any)["source"] != "slot0" {
		t.Fatalf("local release with submodules: %v", res)
	}
	want := w.git(w.repo, "rev-parse", "main:libs/a")
	if got := w.git(filepath.Join(w.slot(1), "libs", "a"), "rev-parse", "HEAD"); got != want {
		t.Fatalf("libs/a at %s, want %s", got, want)
	}
	if refs := w.git(filepath.Join(w.slot(1), "libs", "a"), "for-each-ref", "refs/heads/feat"); refs == "" {
		t.Fatal("the submodule branch was not kept")
	}
}

// TestPlainVersionPublishesLocalRelease: callers detect the features
// slices 2 and 3 add.
func TestPlainVersionPublishesLocalRelease(t *testing.T) {
	w := newRepoWorld(t)
	caps := fmt.Sprint(data(t, w.do("version"))["capabilities"])
	if caps != "[lease_fence exclusive_assign committed_phase exact_delivery local_release]" {
		t.Fatalf("capabilities: %s", caps)
	}
}

// TestParkLocalStaleTrackingRefProvesNothing: origin's config is gone but
// its tracking refs are left, one of them at feat's tip. With no origin,
// only slot 0's branch counts: feat is not in it, so park keeps the slot.
func TestParkLocalStaleTrackingRefProvesNothing(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "feat"))
	w.commitFiles(w.slot(1), "feature", map[string]string{"f.txt": "f\n"})
	w.git(w.slot(1), "push", "-q", "origin", "feat")
	w.git(w.repo, "config", "--remove-section", "remote.origin")
	if w.git(w.repo, "for-each-ref", "refs/remotes/origin/feat") == "" {
		t.Fatal("fixture: the tracking ref must stay")
	}
	w.wantKept(t, "feat")
}

// TestSubmoduleParkLocalRequiresTheRecordedGitlink: libs/b's work is on
// its own origin and the parent's topic is merged, but slot 0's main then
// went back to an older libs/b. Released at that gitlink, libs/b's work
// is not in it, so park keeps the slot.
func TestSubmoduleParkLocalRequiresTheRecordedGitlink(t *testing.T) {
	w := newSubWorld(t)
	w.git(w.repo, "config", "--remove-section", "remote.origin")
	data(t, w.do("assign", "feat", "--from", "main"))
	sub := filepath.Join(w.slot(1), "libs", "b")
	old := w.git(sub, "rev-parse", "HEAD")
	w.commitFiles(sub, "child work", map[string]string{"c.txt": "c\n"})
	w.git(sub, "push", "-q", "origin", "feat")
	w.git(w.slot(1), "add", "libs/b")
	w.commit(w.slot(1), "record libs/b")
	w.git(w.repo, "merge", "-q", "--no-ff", "-m", "merge feat", "feat")
	w.git(w.repo, "update-index", "--cacheinfo", "160000,"+old+",libs/b")
	w.commit(w.repo, "libs/b back")
	e := wantError(t, w.do("park", "feat"), 5, envelope.CodeUnpushedCommits)
	if !strings.Contains(fmt.Sprint(e["details"]), "libs/b") {
		t.Fatalf("unpushed_commits does not name libs/b: %v", e)
	}
	if b := w.git(w.slot(1), "branch", "--show-current"); b != "feat" {
		t.Fatalf("slot on %q", b)
	}
}

// TestHookParkLocalBaseAncestryReadsOriginalObjects: slot 0's main moves
// to a sibling that lacks the merge while park runs; a local replace ref
// makes that sibling look like a descendant of it. The recheck reads the
// original ancestry, so park switches the slot back.
func TestHookParkLocalBaseAncestryReadsOriginalObjects(t *testing.T) {
	w := newLocalWorld(t)
	w.commitFiles(w.slot(1), "feature", map[string]string{"f.txt": "f\n"})
	w.git(w.repo, "merge", "-q", "--no-ff", "-m", "merge feat", "feat")
	merged := w.git(w.repo, "rev-parse", "main")
	w.git(w.repo, "switch", "-q", "-c", "sibling", "main^1")
	sibling := w.commitFiles(w.repo, "sibling", map[string]string{"s.txt": "s\n"})
	w.git(w.repo, "switch", "-q", "-c", "synthetic", merged)
	synthetic := w.commitFiles(w.repo, "synthetic", map[string]string{"s.txt": "s\n"})
	w.git(w.repo, "switch", "-q", "main")
	w.git(w.repo, "replace", sibling, synthetic)
	once := filepath.Join(w.root, "fired")
	hook := filepath.Join(w.repo, ".git", "hooks", "post-checkout")
	writeExact(t, hook, fmt.Sprintf("#!/bin/sh\n[ -e '%s' ] && exit 0\n: > '%s'\ngit update-ref refs/heads/main %s\n", once, once, sibling))
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	wantError(t, w.do("park", "feat"), 5, envelope.CodePlanChanged)
	if b := w.git(w.slot(1), "branch", "--show-current"); b != "feat" {
		t.Fatalf("slot on %q, want feat", b)
	}
}

// TestParkLocalIgnoresARemoteNamedDifferently: a remote named Origin is
// not origin (remote names are case-sensitive), so park releases locally.
func TestParkLocalIgnoresARemoteNamedDifferently(t *testing.T) {
	w := newLocalWorld(t)
	w.git(w.repo, "remote", "add", "Origin", w.origin)
	w.commitFiles(w.slot(1), "feature", map[string]string{"f.txt": "f\n"})
	w.git(w.repo, "merge", "-q", "--no-ff", "-m", "merge feat", "feat")
	res := data(t, w.do("park", "feat"))
	if sp, _ := res["start_point"].(map[string]any); sp == nil || sp["source"] != "slot0" || res["released"] != true {
		t.Fatalf("park with only Origin: %v", res)
	}
}

// TestSubmoduleParkLocalOrphanDoesNotProveItself: libs/b holds a commit no
// ref outside the slot has, and slot 0's main no longer declares libs/b.
// With no origin, nothing retains that commit, so park keeps the slot.
func TestSubmoduleParkLocalOrphanDoesNotProveItself(t *testing.T) {
	w := newSubWorld(t)
	w.git(w.repo, "config", "--remove-section", "remote.origin")
	data(t, w.do("assign", "feat", "--from", "main"))
	sub := filepath.Join(w.slot(1), "libs", "b")
	w.commitFiles(sub, "local only", map[string]string{"u.txt": "u\n"})
	w.git(w.slot(1), "add", "libs/b")
	w.commit(w.slot(1), "record libs/b")
	w.git(w.repo, "merge", "-q", "--no-ff", "-m", "merge feat", "feat")
	w.git(w.repo, "rm", "-q", "-f", "libs/b")
	w.commit(w.repo, "drop libs/b")
	e := wantError(t, w.do("park", "feat"), 5, envelope.CodeUnpushedCommits)
	if !strings.Contains(fmt.Sprint(e["details"]), "libs/b") {
		t.Fatalf("unpushed_commits does not name libs/b: %v", e)
	}
	if b := w.git(w.slot(1), "branch", "--show-current"); b != "feat" {
		t.Fatalf("slot on %q", b)
	}
}

// TestHookParkLocalMarkWriteFailureNamesTheRecovery: the slot's admin dir
// turns read-only right after park detaches the parent, so neither the
// free mark nor the switch back can be written. Park says the slot
// changed, returns its data, and names the commands that finish putting
// it back; they work once the dir is writable.
func TestHookParkLocalMarkWriteFailureNamesTheRecovery(t *testing.T) {
	w := newLocalWorld(t)
	lease := w.mark(1)
	w.commitFiles(w.slot(1), "feature", map[string]string{"f.txt": "f\n"})
	w.git(w.repo, "merge", "-q", "--no-ff", "-m", "merge feat", "feat")
	admin := filepath.Join(w.repo, ".git", "worktrees", "slot-01")
	t.Cleanup(func() { _ = os.Chmod(admin, 0o755) })
	once := filepath.Join(w.root, "fired")
	hook := filepath.Join(w.repo, ".git", "hooks", "post-checkout")
	writeExact(t, hook, fmt.Sprintf("#!/bin/sh\n[ -e '%s' ] && exit 0\n: > '%s'\nchmod a-w '%s'\n", once, once, admin))
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	r := w.do("park", "feat")
	e := wantError(t, r, 1, envelope.CodeRollbackIncomplete)
	m := envelopeOf(t, r)
	if d, _ := m["data"].(map[string]any); m["changed"] != true || d == nil || d["released"] != false {
		t.Fatalf("a failed put-back: %v", m)
	}
	next, _ := e["next_action"].(string)
	if !strings.Contains(next, "switch --no-guess feat") {
		t.Fatalf("next_action: %q", next)
	}
	if err := os.Chmod(admin, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", next)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("next_action: %v\n%s", err, out)
	}
	if b := w.git(w.slot(1), "branch", "--show-current"); b != "feat" || w.mark(1) != lease {
		t.Fatalf("after recovery: branch %q mark %q", b, w.mark(1))
	}
}

// TestHookParkLocalRollbackKeepsAnAbsentLock: an attached slot whose
// worktree lock was removed by hand stays unlocked when park puts it back
// (slot 0 moved back while park ran).
func TestHookParkLocalRollbackKeepsAnAbsentLock(t *testing.T) {
	w := newLocalWorld(t)
	before := w.git(w.repo, "rev-parse", "main")
	w.commitFiles(w.slot(1), "feature", map[string]string{"f.txt": "f\n"})
	w.git(w.repo, "merge", "-q", "--no-ff", "-m", "merge feat", "feat")
	w.git(w.repo, "worktree", "unlock", w.slot(1))
	once := filepath.Join(w.root, "fired")
	hook := filepath.Join(w.repo, ".git", "hooks", "post-checkout")
	writeExact(t, hook, fmt.Sprintf("#!/bin/sh\n[ -e '%s' ] && exit 0\n: > '%s'\ngit update-ref refs/heads/main %s\n", once, once, before))
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	wantError(t, w.do("park", "feat"), 5, envelope.CodePlanChanged)
	if w.mark(1) != "<unlocked>" {
		t.Fatalf("lock after the put-back: %q", w.mark(1))
	}
	if b := w.git(w.slot(1), "branch", "--show-current"); b != "feat" {
		t.Fatalf("slot on %q", b)
	}
}

// TestHookSubmoduleParkLocalRecoveryNamesEveryMember: after park detaches
// the parent, both the parent's admin dir and libs/b's store turn
// read-only, so neither switches back. next_action names both, and
// running it once the dirs are writable puts every member back on feat.
func TestHookSubmoduleParkLocalRecoveryNamesEveryMember(t *testing.T) {
	w := newSubWorld(t)
	w.git(w.repo, "config", "--remove-section", "remote.origin")
	data(t, w.do("assign", "feat", "--from", "main"))
	lease := w.mark(1)
	w.commitFiles(w.slot(1), "feature", map[string]string{"f.txt": "f\n"})
	w.git(w.repo, "merge", "-q", "--no-ff", "-m", "merge feat", "feat")
	admin := filepath.Join(w.repo, ".git", "worktrees", "slot-01")
	sub := filepath.Join(w.slot(1), "libs", "b")
	store := w.git(sub, "rev-parse", "--absolute-git-dir")
	t.Cleanup(func() { _ = os.Chmod(admin, 0o755); _ = os.Chmod(store, 0o755) })
	once := filepath.Join(w.root, "fired")
	hook := filepath.Join(w.repo, ".git", "hooks", "post-checkout")
	writeExact(t, hook, fmt.Sprintf("#!/bin/sh\n[ -e '%s' ] && exit 0\n: > '%s'\nchmod a-w '%s' '%s'\n", once, once, admin, store))
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	r := w.do("park", "feat")
	e := wantError(t, r, 1, envelope.CodeRollbackIncomplete)
	if m := envelopeOf(t, r); m["changed"] != true {
		t.Fatalf("changed: %v", m)
	}
	next, _ := e["next_action"].(string)
	if !strings.Contains(next, "-C "+w.slot(1)+" switch --no-guess feat") || !strings.Contains(next, "-C "+sub+" switch --no-guess feat") {
		t.Fatalf("next_action does not finish both members: %q", next)
	}
	for _, d := range []string{admin, store} {
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("/bin/sh", "-c", next)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("next_action: %v\n%s", err, out)
	}
	for _, d := range []string{w.slot(1), sub} {
		if b := w.git(d, "branch", "--show-current"); b != "feat" {
			t.Fatalf("%s on %q after recovery", d, b)
		}
	}
	if w.mark(1) != lease {
		t.Fatalf("mark %q, want %q", w.mark(1), lease)
	}
}

package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/lock"
)

// memberDirs are the subWorld slot's members: the parent and its three
// initialized submodules, with the directory and path of each container.
func memberDirs(s string) []struct{ rel, dir, container, path string } {
	return []struct{ rel, dir, container, path string }{
		{".", s, "", ""},
		{"libs/a", filepath.Join(s, "libs/a"), s, "libs/a"},
		{"libs/b", filepath.Join(s, "libs/b"), s, "libs/b"},
		{"libs/a/deep/n", filepath.Join(s, "libs/a/deep/n"), filepath.Join(s, "libs/a"), "deep/n"},
	}
}

// snapshot is what park must leave untouched when it refuses: every
// member's HEAD, its local branches, its status, and the slot's mark.
func (w *repoWorld) snapshot(n int, dirs ...string) string {
	w.t.Helper()
	var b strings.Builder
	for _, d := range dirs {
		fmt.Fprintf(&b, "%s|%s|%s|%s\n", d, w.git(d, "rev-parse", "HEAD"), w.git(d, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/"),
			w.git(d, "status", "--porcelain", "--untracked-files=all"))
		fmt.Fprintf(&b, "%s branch=%s\n", d, w.git(d, "branch", "--show-current"))
	}
	return b.String() + "mark=" + w.mark(n)
}

// mergeAtOrigin merges origin's branch into origin's main with a merge
// commit, in a scratch clone, as a forge would.
func (w *repoWorld) mergeAtOrigin(branch string) string {
	w.t.Helper()
	clone := filepath.Join(w.root, "merger-"+strings.ReplaceAll(branch, "/", "-"))
	w.git(w.root, "clone", "-q", w.origin, clone)
	w.git(clone, "merge", "-q", "--no-ff", "-m", "merge "+branch, "origin/"+branch)
	w.git(clone, "push", "-q", "origin", "main")
	return w.git(clone, "rev-parse", "HEAD")
}

func TestParkDeliverMergedReleasesEveryMember(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	s := w.slot(1)
	a := filepath.Join(s, "libs/a")
	w.write(filepath.Join(a, "feature.txt"), "f\n")
	w.git(a, "add", ".")
	w.git(a, "commit", "-q", "-m", "a: feature")
	w.git(a, "push", "-q", "origin", "feat")
	w.git(s, "add", "libs/a")
	w.git(s, "commit", "-q", "-m", "bump a")
	w.git(s, "push", "-q", "origin", "feat")
	rPrime := w.mergeAtOrigin("feat")

	res := data(t, w.do("park", "feat"))
	if res["changed"] != true || res["outcome"] != "deliver" || res["slot"] != float64(1) || res["head"] != rPrime {
		t.Fatalf("park: %v", res)
	}
	if sp := res["start_point"].(map[string]any); sp["sha"] != rPrime || sp["source"] != "remote" {
		t.Fatalf("start_point: %v", sp)
	}
	for _, m := range memberDirs(s) {
		b, sha := w.head(m.dir)
		want := rPrime
		if m.container != "" {
			want = w.gitlink(m.container, "HEAD", m.path)
		}
		if b != "" || sha != want {
			t.Errorf("%s on %q at %s, want detached at %s", m.rel, b, sha, want)
		}
		if w.has(m.dir, "refs/heads/feat") {
			t.Errorf("%s kept branch feat (I4)", m.rel)
		}
	}
	if got := w.gitlink(s, "HEAD", "libs/a"); got != w.git(a, "rev-parse", "HEAD") {
		t.Fatalf("parent records libs/a at %s", got)
	}
	if mk := strings.TrimSpace(w.mark(1)); mk != "git-slot:free" {
		t.Fatalf("mark %q", mk)
	}
	if ls := rows2(t, w); ls["state"] != "free" || len(ls["problems"].([]any)) != 0 {
		t.Fatalf("parked slot: %v", ls)
	}
	again := data(t, w.do("park", "1"))
	if again["changed"] != false || again["state"] != "free" {
		t.Fatalf("parking a free slot: %v", again)
	}
	// The released slot is handed out again.
	if res := data(t, w.do("assign", "next")); res["slot"] != float64(1) {
		t.Fatalf("assign after park: %v", res)
	}
}

func (w *repoWorld) subWorld() *subWorld { return &subWorld{repoWorld: w} }

// TestParkSquashMergedParentIsDelivered: the branch was never pushed; its
// two commits reached origin's main as one squash commit after an
// unrelated commit. patch-id equivalence proves the delivery.
func TestParkSquashMergedParentIsDelivered(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "feat"))
	s := w.slot(1)
	sw := w.subWorld()
	sw.write(filepath.Join(s, "f.txt"), "one\n")
	w.git(s, "add", ".")
	w.git(s, "commit", "-q", "-m", "f one")
	sw.write(filepath.Join(s, "f.txt"), "one\ntwo\n")
	w.git(s, "commit", "-q", "-am", "f two")
	tip := w.git(s, "rev-parse", "HEAD")

	sw.write(filepath.Join(w.repo, "other.txt"), "x\n")
	w.git(w.repo, "add", ".")
	w.git(w.repo, "commit", "-q", "-m", "unrelated")
	w.git(w.repo, "merge", "-q", "--squash", "feat")
	w.git(w.repo, "commit", "-q", "-m", "squash feat")
	w.git(w.repo, "push", "-q", "origin", "main")
	if w.git(w.repo, "branch", "-r", "--list", "origin/feat") != "" {
		t.Fatal("fixture: feat must never reach origin")
	}

	res := data(t, w.do("park", "feat", "--dry-run"))
	if res["dry_run"] != true || res["changed"] != true {
		t.Fatalf("dry run: %v", res)
	}
	if b, _ := w.subWorld().head(s); b != "feat" {
		t.Fatalf("dry run moved the slot to %q", b)
	}
	res = data(t, w.do("park", "feat"))
	m := res["members"].([]any)[0].(map[string]any)
	if m["path"] != "." || m["delivered"] != "squash" || m["tip"] != tip {
		t.Fatalf("parent member: %v", m)
	}
	if w.subWorld().has(w.repo, "refs/heads/feat") {
		t.Fatal("feat survived a squash delivery")
	}
}

// TestSquashMergedSubmoduleIsDelivered: libs/b's commit never reached its
// origin; origin's main there holds a squash of it, and the parent's
// main records that squash commit. B for libs/b is G_R'(libs/b).
func TestSquashMergedSubmoduleIsDelivered(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	s := w.slot(1)
	b := filepath.Join(s, "libs/b")
	w.write(filepath.Join(b, "b.txt"), "two\nthree\n")
	w.git(b, "commit", "-q", "-am", "b three")
	w.git(s, "add", "libs/b")
	w.git(s, "commit", "-q", "-m", "bump b")
	w.git(s, "push", "-q", "origin", "feat")

	// Squash libs/b's feat into b's main, then record it in the parent.
	bc := filepath.Join(w.root, "b-squash")
	w.git(w.root, "clone", "-q", w.b, bc)
	w.git(bc, "fetch", "-q", b, "feat")
	w.write(filepath.Join(bc, "unrelated.txt"), "u\n")
	w.git(bc, "add", ".")
	w.git(bc, "commit", "-q", "-m", "unrelated")
	w.git(bc, "merge", "-q", "--squash", "FETCH_HEAD")
	w.git(bc, "commit", "-q", "-m", "squash b feat")
	w.git(bc, "push", "-q", "origin", "main")
	squash := w.git(bc, "rev-parse", "HEAD")
	pc := filepath.Join(w.root, "p-bump")
	w.git(w.root, "clone", "-q", w.origin, pc)
	w.git(pc, "update-index", "--cacheinfo", "160000,"+squash+",libs/b")
	w.git(pc, "commit", "-q", "-m", "record b squash")
	w.git(pc, "push", "-q", "origin", "main")

	res := data(t, w.do("park", "1"))
	got := map[string]string{}
	for _, it := range res["members"].([]any) {
		m := it.(map[string]any)
		got[m["path"].(string)] = fmt.Sprint(m["delivered"])
	}
	if got["libs/b"] != "squash" || got["."] != "reachable" || got["libs/a"] != "reachable" {
		t.Fatalf("delivery per member: %v", got)
	}
	if br, sha := w.head(b); br != "" || sha != squash {
		t.Fatalf("libs/b on %q at %s, want detached at the squash %s", br, sha, squash)
	}
	if w.has(b, "refs/heads/feat") {
		t.Fatal("libs/b kept feat")
	}
}

// TestParkUnpushedRefusesWithZeroChange: a commit that reached no origin
// (an empty one included) refuses the whole slot, names each member and
// its commits, and changes no member.
func TestParkUnpushedRefusesWithZeroChange(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	s := w.slot(1)
	b := filepath.Join(s, "libs/b")
	w.write(filepath.Join(b, "b.txt"), "local only\n")
	w.git(b, "commit", "-q", "-am", "b local")
	bTip := w.git(b, "rev-parse", "HEAD")
	w.git(s, "add", "libs/b")
	w.git(s, "commit", "-q", "-m", "bump b")
	pTip := w.commit(s, "empty but unpushed")
	var dirs []string
	for _, m := range memberDirs(s) {
		dirs = append(dirs, m.dir)
	}
	before := w.snapshot(1, dirs...)

	for _, args := range [][]string{{"park", "feat"}, {"park", "feat", "--dry-run"}} {
		e := wantError(t, w.do(args...), 5, envelope.CodeUnpushedCommits)
		members := map[string][]any{}
		for _, it := range e["details"].(map[string]any)["members"].([]any) {
			m := it.(map[string]any)
			members[m["member"].(string)] = m["unpushed"].([]any)
		}
		if !slices.Contains(members["libs/b"], any(bTip)) || !slices.Contains(members["."], any(pTip)) || len(members) != 2 {
			t.Fatalf("%v: unpushed details %v", args, e["details"])
		}
	}
	if after := w.snapshot(1, dirs...); after != before {
		t.Fatalf("a refused park changed the slot:\n%s\n---\n%s", before, after)
	}
	if ls := rows2(t, w); ls["state"] != "attached" {
		t.Fatalf("refused slot: %v", ls)
	}
}

func TestParkDirtyMemberRefuses(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	w.write(filepath.Join(w.slot(1), "libs/a/deep/n", "wip.txt"), "x")
	e := wantError(t, w.do("park", "feat"), 5, envelope.CodeDirty)
	if !strings.Contains(fmt.Sprint(e["details"]), "libs/a/deep/n") {
		t.Fatalf("dirty details: %v", e)
	}
	if b, _ := w.head(w.slot(1)); b != "feat" {
		t.Fatalf("dirty refusal moved the parent to %q", b)
	}
}

// TestDiscardAbandonKeepsIgnoredFilesAndOrphanDirs: --discard drops
// changes and unpushed commits, keeps every ignored file, and keeps the
// directory of a submodule origin's main no longer has, which ls then
// reports as orphan_dir on a free slot. Later cleanliness checks skip it,
// but not an untracked file beside it.
func TestDiscardAbandonKeepsIgnoredFilesAndOrphanDirs(t *testing.T) {
	w := newSubWorld(t)
	w.write(filepath.Join(w.repo, ".gitignore"), "build/\nlocal.properties\n")
	w.git(w.repo, "add", ".gitignore")
	w.git(w.repo, "commit", "-q", "-m", "ignore")
	w.git(w.repo, "push", "-q", "origin", "main")
	data(t, w.do("assign", "feat"))
	s := w.slot(1)
	ignored := map[string]string{"build/out.bin": "cache", "local.properties": "sdk.dir=/x", "libs/a/build/o": "sub cache"}
	for p, c := range ignored {
		w.write(filepath.Join(s, p), c)
	}
	w.git(filepath.Join(s, "libs/a"), "config", "core.excludesFile", filepath.Join(w.root, "a-excludes"))
	w.write(filepath.Join(w.root, "a-excludes"), "build/\n")
	w.write(filepath.Join(s, "new.txt"), "untracked")
	w.write(filepath.Join(s, ".gitignore"), "build/\nlocal.properties\nchanged\n")
	w.write(filepath.Join(s, "libs/b", "b.txt"), "edited")
	dropped := w.commit(s, "unpushed work")
	// origin's main drops libs/b (slot 0 keeps its checkout).
	drop := filepath.Join(w.root, "p-drop")
	w.git(w.root, "clone", "-q", w.origin, drop)
	w.git(drop, "rm", "-q", "libs/b")
	w.git(drop, "commit", "-q", "-m", "drop b")
	w.git(drop, "push", "-q", "origin", "main")
	rPrime := w.git(drop, "rev-parse", "HEAD")

	e := wantError(t, w.do("park", "feat", "--discard"), 2, envelope.CodeConfirmationRequired)
	paths := fmt.Sprint(e["details"].(map[string]any)["paths"])
	for _, p := range []string{"new.txt", ".gitignore", "libs/b/b.txt"} {
		if !strings.Contains(paths, p) {
			t.Fatalf("confirmation details miss %s: %v", p, e["details"])
		}
	}
	if commits := fmt.Sprint(e["details"].(map[string]any)["commits"]); !strings.Contains(commits, dropped) {
		t.Fatalf("confirmation details do not name the commit abandon drops: %v", commits)
	}
	if strings.Contains(paths, "build") || strings.Contains(paths, "local.properties") {
		t.Fatalf("confirmation lists ignored files: %v", paths)
	}
	if e["next_action"] != "git-slot park feat --discard --confirm slot-01" {
		t.Fatalf("next_action %v", e["next_action"])
	}
	dry := data(t, w.do("park", "feat", "--discard", "--dry-run"))
	if fmt.Sprint(dry["discard"]) != paths {
		t.Fatalf("--discard --dry-run lists %v, the confirmation %v", dry["discard"], paths)
	}

	res := data(t, w.do("park", "feat", "--discard", "--confirm", "1"))
	if res["outcome"] != "abandon" || res["head"] != rPrime || fmt.Sprint(res["orphan_dirs"]) != "[libs/b]" {
		t.Fatalf("abandon: %v", res)
	}
	for p, c := range ignored {
		if got, err := os.ReadFile(filepath.Join(s, p)); err != nil || string(got) != c {
			t.Errorf("ignored %s: %q %v", p, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(s, "new.txt")); !os.IsNotExist(err) {
		t.Errorf("untracked new.txt survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s, "libs/b", ".git")); err != nil {
		t.Fatalf("the orphan libs/b was deleted: %v", err)
	}
	if w.has(w.repo, "refs/heads/feat") || w.has(filepath.Join(s, "libs/b"), "refs/heads/feat") {
		t.Fatal("feat survived abandon")
	}
	ls := rows2(t, w)
	probs := ls["problems"].([]any)
	if ls["state"] != "free" || len(probs) != 1 || probs[0].(map[string]any)["code"] != "orphan_dir" || probs[0].(map[string]any)["member"] != "libs/b" {
		t.Fatalf("slot after abandon: %v", ls)
	}

	// The free slot with its orphan is handed out; a stray file beside the
	// orphan is a change, the orphan is not.
	if res := data(t, w.do("assign", "feat2")); res["slot"] != float64(1) {
		t.Fatalf("assign of the slot with an orphan: %v", res)
	}
	w.write(filepath.Join(s, "libs/other/f"), "stray")
	e = wantError(t, w.do("park", "feat2"), 5, envelope.CodeDirty)
	if d := fmt.Sprint(e["details"]); !strings.Contains(d, "libs/other/f") || strings.Contains(d, "libs/b") {
		t.Fatalf("dirty details: %v", d)
	}
	res = data(t, w.do("park", "feat2", "--discard", "--confirm", "slot-01"))
	if fmt.Sprint(res["discard"]) != "[libs/other/f]" {
		t.Fatalf("second abandon discards %v", res["discard"])
	}
	if _, err := os.Stat(filepath.Join(s, "libs/b", ".git")); err != nil {
		t.Fatalf("the orphan did not survive the second abandon: %v", err)
	}
	if ls := rows2(t, w); ls["state"] != "free" {
		t.Fatalf("after the second abandon: %v", ls)
	}
}

// TestParkConfirmMismatchAndBranchTarget: --discard is confirmed by the
// slot the target resolves to, by number in any spelling; -y never counts.
func TestParkConfirmMismatchAndBranchTarget(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "feat/x"))
	w.subWorld().write(filepath.Join(w.slot(1), "wip.txt"), "x")
	for _, args := range [][]string{{"park", "feat/x", "--discard"}, {"park", "feat/x", "--discard", "-y"}} {
		wantError(t, w.do(args...), 2, envelope.CodeConfirmationRequired)
	}
	e := wantError(t, w.do("-C", w.repo, "park", "feat/x", "--discard", "--confirm", "2", "--wait", "3s"), 2, envelope.CodeConfirmationMismatch)
	if e["next_action"] != "git-slot -C "+w.repo+" park feat/x --discard --confirm slot-01 --wait 3s" {
		t.Fatalf("next_action %v", e["next_action"])
	}
	if d := e["details"].(map[string]any); fmt.Sprint(d["paths"]) != "[wip.txt]" || d["got"] != "2" {
		t.Fatalf("mismatch details %v", d)
	}
	if _, err := os.Stat(filepath.Join(w.slot(1), "wip.txt")); err != nil {
		t.Fatalf("a refused abandon discarded: %v", err)
	}
	res := data(t, w.do("park", "feat/x", "--discard", "--confirm", "1"))
	if res["changed"] != true || res["slot_id"] != "slot-01" {
		t.Fatalf("abandon by branch, confirmed by number: %v", res)
	}
}

func TestParkTargets(t *testing.T) {
	w := newRepoWorld(t)
	wantError(t, w.do("park", "nope"), 4, envelope.CodeNotFound)
	wantError(t, w.do("park", "3"), 4, envelope.CodeNotFound)
	wantError(t, w.do("park", "0"), 5, envelope.CodeMainWorktree)
	wantError(t, w.do("park", "main"), 5, envelope.CodeMainWorktree)
	data(t, w.do("assign", "a"))
	w.git(w.slot(1), "switch", "-q", "--detach")
	w.git(w.repo, "worktree", "unlock", w.slot(1))
	if ls := rows(t, w.do("ls")); ls[0]["state"] != "broken" {
		t.Fatalf("fixture: %v", ls[0])
	}
	e := wantError(t, w.do("park", "1"), 5, envelope.CodeSlotNotFree)
	if e["details"].(map[string]any)["state"] != "broken" {
		t.Fatalf("broken refusal: %v", e)
	}
}

// TestDetachedByUserParkFollowsTheOrdinaryRules: a commit made on a HEAD
// the user detached is refused like an unpushed branch; once HEAD is back
// on origin's history the slot parks.
func TestDetachedByUserParkFollowsTheOrdinaryRules(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "x"))
	s := w.slot(1)
	w.git(s, "switch", "-q", "--detach")
	lost := w.commit(s, "on a detached head")
	if ls := rows(t, w.do("ls")); ls[0]["detached_by_user"] != true {
		t.Fatalf("fixture: %v", ls[0])
	}
	e := wantError(t, w.do("park", "1"), 5, envelope.CodeUnpushedCommits)
	if !strings.Contains(fmt.Sprint(e["details"]), lost) {
		t.Fatalf("details %v", e["details"])
	}
	w.git(s, "switch", "-q", "--detach", "origin/main")
	res := data(t, w.do("park", "1"))
	if res["changed"] != true || res["detached_by_user"] != true {
		t.Fatalf("park: %v", res)
	}
	if ls := rows(t, w.do("ls")); ls[0]["state"] != "free" {
		t.Fatalf("after park: %v", ls[0])
	}
}

// TestLockParkWaitsForTheSlotLock: park takes only slot-NN.lock, bounded
// by --wait; a held slot is resource_locked.
func TestLockParkWaitsForTheSlotLock(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "a"))
	held, err := lock.Open(filepath.Join(w.repo, ".git")).Slot(t.Context(), 1, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	wantError(t, w.do("park", "a", "--wait", "200ms"), 5, envelope.CodeResourceLocked)
	// pool.lock is free meanwhile: another branch still gets a slot.
	if res := data(t, w.do("assign", "b", "--wait", "200ms")); res["slot"] != float64(2) {
		t.Fatalf("assign while park waits: %v", res)
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = held.Release()
	}()
	if res := data(t, w.do("park", "a", "--wait", "5s")); res["changed"] != true {
		t.Fatalf("park after release: %v", res)
	}
}

// TestParkRefusesToOverwriteAnIgnoredFile: origin's main starts tracking
// a path the slot holds as an ignored file; park leaves the file and the
// slot as they were instead of overwriting it (I3).
func TestParkRefusesToOverwriteAnIgnoredFile(t *testing.T) {
	w := newRepoWorld(t)
	sw := w.subWorld()
	sw.write(filepath.Join(w.repo, ".gitignore"), "local.properties\n")
	w.git(w.repo, "add", ".")
	w.git(w.repo, "commit", "-q", "-m", "ignore")
	w.git(w.repo, "push", "-q", "origin", "main")
	data(t, w.do("assign", "x"))
	sw.write(filepath.Join(w.slot(1), "local.properties"), "mine")
	sw.write(filepath.Join(w.repo, "local.properties"), "theirs")
	w.git(w.repo, "add", "-f", "local.properties")
	w.git(w.repo, "commit", "-q", "-m", "track it")
	w.git(w.repo, "push", "-q", "origin", "main")

	r := w.do("park", "x")
	if r.code == 0 {
		t.Fatalf("park overwrote or ignored the conflict: %s", r.out)
	}
	if got, _ := os.ReadFile(filepath.Join(w.slot(1), "local.properties")); string(got) != "mine" {
		t.Fatalf("ignored file overwritten: %q", got)
	}
	if b, _ := sw.head(w.slot(1)); b != "x" {
		t.Fatalf("parent left on %q", b)
	}
}

// TestRollbackParkParentFailureSwitchesSubmodulesBack: the submodules are
// detached first; when the parent's switch then refuses (it would
// overwrite an ignored file), every submodule goes back to its branch and
// every branch stays, so the slot is attached as before.
func TestRollbackParkParentFailureSwitchesSubmodulesBack(t *testing.T) {
	w := newSubWorld(t)
	w.write(filepath.Join(w.repo, ".gitignore"), "local.properties\n")
	w.git(w.repo, "add", ".gitignore")
	w.git(w.repo, "commit", "-q", "-m", "ignore")
	w.git(w.repo, "push", "-q", "origin", "main")
	data(t, w.do("assign", "feat"))
	s := w.slot(1)
	w.write(filepath.Join(s, "local.properties"), "mine")
	w.write(filepath.Join(w.repo, "local.properties"), "theirs")
	w.git(w.repo, "add", "-f", "local.properties")
	w.git(w.repo, "commit", "-q", "-m", "track it")
	w.git(w.repo, "push", "-q", "origin", "main")

	m := envelopeOf(t, w.do("park", "feat"))
	if m["exit"] != float64(1) || m["error"].(map[string]any)["code"] != string(envelope.CodeGitFailed) || m["changed"] != false {
		t.Fatalf("parent switch refusal: %v", m)
	}
	for _, mem := range memberDirs(s) {
		if b, _ := w.head(mem.dir); b != "feat" || !w.has(mem.dir, "refs/heads/feat") {
			t.Errorf("%s after rollback: on %q", mem.rel, b)
		}
	}
	if ls := rows2(t, w); ls["state"] != "attached" {
		t.Fatalf("slot after rollback: %v", ls)
	}
}

// TestParkDeliverKeepsAnOrphanDir: origin's main drops libs/b, which the
// slot never changed. Its commits are the ones the delivered parent
// records, so the slot parks; the directory stays as an orphan.
func TestParkDeliverKeepsAnOrphanDir(t *testing.T) {
	w := newSubWorld(t)
	data(t, w.do("assign", "feat"))
	drop := filepath.Join(w.root, "p-drop")
	w.git(w.root, "clone", "-q", w.origin, drop)
	w.git(drop, "rm", "-q", "libs/b")
	w.git(drop, "commit", "-q", "-m", "drop b")
	w.git(drop, "push", "-q", "origin", "main")
	b := filepath.Join(w.slot(1), "libs/b")
	gitlink := w.gitlink(w.slot(1), "HEAD", "libs/b")

	res := data(t, w.do("park", "feat"))
	if fmt.Sprint(res["orphan_dirs"]) != "[libs/b]" {
		t.Fatalf("orphan_dirs %v", res["orphan_dirs"])
	}
	if br, sha := w.head(b); br != "" || sha != gitlink || w.has(b, "refs/heads/feat") {
		t.Fatalf("orphan libs/b on %q at %s, want detached at %s without feat", br, sha, gitlink)
	}
	if ls := rows2(t, w); ls["state"] != "free" || len(ls["problems"].([]any)) != 1 {
		t.Fatalf("slot with an orphan: %v", ls)
	}

	// An orphan is no member: park neither judges nor moves it, so work
	// made in it later stays where it is, branch and all.
	data(t, w.do("assign", "feat2"))
	w.git(b, "switch", "-q", "-c", "mine")
	kept := w.commit(b, "only here")
	data(t, w.do("park", "feat2"))
	if br, sha := w.head(b); br != "mine" || sha != kept {
		t.Fatalf("park moved the orphan: on %q at %s", br, sha)
	}
}

package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/loaful/git-slot/internal/envelope"
)

// repoWorld is a world whose cwd is a clone of a local bare origin (default
// branch main, one commit pushed, origin/HEAD set): the plain repository
// git-slot works on.
type repoWorld struct {
	*world
	t      *testing.T
	root   string
	repo   string
	origin string
}

func newRepoWorld(t *testing.T) *repoWorld {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := &repoWorld{world: newWorld(t), t: t, root: root, repo: filepath.Join(root, "repo"), origin: filepath.Join(root, "origin.git")}
	w.git(root, "init", "-q", "--bare", "-b", "main", w.origin)
	w.git(root, "init", "-q", "-b", "main", w.repo)
	w.git(w.repo, "remote", "add", "origin", w.origin)
	w.commit(w.repo, "root")
	w.git(w.repo, "push", "-q", "origin", "main")
	w.git(w.repo, "remote", "set-head", "origin", "main")
	w.cwd = w.repo
	return w
}

func (w *repoWorld) git(dir string, args ...string) string {
	w.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		w.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (w *repoWorld) commit(dir, msg string) string {
	w.git(dir, "commit", "-q", "--allow-empty", "-m", msg)
	return w.git(dir, "rev-parse", "HEAD")
}

func (w *repoWorld) slot(n int) string {
	return filepath.Join(w.root, "repo.slots", fmt.Sprintf("slot-%02d", n))
}

func (w *repoWorld) do(args ...string) result { return w.run(Build(), args...) }

// mark is the slot's worktree lock reason as git stores it.
func (w *repoWorld) mark(n int) string {
	b, err := os.ReadFile(filepath.Join(w.repo, ".git", "worktrees", fmt.Sprintf("slot-%02d", n), "locked"))
	if err != nil {
		return "<unlocked>"
	}
	return string(b)
}

// release does by hand what park will do: detach at origin/main, drop the
// branch, and mark the slot free.
func (w *repoWorld) release(n int, branch string) {
	w.git(w.slot(n), "switch", "-q", "--detach", "origin/main")
	w.git(w.repo, "branch", "-q", "-D", branch)
	w.git(w.repo, "worktree", "unlock", w.slot(n))
	w.git(w.repo, "worktree", "lock", "--reason", "git-slot:free", w.slot(n))
}

func (w *repoWorld) maxSlots(n int) {
	w.t.Helper()
	dir := filepath.Join(w.repo, ".config")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "git-slot.toml"), []byte(fmt.Sprintf("max_slots = %d\n", n)), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

func rows(t *testing.T, r result) []map[string]any {
	t.Helper()
	d := data(t, r)
	var out []map[string]any
	for _, it := range d["items"].([]any) {
		out = append(out, it.(map[string]any))
	}
	return out
}

func TestPlainLifecycle(t *testing.T) {
	w := newRepoWorld(t)
	tip := w.git(w.repo, "rev-parse", "origin/main")

	preview := data(t, w.do("assign", "feat", "--dry-run"))
	if preview["dry_run"] != true || preview["slot"] != float64(1) || preview["created_slot"] != true {
		t.Fatalf("dry run: %v", preview)
	}
	if _, err := os.Stat(w.slot(1)); !os.IsNotExist(err) {
		t.Fatalf("dry run created %s", w.slot(1))
	}

	first := data(t, w.do("assign", "feat"))
	sp := first["start_point"].(map[string]any)
	if first["slot"] != float64(1) || first["path"] != w.slot(1) || first["changed"] != true ||
		first["created_slot"] != true || first["created_branch"] != true || first["head"] != tip {
		t.Fatalf("first assign: %v", first)
	}
	if sp["source"] != "remote" || sp["sha"] != tip || sp["ref"] != "refs/remotes/origin/main" {
		t.Fatalf("start_point: %v", sp)
	}
	if got := w.git(w.slot(1), "branch", "--show-current"); got != "feat" {
		t.Fatalf("slot HEAD on %q, want feat", got)
	}
	if up := w.git(w.repo, "branch", "--list", "--format=%(upstream)", "feat"); up != "" {
		t.Fatalf("new branch tracks %q; I1 wants no upstream", up)
	}
	if l, _ := first["lease"].(string); len(l) != 32 || first["attached"] != true || w.mark(1) != "git-slot:attached lease="+l+"\n" {
		t.Fatalf("mark = %q, assign attached %v lease %v", w.mark(1), first["attached"], first["lease"])
	}

	again := data(t, w.do("assign", "feat"))
	if again["slot"] != float64(1) || again["changed"] != false || again["created_slot"] != false || again["created_branch"] != false {
		t.Fatalf("second assign is not idempotent: %v", again)
	}

	ls := rows(t, w.do("ls"))
	if len(ls) != 1 || ls[0]["id"] != float64(1) || ls[0]["state"] != "attached" || ls[0]["branch"] != "feat" ||
		ls[0]["head"] != tip || ls[0]["path"] != w.slot(1) || len(ls[0]["problems"].([]any)) != 0 {
		t.Fatalf("ls: %v", ls)
	}
	for target, want := range map[string]string{"feat": w.slot(1), "1": w.slot(1), "slot-01": w.slot(1), "0": w.repo, "main": w.repo} {
		if got := data(t, w.do("path", target))["path"]; got != want {
			t.Errorf("path %s = %v, want %s", target, got, want)
		}
	}

	wantError(t, w.do("remove", "1"), 2, envelope.CodeConfirmationRequired)
	wantError(t, w.do("remove", "1", "-y"), 2, envelope.CodeConfirmationRequired)
	wantError(t, w.do("remove", "1", "--confirm", "2"), 2, envelope.CodeConfirmationMismatch)
	e := wantError(t, w.do("remove", "1", "--confirm", "1"), 5, envelope.CodeSlotNotFree)
	if e["details"].(map[string]any)["state"] != "attached" {
		t.Fatalf("slot_not_free details: %v", e)
	}

	w.release(1, "feat")
	if ls := rows(t, w.do("ls")); ls[0]["state"] != "free" || ls[0]["branch"] != "" {
		t.Fatalf("released slot: %v", ls)
	}
	dry := data(t, w.do("remove", "1", "--dry-run"))
	if dry["dry_run"] != true {
		t.Fatalf("remove --dry-run: %v", dry)
	}
	if _, err := os.Stat(w.slot(1)); err != nil {
		t.Fatalf("remove --dry-run deleted the slot: %v", err)
	}
	gone := data(t, w.do("remove", "slot-01", "--confirm", "1"))
	if gone["changed"] != true || gone["path"] != w.slot(1) {
		t.Fatalf("remove: %v", gone)
	}
	if _, err := os.Stat(w.slot(1)); !os.IsNotExist(err) {
		t.Fatalf("slot dir still there: %v", err)
	}
	if ls := rows(t, w.do("ls")); len(ls) != 0 {
		t.Fatalf("ls after remove: %v", ls)
	}
	wantError(t, w.do("path", "1"), 4, envelope.CodeNotFound)
	wantError(t, w.do("path", "feat"), 4, envelope.CodeNotFound)
}

func TestPlainAssignReusesFreeSlotAndExistingBranch(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "a"))
	w.release(1, "a")
	// An existing local branch that tracks origin/main (a plain
	// `git branch --track`) is reused, and I1 strips its upstream.
	w.git(w.repo, "branch", "-q", "--track", "old", "origin/main")
	oldTip := w.git(w.repo, "rev-parse", "old")
	res := data(t, w.do("assign", "old"))
	if res["slot"] != float64(1) || res["created_slot"] != false || res["created_branch"] != false {
		t.Fatalf("assign onto the free slot: %v", res)
	}
	if sp := res["start_point"].(map[string]any); sp["ref"] != "refs/heads/old" || sp["sha"] != oldTip || sp["source"] != "branch" {
		t.Fatalf("a reused branch echoes itself as start_point: %v", sp)
	}
	if up := w.git(w.repo, "branch", "--list", "--format=%(upstream)", "old"); up != "" {
		t.Fatalf("reused branch still tracks %q", up)
	}
}

func TestPlainStartPointSources(t *testing.T) {
	w := newRepoWorld(t)
	tip := w.git(w.repo, "rev-parse", "HEAD")
	local := w.commit(w.repo, "local only")

	res := data(t, w.do("assign", "x", "--from", "HEAD"))
	if sp := res["start_point"].(map[string]any); sp["source"] != "explicit" || sp["sha"] != local || sp["ref"] != "HEAD" {
		t.Fatalf("explicit start point: %v", sp)
	}
	e := wantError(t, w.do("assign", "x", "--from", tip), 5, envelope.CodeStartPointConflict)
	if e["details"].(map[string]any)["branch_sha"] != local {
		t.Fatalf("conflict details: %v", e)
	}
	wantError(t, w.do("assign", "y", "--from", "nosuch"), 4, envelope.CodeNotFound)

	// Offline: origin points nowhere, so the local origin/HEAD answers.
	w.git(w.repo, "remote", "set-url", "origin", filepath.Join(w.root, "gone.git"))
	m := wantOK(t, w.do("assign", "y"))
	sp := m["data"].(map[string]any)["start_point"].(map[string]any)
	if sp["source"] != "local" || sp["sha"] != tip || fmt.Sprint(m["warnings"]) != "[stale_base_source]" {
		t.Fatalf("offline start point: %v, warnings %v", sp, m["warnings"])
	}
	w.git(w.repo, "remote", "set-head", "origin", "--delete")
	e = wantError(t, w.do("assign", "z"), 5, envelope.CodeBaseUnset)
	if !strings.Contains(e["next_action"].(string), "set-head origin --auto") {
		t.Fatalf("base_unset next_action: %v", e)
	}
}

func TestPlainRefusals(t *testing.T) {
	w := newRepoWorld(t)
	wantError(t, w.do("remove", "0", "--confirm", "0"), 5, envelope.CodeMainWorktree)
	wantError(t, w.do("assign", "a", "--slot", "0"), 5, envelope.CodeMainWorktree)
	wantError(t, w.do("remove", "7", "--confirm", "7"), 4, envelope.CodeNotFound)
	wantError(t, w.do("assign", "a", "--slot", "7"), 4, envelope.CodeNotFound)
	e := wantError(t, w.do("assign", "main"), 5, envelope.CodeBranchCheckedOut)
	if e["details"].(map[string]any)["path"] != w.repo {
		t.Fatalf("branch_checked_out details: %v", e)
	}
	data(t, w.do("assign", "a"))
	e = wantError(t, w.do("assign", "b", "--slot", "1"), 5, envelope.CodeSlotNotFree)
	if e["details"].(map[string]any)["state"] != "attached" {
		t.Fatalf("slot_not_free: %v", e)
	}
	// The branch's own slot wins over a --slot that names another one.
	wantError(t, w.do("assign", "a", "--slot", "2"), 5, envelope.CodeBranchCheckedOut)
	for _, bad := range []string{"../x", "a..b", "-x"} {
		r := w.do("assign", bad)
		if r.code != 2 {
			t.Errorf("assign %q exit %d, want 2", bad, r.code)
		}
	}
	notRepo := newWorld(t)
	wantError(t, notRepo.run(Build(), "ls"), 5, envelope.CodePreconditionFailed)
}

func TestPlainBrokenStatesNameTheirFix(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "a"))
	data(t, w.do("assign", "b"))
	data(t, w.do("assign", "c"))
	w.release(1, "a")
	w.release(2, "b")
	w.release(3, "c")
	if err := os.WriteFile(filepath.Join(w.slot(1), "scratch.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.commit(w.slot(2), "detached work")
	w.git(w.repo, "worktree", "unlock", w.slot(3))

	want := map[float64]string{1: "dirty", 2: "stranded_commits", 3: "unlocked"}
	for _, row := range rows(t, w.do("ls")) {
		code := want[row["id"].(float64)]
		ps := row["problems"].([]any)
		if row["state"] != "broken" || len(ps) != 1 {
			t.Fatalf("slot %v: %v", row["id"], row)
		}
		p := ps[0].(map[string]any)
		if p["code"] != code || p["member"] != "." || p["next_action"] == "" {
			t.Errorf("slot %v problem: %v, want %s", row["id"], p, code)
		}
	}
	// A broken slot is never handed out: the next assign creates slot 4.
	if res := data(t, w.do("assign", "d")); res["slot"] != float64(4) {
		t.Fatalf("assign took a broken slot: %v", res)
	}
	wantError(t, w.do("remove", "1", "--confirm", "1"), 5, envelope.CodeSlotNotFree)
	if _, err := os.Stat(filepath.Join(w.slot(1), "scratch.txt")); err != nil {
		t.Fatalf("refused remove lost the dirty file: %v", err)
	}

	// The fix in next_action works: lock slot 3 again and it is free.
	row3 := rows(t, w.do("ls"))[2]
	fix := row3["problems"].([]any)[0].(map[string]any)["next_action"].(string)
	if out, err := exec.Command("sh", "-c", fix).CombinedOutput(); err != nil {
		t.Fatalf("next_action %q: %v\n%s", fix, err, out)
	}
	if st := rows(t, w.do("ls"))[2]["state"]; st != "free" {
		t.Fatalf("after next_action slot 3 is %v", st)
	}
}

func TestPlainLsChangesFieldsAndLimit(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "a"))
	data(t, w.do("assign", "b"))
	if err := os.WriteFile(filepath.Join(w.slot(1), "n.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	all := data(t, w.do("ls", "--changes"))
	items := all["items"].([]any)
	ch := items[0].(map[string]any)["changes"].(map[string]any)
	if ch["count"] != float64(1) || fmt.Sprint(ch["paths"]) != "[n.txt]" || all["total"] != float64(2) || all["truncated"] != false {
		t.Fatalf("ls --changes: %v", all)
	}
	if all["main"] != w.repo {
		t.Fatalf("ls main = %v", all["main"])
	}
	if _, has := rows(t, w.do("ls"))[0]["changes"]; has {
		t.Fatal("ls without --changes reports changes")
	}
	lim := data(t, w.do("ls", "--limit", "1", "--fields", "id,state"))
	got := lim["items"].([]any)
	if len(got) != 1 || lim["total"] != float64(2) || lim["truncated"] != true {
		t.Fatalf("ls --limit 1: %v", lim)
	}
	if keys := sortedKeys(got[0].(map[string]any)); keys != "id,state" {
		t.Fatalf("--fields id,state kept %s", keys)
	}
	wantError(t, w.do("ls", "--fields", "id,nosuch"), 2, envelope.CodeUsage)
}

func sortedKeys(m map[string]any) string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return strings.Join(ks, ",")
}

func TestLockExternalRemoveIsRefusedByGit(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "a"))
	for _, args := range [][]string{{"worktree", "remove", w.slot(1)}, {"worktree", "remove", "--force", w.slot(1)}} {
		out, err := exec.Command("git", append([]string{"-C", w.repo}, args...)...).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "locked") {
			t.Fatalf("git %v was not refused by the lock: %v\n%s", args, err, out)
		}
	}
	w.git(w.repo, "worktree", "prune")
	if ls := rows(t, w.do("ls")); len(ls) != 1 || ls[0]["state"] != "attached" {
		t.Fatalf("after external remove attempts: %v", ls)
	}
	// A slot whose directory vanished is broken, with a fix.
	if err := os.RemoveAll(w.slot(1)); err != nil {
		t.Fatal(err)
	}
	row := rows(t, w.do("ls"))[0]
	if row["state"] != "broken" || row["problems"].([]any)[0].(map[string]any)["code"] != "missing" {
		t.Fatalf("missing slot: %v", row)
	}
}

func TestLockCapReturnsPoolFull(t *testing.T) {
	w := newRepoWorld(t)
	w.maxSlots(2)
	data(t, w.do("assign", "a"))
	data(t, w.do("assign", "b"))
	e := wantError(t, w.do("assign", "c"), 5, envelope.CodePoolFull)
	if d := e["details"].(map[string]any); d["max_slots"] != float64(2) {
		t.Fatalf("pool_full details: %v", e)
	}
	// The cap does not stop the idempotent path or a free slot.
	if res := data(t, w.do("assign", "a")); res["changed"] != false {
		t.Fatalf("idempotent assign at the cap: %v", res)
	}
	w.release(2, "b")
	if res := data(t, w.do("assign", "c")); res["slot"] != float64(2) {
		t.Fatalf("assign onto the freed slot at the cap: %v", res)
	}
}

// concurrently runs each argv as its own invocation at the same time.
func (w *repoWorld) concurrently(argvs ...[]string) []result {
	out := make([]result, len(argvs))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, a := range argvs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out[i] = w.do(a...)
		}()
	}
	close(start)
	wg.Wait()
	return out
}

func TestLockConcurrentAssignsRespectTheCap(t *testing.T) {
	w := newRepoWorld(t)
	w.maxSlots(2)
	res := w.concurrently([]string{"assign", "a"}, []string{"assign", "b"}, []string{"assign", "c"}, []string{"assign", "d"})
	slots := map[float64]bool{}
	full := 0
	for _, r := range res {
		m := envelopeOf(t, r)
		if m["ok"] == true {
			slots[m["data"].(map[string]any)["slot"].(float64)] = true
			continue
		}
		if code := m["error"].(map[string]any)["code"]; code != string(envelope.CodePoolFull) {
			t.Fatalf("unexpected failure: %s", r.out)
		}
		full++
	}
	if len(slots) != 2 || full != 2 || !slots[1] || !slots[2] {
		t.Fatalf("want slots 1 and 2 and two pool_full, got slots %v, %d pool_full", slots, full)
	}
	if ls := rows(t, w.do("ls")); len(ls) != 2 {
		t.Fatalf("pool grew past the cap: %v", ls)
	}
}

func TestLockConcurrentAssignsOfOneBranchLeaveOneHolder(t *testing.T) {
	w := newRepoWorld(t)
	res := w.concurrently([]string{"assign", "feat"}, []string{"assign", "feat"}, []string{"assign", "feat"})
	for _, r := range res {
		m := envelopeOf(t, r)
		if m["ok"] == true {
			continue
		}
		e := m["error"].(map[string]any)
		if e["code"] != string(envelope.CodeResourceLocked) || e["retryable"] != true {
			t.Fatalf("unexpected failure: %s", r.out)
		}
	}
	holders := 0
	for _, row := range rows(t, w.do("ls")) {
		switch row["state"] {
		case "attached":
			if row["branch"] != "feat" {
				t.Fatalf("stray attachment: %v", row)
			}
			holders++
		case "free":
		default:
			t.Fatalf("a concurrent assign left %v", row)
		}
	}
	if holders != 1 {
		t.Fatalf("%d slots hold feat, want 1", holders)
	}
	if r := data(t, w.do("assign", "feat")); r["changed"] != false {
		t.Fatalf("assign after the race is not idempotent: %v", r)
	}
}

func TestDetachedByUserSlotIsNotReassigned(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "a"))
	held := w.mark(1)
	w.commit(w.slot(1), "work on a")
	w.git(w.slot(1), "checkout", "-q", "--detach", "HEAD~1")
	row := rows(t, w.do("ls"))[0]
	if row["state"] != "attached" || row["detached_by_user"] != true || row["branch"] != "" {
		t.Fatalf("detached-by-user slot: %v", row)
	}
	res := data(t, w.do("assign", "b"))
	if res["slot"] != float64(2) || res["created_slot"] != true {
		t.Fatalf("assign took the user's detached slot: %v", res)
	}
	wantError(t, w.do("assign", "c", "--slot", "1"), 5, envelope.CodeSlotNotFree)
	wantError(t, w.do("remove", "1", "--confirm", "1"), 5, envelope.CodeSlotNotFree)
	if m := w.mark(1); m != held {
		t.Fatalf("mark changed from %q to %q", held, m)
	}
}

func TestDetachedOperationMarkersKeepTheBranch(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "a"))
	// A rebase in progress detaches HEAD; head-name still names the branch.
	admin := filepath.Join(w.repo, ".git", "worktrees", "slot-01")
	w.git(w.slot(1), "checkout", "-q", "--detach")
	if err := os.MkdirAll(filepath.Join(admin, "rebase-merge"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(admin, "rebase-merge", "head-name"), []byte("refs/heads/a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	row := rows(t, w.do("ls"))[0]
	if row["state"] != "attached" || row["branch"] != "a" || row["op"] != "rebase" || row["detached_by_user"] != false {
		t.Fatalf("mid-rebase slot: %v", row)
	}
	if res := data(t, w.do("assign", "a")); res["slot"] != float64(1) || res["changed"] != false {
		t.Fatalf("assign of the branch being rebased: %v", res)
	}
	if got := data(t, w.do("path", "a"))["path"]; got != w.slot(1) {
		t.Fatalf("path a = %v", got)
	}
}

// TestPlainLifecycleBinary drives the built binary as an agent would: a
// real process, stdout a pipe, one envelope per call.
func TestPlainLifecycleBinary(t *testing.T) {
	w := newRepoWorld(t)
	bin := filepath.Join(t.TempDir(), "git-slot")
	if out, err := exec.Command("go", "build", "-o", bin, "github.com/loaful/git-slot/cmd/git-slot").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	run := func(args ...string) result {
		cmd := exec.Command(bin, append([]string{"-C", w.repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_SLOT_STATE_DIR="+w.env["GIT_SLOT_STATE_DIR"])
		var out, errOut strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errOut
		code := 0
		if err := cmd.Run(); err != nil {
			ee, ok := err.(*exec.ExitError)
			if !ok {
				t.Fatal(err)
			}
			code = ee.ExitCode()
		}
		return result{code: code, out: out.String(), err: errOut.String()}
	}
	first := data(t, run("assign", "feat"))
	again := data(t, run("assign", "feat"))
	if first["changed"] != true || again["changed"] != false || again["path"] != first["path"] {
		t.Fatalf("assign twice: %v then %v", first, again)
	}
	if ls := rows(t, run("ls")); len(ls) != 1 || ls[0]["branch"] != "feat" || ls[0]["state"] != "attached" {
		t.Fatalf("ls: %v", ls)
	}
	if p := data(t, run("path", "feat"))["path"]; p != w.slot(1) {
		t.Fatalf("path feat = %v", p)
	}
	if r := run("path", "feat", "--pretty"); r.code != 0 || r.out != w.slot(1)+"\n" {
		t.Fatalf("path --pretty: %+v", r)
	}
	wantError(t, run("remove", "1", "-y"), 2, envelope.CodeConfirmationRequired)
	wantError(t, run("remove", "1", "--confirm", "1"), 5, envelope.CodeSlotNotFree)
}

func TestPlainIdempotentAssignRepairsMarkAndUpstream(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "a"))
	w.git(w.repo, "branch", "-q", "--set-upstream-to", "origin/main", "a")
	w.git(w.repo, "worktree", "unlock", w.slot(1))
	w.git(w.repo, "worktree", "lock", "--reason", "git-slot:free", w.slot(1))
	row := rows(t, w.do("ls"))[0]
	if row["state"] != "broken" || row["problems"].([]any)[0].(map[string]any)["code"] != "upstream_default" {
		t.Fatalf("branch tracking origin/main: %v", row)
	}
	m := wantOK(t, w.do("assign", "a"))
	d := m["data"].(map[string]any)
	if d["changed"] != false || d["slot"] != float64(1) || d["attached"] != true {
		t.Fatalf("repairing assign: %v", d)
	}
	if ws := fmt.Sprint(m["warnings"]); !strings.Contains(ws, "git-slot:attached") || !strings.Contains(ws, "upstream") {
		t.Fatalf("repair warnings: %v", ws)
	}
	if up := w.git(w.repo, "branch", "--list", "--format=%(upstream)", "a"); up != "" || w.mark(1) != "git-slot:attached lease="+d["lease"].(string)+"\n" {
		t.Fatalf("after repair: upstream %q, mark %q, lease %v", up, w.mark(1), d["lease"])
	}
	if row := rows(t, w.do("ls"))[0]; row["state"] != "attached" {
		t.Fatalf("after repair: %v", row)
	}
	// An unlocked attached slot gets its lock back.
	w.git(w.repo, "worktree", "unlock", w.slot(1))
	relocked := data(t, w.do("assign", "a"))
	if m := w.mark(1); m != "git-slot:attached lease="+relocked["lease"].(string)+"\n" {
		t.Fatalf("relock: mark %q, lease %v", m, relocked["lease"])
	}
}

// TestPlainRemovePlanListsAreArrays: remove's plan (its data and the
// pre-remove hooks' stdin) carries every list as a JSON array, empty when
// there is nothing in it, never null.
func TestPlainRemovePlanListsAreArrays(t *testing.T) {
	w := newRepoWorld(t)
	data(t, w.do("assign", "x"))
	data(t, w.do("park", "x"))
	r := w.do("remove", "1", "--confirm", "1", "--dry-run")
	for _, list := range []string{"orphan_dirs", "submodules_initialized", "submodules_uninitialized"} {
		if !strings.Contains(r.out, `"`+list+`":[]`) {
			t.Errorf("%s is not an empty array: %s", list, r.out)
		}
	}
}

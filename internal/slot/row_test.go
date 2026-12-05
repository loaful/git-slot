package slot

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// TestLockLsRowRereadsAChangedSlot: ls reads a slot without its lock. When
// a park and a new assign of the same slot land between ls's scan and its
// read of the mark, the row must not pair the old branch with the new
// occupancy's lease (a park by that lease would release the successor).
func TestLockLsRowRereadsAChangedSlot(t *testing.T) {
	env := testEnv(t)
	root, _ := filepath.EvalSymlinks(t.TempDir())
	git := func(dir string, args ...string) string {
		return run(t, env, dir, "git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	}
	git(root, "init", "-q", "--bare", "-b", "main", "origin.git")
	repo := filepath.Join(root, "repo")
	git(root, "clone", "-q", filepath.Join(root, "origin.git"), repo)
	git(repo, "commit", "-q", "--allow-empty", "-m", "root")
	git(repo, "push", "-q", "origin", "main")
	git(repo, "remote", "set-head", "origin", "main")

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	r, err := Open(ctx, repo, env)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Assign(ctx, AssignRequest{Branch: "predecessor", Wait: time.Second}); err != nil {
		t.Fatal(err)
	}
	p, err := r.scan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stale, _ := p.find(1)
	if _, _, err := r.Park(ctx, ParkRequest{Target: "1", Wait: time.Second}); err != nil {
		t.Fatal(err)
	}
	succ, _, err := r.Assign(ctx, AssignRequest{Branch: "successor", Wait: time.Second})
	if err != nil || succ.Slot != 1 || succ.Lease == "" {
		t.Fatalf("successor: %+v %v", succ, err)
	}

	// The hazard: inspecting the stale scan pairs them.
	if st, err := r.stateOf(ctx, stale); err != nil || st.(Attached).Branch != "predecessor" || st.(Attached).Lease != succ.Lease {
		t.Fatalf("fixture: the stale read should pair predecessor with the successor's lease: %+v %v", st, err)
	}
	_, st, err := r.rowState(ctx, stale)
	a, ok := st.(Attached)
	if err != nil || !ok || a.Branch != "successor" || a.Lease != succ.Lease {
		t.Fatalf("row state: %+v %v, want successor with lease %s", st, err, succ.Lease)
	}
	rows, err := r.List(ctx, false)
	if err != nil || len(rows) != 1 || rows[0].Branch != "successor" || rows[0].Lease != succ.Lease {
		t.Fatalf("ls: %+v %v", rows, err)
	}
}

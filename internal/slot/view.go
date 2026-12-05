package slot

import (
	"context"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/sanitize"
)

// Row is one slot in `git-slot ls`.
type Row struct {
	ID     int    `json:"id"`
	Slot   string `json:"slot"`
	State  Kind   `json:"state"`
	Branch string `json:"branch"`
	Head   string `json:"head"`
	// Op is the git operation in progress, "" for none.
	Op             Op   `json:"op"`
	DetachedByUser bool `json:"detached_by_user"`
	// Lease names the slot's occupancy, from its mark: "" for a free or
	// busy slot and for a mark without one (a legacy mark).
	Lease    string    `json:"lease"`
	Path     string    `json:"path"`
	Problems []Problem `json:"problems"`
	// Submodules lists the initialized submodules that differ from the
	// baseline, the commit their container records (the gitlink): HEAD
	// elsewhere, or changes. One at its gitlink and clean is not listed,
	// nor is an uninitialized one. Read for attached slots; a free slot
	// reports the same facts as not_at_gitlink and dirty problems.
	Submodules []SubmoduleDrift `json:"submodules"`
	// Changes is set with --changes, for slots that were read.
	Changes *Changes `json:"changes,omitempty"`
}

// SubmoduleDrift is one submodule that differs from its gitlink.
type SubmoduleDrift struct {
	Path string `json:"path"`
	Head string `json:"head"`
	// Gitlink is the commit its container's HEAD records.
	Gitlink string `json:"gitlink"`
	// Moved: Head is not Gitlink (commits past it, or elsewhere).
	Moved bool `json:"moved"`
	// Dirty: it has uncommitted or untracked changes.
	Dirty bool `json:"dirty"`
}

// Changes lists a slot's changed paths, at most MaxChangePaths of them.
type Changes struct {
	Count     int      `json:"count"`
	Paths     []string `json:"paths"`
	Truncated bool     `json:"truncated"`
}

// MaxChangePaths bounds Changes.Paths.
const MaxChangePaths = 20

// List derives every pool slot's state. It takes no lock: a slot another
// process holds reads as busy and is not inspected.
func (r *Repo) List(ctx context.Context, withChanges bool) ([]Row, error) {
	p, err := r.scan(ctx)
	if err != nil {
		return nil, err
	}
	rows := make([]Row, 0, len(p.slots))
	for _, s := range p.slots {
		st, err := r.stateOf(ctx, s)
		if err != nil {
			return nil, err
		}
		row := Row{ID: s.N, Slot: ID(s.N), State: st.Kind(), Path: s.Path, Problems: []Problem{}, Submodules: []SubmoduleDrift{}}
		switch v := st.(type) {
		case Free:
			row.Head = v.Head
			row.Problems = append(row.Problems, v.Orphans...)
		case Attached:
			row.Branch, row.Head, row.Op, row.DetachedByUser, row.Lease = v.Branch, v.Head, v.Op, v.DetachedByUser, v.Lease
			if row.Submodules, err = r.drift(ctx, s); err != nil {
				return nil, err
			}
		case Broken:
			row.Branch, row.Head, row.Problems, row.Lease = v.Branch, v.Head, v.Problems, v.Lease
		}
		if withChanges && readable(s, st) {
			paths, err := r.git.In(s.Path).Changes(ctx)
			if err != nil {
				return nil, err
			}
			row.Changes = &Changes{Count: len(paths), Paths: paths, Truncated: len(paths) > MaxChangePaths}
			if row.Changes.Truncated {
				row.Changes.Paths = paths[:MaxChangePaths]
			}
			if row.Changes.Paths == nil {
				row.Changes.Paths = []string{}
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// drift lists s's initialized active submodules that differ from their
// gitlink, parents before their own submodules.
func (r *Repo) drift(ctx context.Context, s Slot) ([]SubmoduleDrift, error) {
	subs, _, err := r.walk(ctx, s)
	if err != nil {
		return nil, err
	}
	out := []SubmoduleDrift{}
	for _, sm := range subs {
		_, head, err := sm.git.HeadBranch(ctx)
		if err != nil {
			return nil, err
		}
		gitDir, _ := gitDirOf(sm.dir)
		changes, _, err := memberChanges(ctx, sm.git, gitDir)
		if err != nil {
			return nil, err
		}
		d := SubmoduleDrift{Path: sm.rel, Head: head, Gitlink: sm.gitlink, Moved: head != sm.gitlink, Dirty: len(changes) > 0}
		if d.Moved || d.Dirty {
			out = append(out, d)
		}
	}
	return out, nil
}

// readable: the slot has a worktree git can run in, and nobody holds it.
func readable(s Slot, st State) bool {
	if _, busy := st.(Busy); busy || s.wt == nil {
		return false
	}
	if b, ok := st.(Broken); ok {
		for _, p := range b.Problems {
			if p.Code == ProblemMissing {
				return false
			}
		}
	}
	return true
}

// Location is where `git-slot path` points.
type Location struct {
	// Slot is the slot number; 0 is the main worktree.
	Slot   int    `json:"slot"`
	Path   string `json:"path"`
	Branch string `json:"branch,omitempty"`
}

// Locate resolves a target of kind sanitize.Target: a slot number (0 is
// the main worktree), else the slot or main worktree holding that branch.
func (r *Repo) Locate(ctx context.Context, target string) (Location, error) {
	p, err := r.scan(ctx)
	if err != nil {
		return Location{}, err
	}
	if n, ok := sanitize.SlotNumber(target); ok {
		if n == 0 {
			return Location{Slot: 0, Path: r.Main}, nil
		}
		s, ok := p.find(n)
		if !ok {
			return Location{}, slotNotFound(n)
		}
		return Location{Slot: n, Path: s.Path}, nil
	}
	path, n, ok := p.holder(r, target)
	switch {
	case ok && (n > 0 || path == r.Main):
		return Location{Slot: n, Path: path, Branch: target}, nil
	case ok:
		return Location{}, envelope.New(envelope.CodeNotFound, "branch %s is checked out in %s, which is not a git-slot slot", target, path).
			WithDetails(map[string]any{"branch": target, "path": path})
	}
	return Location{}, envelope.New(envelope.CodeNotFound, "no slot holds branch %s", target).
		WithNextAction(sanitize.Command("git-slot", "assign", target)).
		WithDetails(map[string]any{"branch": target})
}

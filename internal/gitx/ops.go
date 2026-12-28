package gitx

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/loaful/git-slot/internal/envelope"
)

// This file holds one typed method per argv form git-slot runs. Each builds
// its Cmd here, so callers never assemble an argv and check sees every one.

// Worktree is one entry of `git worktree list --porcelain -z`.
type Worktree struct {
	Path string
	// Head is the checked-out commit; "" in an unborn or bare entry.
	Head string
	// Branch is the full ref ("refs/heads/b"), or "" when detached.
	Branch string
	Bare   bool
	// Locked says the worktree is locked; LockReason is its reason, if any.
	Locked     bool
	LockReason string
	// Prunable says git considers the entry stale (its directory is gone).
	Prunable bool
}

// Worktrees lists every worktree of the repository; the first is the main
// worktree.
func (r Runner) Worktrees(ctx context.Context) ([]Worktree, error) {
	out, err := r.Run(ctx, newCmd("worktree", "list", "--porcelain", "-z"))
	if err != nil {
		return nil, err
	}
	var list []Worktree
	var cur *Worktree
	for _, field := range strings.Split(string(out), "\x00") {
		if field == "" {
			cur = nil
			continue
		}
		key, val, _ := strings.Cut(field, " ")
		if key == "worktree" {
			list = append(list, Worktree{Path: filepath.Clean(val)})
			cur = &list[len(list)-1]
			continue
		}
		if cur == nil {
			return nil, envelope.New(envelope.CodeInternal, "git worktree list: field %q outside an entry", key)
		}
		switch key {
		case "HEAD":
			cur.Head = val
		case "branch":
			cur.Branch = val
		case "bare":
			cur.Bare = true
		case "locked":
			cur.Locked, cur.LockReason = true, val
		case "prunable":
			cur.Prunable = true
		}
	}
	if len(list) == 0 {
		return nil, envelope.New(envelope.CodeInternal, "git worktree list printed no worktrees")
	}
	return list, nil
}

// Commit resolves rev to a full commit id. found is false when rev names
// no commit (rev-parse --verify --quiet exits 1).
func (r Runner) Commit(ctx context.Context, rev string) (sha string, found bool, err error) {
	out, status, err := r.exec(ctx, newCmd("rev-parse", "--verify", "--quiet", rev+"^{commit}"))
	if status == 1 {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return strings.TrimSpace(string(out)), true, nil
}

// Changes lists the paths `git status` reports in this worktree: modified,
// staged, and untracked, never ignored ones (warm caches stay invisible).
func (r Runner) Changes(ctx context.Context) ([]string, error) {
	return r.changes(ctx, "normal")
}

// ChangesAll is Changes with every untracked file listed on its own
// (--untracked-files=all). A path ending in "/" is then always a nested
// repository git does not descend into, never a directory of plain files.
func (r Runner) ChangesAll(ctx context.Context) ([]string, error) {
	return r.changes(ctx, "all")
}

func (r Runner) changes(ctx context.Context, untracked string) ([]string, error) {
	out, err := r.Run(ctx, newCmd("status", "--porcelain=v1", "-z", "--untracked-files="+untracked))
	if err != nil {
		return nil, err
	}
	var paths []string
	fields := strings.Split(string(out), "\x00")
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if len(f) < 4 {
			continue
		}
		paths = append(paths, f[3:])
		// A rename or copy is followed by its source path.
		if f[0] == 'R' || f[0] == 'C' {
			i++
		}
	}
	return paths, nil
}

// Stranded reports whether commit sha has history no branch, tag, or
// remote-tracking ref reaches: work that only a detached HEAD keeps.
func (r Runner) Stranded(ctx context.Context, sha string) (bool, error) {
	out, err := r.Run(ctx, newCmd("rev-list", "--max-count=1", sha, "--not", "--branches", "--tags", "--remotes", originTagsGlob))
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// Unpublished reports whether commit sha has history no remote-tracking
// ref reaches: work that exists only in this repository.
func (r Runner) Unpublished(ctx context.Context, sha string) (bool, error) {
	out, err := r.Run(ctx, newCmd("rev-list", "--max-count=1", sha, "--not", "--remotes", originTagsGlob))
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// StoredRef is one ref of a repository: its name, the object it names
// (a tag object for an annotated tag), and the commit it peels to ("" when
// it names no commit: a tag of a tree or a blob).
type StoredRef struct{ Name, Object, Commit string }

// refsFormat prints, NUL-separated, a ref's name, its object's type and id,
// and for a tag the type and id of the object it peels to.
const refsFormat = "--format=%(refname)%00%(objecttype)%00%(objectname)%00%(*objecttype)%00%(*objectname)"

// Refs lists every ref (branches, tags, remote-tracking refs, notes,
// stash, and any other namespace), each peeled to the commit it names.
func (r Runner) Refs(ctx context.Context) ([]StoredRef, error) {
	out, err := r.Run(ctx, newCmd("for-each-ref", refsFormat))
	if err != nil {
		return nil, err
	}
	var refs []StoredRef
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(line, "\x00")
		if len(f) != 5 {
			continue
		}
		ref := StoredRef{Name: f[0], Object: f[2]}
		switch {
		case f[1] == "commit":
			ref.Commit = f[2]
		case f[3] == "commit":
			ref.Commit = f[4]
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

// IndexMatchesHead reports whether the index records exactly HEAD's tree:
// nothing is staged (diff-index exits 1 when something is). The "--" keeps
// HEAD a revision where a file named HEAD sits in the worktree (a module
// store read through InGitDir is its own worktree).
func (r Runner) IndexMatchesHead(ctx context.Context) (bool, error) {
	_, status, err := r.exec(ctx, newCmd("diff-index", "--cached", "--quiet", "HEAD", "--"))
	if status == 1 {
		return false, nil
	}
	return err == nil, err
}

// UnpushedLimit bounds the commits Unpushed lists.
const UnpushedLimit = 20

// unpushedCount asks rev-list for one commit more than UnpushedLimit, so
// Unpushed can say the list is truncated.
const unpushedCount = "--max-count=21"

// Unpushed lists, newest first and at most UnpushedLimit, the commits of
// tip that no origin remote-tracking ref reaches, nor also when it is set
// (a commit that history the caller counts as delivered). truncated says
// there are more.
func (r Runner) Unpushed(ctx context.Context, tip, also string) (commits []string, truncated bool, err error) {
	args := []string{unpushedCount, tip, "--not", "--remotes=origin"}
	if also != "" {
		args = append(args, also)
	}
	out, err := r.Run(ctx, newCmd("rev-list", args...))
	if err != nil {
		return nil, false, err
	}
	commits = strings.Fields(string(out))
	if len(commits) > UnpushedLimit {
		return commits[:UnpushedLimit], true, nil
	}
	return commits, false, nil
}

// Beyond lists tip's commits that target does not contain (at most
// UnpushedLimit, truncated beyond): a release with no origin keeps only
// what its target holds. target "" lists tip's whole history.
func (r Runner) Beyond(ctx context.Context, tip, target string) (commits []string, truncated bool, err error) {
	args := []string{unpushedCount, tip}
	if target != "" {
		args = append(args, "--not", target)
	}
	out, err := r.Run(ctx, newCmd("rev-list", args...))
	if err != nil {
		return nil, false, err
	}
	commits = strings.Fields(string(out))
	if len(commits) > UnpushedLimit {
		return commits[:UnpushedLimit], true, nil
	}
	return commits, false, nil
}

// MergeBases lists every best common ancestor of commits a and b
// (merge-base --all): one for ordinary history, several after criss-cross
// merges, none when they share no history (merge-base exits 1).
func (r Runner) MergeBases(ctx context.Context, a, b string) ([]string, error) {
	out, status, err := r.exec(ctx, newCmd("merge-base", "--all", a, b))
	if status == 1 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

// ChangedPaths lists every path whose tree entry differs between commits
// from and to: its mode, its object id (a gitlink's commit included), or
// its presence. It recurses into trees and detects no renames; with trees,
// a tree that differs is listed at its own path too (so a file in one
// commit and a directory in the other differ at that path). diff-tree is
// plumbing and compares object ids alone, so no diff config, attribute,
// textconv, or merge driver is read, and nothing is written.
func (r Runner) ChangedPaths(ctx context.Context, from, to string, trees bool) ([]string, error) {
	args := []string{"-r", "-z", "--no-renames", "--name-only", "--ignore-submodules=none", from, to}
	if trees {
		args = append([]string{"-r", "-t"}, args[1:]...)
	}
	out, err := r.Run(ctx, newCmd("diff-tree", args...))
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// RemoteHead asks origin for its default branch and tip (read-only).
func (r Runner) RemoteHead(ctx context.Context) (branch, sha string, err error) {
	out, err := r.Run(ctx, newCmd("ls-remote", "--symref", "origin", "HEAD"))
	if err != nil {
		return "", "", err
	}
	for _, line := range strings.Split(string(out), "\n") {
		left, right, _ := strings.Cut(line, "\t")
		if right != "HEAD" {
			continue
		}
		if ref, ok := strings.CutPrefix(left, "ref: "); ok {
			branch = strings.TrimPrefix(ref, "refs/heads/")
		} else if IsFullOID(left) {
			sha = left
		}
	}
	if branch == "" || sha == "" {
		return "", "", envelope.New(envelope.CodeGitFailed, "git ls-remote --symref origin HEAD named no default branch").
			WithDetails(map[string]any{"stdout": bounded(string(out))})
	}
	return branch, sha, nil
}

// RemoteBranch asks origin where its branch is (read-only). found is false
// when origin answers without it.
func (r Runner) RemoteBranch(ctx context.Context, branch string) (sha string, found bool, err error) {
	ref := "refs/heads/" + branch
	out, err := r.Run(ctx, newCmd("ls-remote", "origin", ref))
	if err != nil {
		return "", false, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		oid, name, _ := strings.Cut(line, "\t")
		if name == ref && IsFullOID(oid) {
			return oid, true, nil
		}
	}
	return "", false, nil
}

// FetchBranch fetches origin's branch, updating its remote-tracking ref
// through the configured refspec.
func (r Runner) FetchBranch(ctx context.Context, branch string) error {
	_, err := r.Run(ctx, newCmd("fetch", "--quiet", "origin", branch))
	return err
}

// The refspecs FetchOrigin fetches: every branch of origin into
// refs/remotes/origin/*, and every tag into OriginTagsNS, a namespace only
// git-slot writes. It is not under refs/remotes, where a remote the user
// named origin-tags would keep its tracking refs, nor refs/tags, which
// would read as this repository's own tags; the forced update reaches no
// ref outside it.
const (
	OriginBranches = "+refs/heads/*:refs/remotes/origin/*"
	OriginTagsNS   = "refs/git-slot/origin-tags/"
	OriginTags     = "+refs/tags/*:" + OriginTagsNS + "*"
	originTagsGlob = "--glob=" + OriginTagsNS + "*"
)

// FetchOrigin fetches origin's branches and tags into remote-tracking refs:
// what proves that origin has a commit (OriginHas).
func (r Runner) FetchOrigin(ctx context.Context) error {
	_, err := r.Run(ctx, newCmd("fetch", "--quiet", "--no-tags", "origin", OriginBranches, OriginTags))
	return err
}

// OriginHas reports whether a branch or a tag origin had at the last
// FetchOrigin reaches commit sha.
func (r Runner) OriginHas(ctx context.Context, sha string) (bool, error) {
	out, err := r.Run(ctx, newCmd("rev-list", "--max-count=1", sha, "--not", "--remotes=origin", originTagsGlob))
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) == "", nil
}

// ObjectID resolves a full ref name to the object it names, unpeeled (a tag
// object for an annotated tag). found is false when the ref does not exist.
func (r Runner) ObjectID(ctx context.Context, ref string) (oid string, found bool, err error) {
	out, status, err := r.exec(ctx, newCmd("rev-parse", "--verify", "--quiet", ref))
	if status == 1 {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return strings.TrimSpace(string(out)), true, nil
}

// LocalRemoteHead reads the local refs/remotes/origin/HEAD without the
// network. found is false when it is not set.
func (r Runner) LocalRemoteHead(ctx context.Context) (branch, sha string, found bool, err error) {
	out, status, err := r.exec(ctx, newCmd("rev-parse", "--verify", "--quiet", "--symbolic-full-name", "refs/remotes/origin/HEAD"))
	if status == 1 {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	ref := strings.TrimSpace(string(out))
	branch, ok := strings.CutPrefix(ref, "refs/remotes/origin/")
	if !ok || branch == "HEAD" {
		return "", "", false, nil
	}
	sha, found, err = r.Commit(ctx, ref)
	return branch, sha, found, err
}

// Upstream is branch's upstream ref ("refs/remotes/origin/main"), or "".
func (r Runner) Upstream(ctx context.Context, branch string) (string, error) {
	out, err := r.Run(ctx, newCmd("branch", "--list", "--format=%(upstream)", branch))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// UnsetUpstream removes branch's upstream.
func (r Runner) UnsetUpstream(ctx context.Context, branch string) error {
	_, err := r.Run(ctx, newCmd("branch", "--unset-upstream", branch))
	return err
}

// AddLockedDetached creates a worktree at path, detached at sha and locked
// with reason in the same command, so it is never unlocked.
func (r Runner) AddLockedDetached(ctx context.Context, path, sha, reason string) error {
	_, err := r.Run(ctx, newCmd("worktree", "add", "--quiet", "--detach", "--lock", "--reason", reason, path, sha))
	return err
}

// Every switch passes --no-recurse-submodules: git-slot moves each
// submodule itself, in its own order, so a submodule.recurse setting must
// not move them behind its back. Every switch also passes
// --no-overwrite-ignore: when the target tracks a path where the worktree
// holds an ignored file, git refuses and changes nothing instead of
// overwriting the file (invariant I3: ignored files are warm caches).

// SwitchTo checks out the existing local branch; it never guesses a
// tracking branch from a remote one.
func (r Runner) SwitchTo(ctx context.Context, branch string) error {
	_, err := r.Run(ctx, newCmd("switch", "--quiet", "--no-recurse-submodules", "--no-overwrite-ignore", "--no-guess", branch))
	return err
}

// SwitchNew creates branch at sha without an upstream and checks it out.
func (r Runner) SwitchNew(ctx context.Context, branch, sha string) error {
	_, err := r.Run(ctx, newCmd("switch", "--quiet", "--no-recurse-submodules", "--no-overwrite-ignore", "--no-guess", "--no-track", "-c", branch, sha))
	return err
}

// Detach checks out sha with a detached HEAD.
func (r Runner) Detach(ctx context.Context, sha string) error {
	_, err := r.Run(ctx, newCmd("switch", "--quiet", "--no-recurse-submodules", "--no-overwrite-ignore", "--detach", sha))
	return err
}

// RestoreTracked builds
// `git restore --source=HEAD --staged --worktree --no-recurse-submodules -- .`:
// every tracked path, staged and in the worktree, back to HEAD. It discards
// work, so it runs only With(AllowDiscard).
func RestoreTracked() Cmd { return newCmd("restore", discardRestore...) }

// LockWorktree locks the worktree at path with reason.
func (r Runner) LockWorktree(ctx context.Context, path, reason string) error {
	_, err := r.Run(ctx, newCmd("worktree", "lock", "--reason", reason, path))
	return err
}

// UnlockWorktree unlocks the worktree at path.
func (r Runner) UnlockWorktree(ctx context.Context, path string) error {
	_, err := r.Run(ctx, newCmd("worktree", "unlock", path))
	return err
}

// RemoveWorktree removes a clean, unlocked worktree; git refuses a dirty
// one (never --force).
func (r Runner) RemoveWorktree(ctx context.Context, path string) error {
	_, err := r.Run(ctx, newCmd("worktree", "remove", path))
	return err
}

// KV is one config entry; a key may repeat. Implicit marks a key written
// without "=", which git reads as true.
type KV struct {
	Key, Value string
	Implicit   bool
}

// ConfigList is every config entry git sees here, in git's order (system,
// global, repository, worktree), keys as git prints them.
func (r Runner) ConfigList(ctx context.Context) ([]KV, error) {
	out, err := r.Run(ctx, newCmd("config", "--null", "--list"))
	if err != nil {
		return nil, err
	}
	return parseConfig(out), nil
}

// Gitmodules reads the .gitmodules that commit records. found is false
// when the commit has none, or is not here (a dry run plans a commit it
// did not fetch); a commit that is here but whose tree cannot be read (a
// partial clone's missing object under Proof) is an error, not "none".
func (r Runner) Gitmodules(ctx context.Context, commit string) (entries []KV, found bool, err error) {
	ls, err := r.Run(ctx, newCmd("ls-tree", "-z", "--full-tree", commit, ".gitmodules"))
	if err != nil {
		if _, here, cerr := r.Commit(ctx, commit); cerr != nil || !here {
			return nil, false, cerr
		}
		return nil, false, err
	}
	if len(ls) == 0 {
		return nil, false, nil
	}
	out, err := r.Run(ctx, newCmd("config", "--null", "--list", "--blob="+commit+":.gitmodules"))
	if err != nil {
		return nil, false, err
	}
	return parseConfig(out), true, nil
}

// parseConfig splits `config --null --list`: "key\nvalue\0" per entry, or
// "key\0" for a key without a value.
func parseConfig(out []byte) []KV {
	var kvs []KV
	for _, rec := range strings.Split(string(out), "\x00") {
		if rec == "" {
			continue
		}
		k, v, hasValue := strings.Cut(rec, "\n")
		kvs = append(kvs, KV{Key: k, Value: v, Implicit: !hasValue})
	}
	return kvs
}

// Gitlinks maps each of paths that commit records as a submodule (a
// gitlink) to the commit it records. Paths it records otherwise, or not
// at all, are absent.
func (r Runner) Gitlinks(ctx context.Context, commit string, paths []string) (map[string]string, error) {
	out := map[string]string{}
	if len(paths) == 0 {
		return out, nil
	}
	b, err := r.Run(ctx, newCmd("ls-tree", append([]string{"-z", "--full-tree", commit}, paths...)...))
	if err != nil {
		return nil, err
	}
	for _, rec := range strings.Split(string(b), "\x00") {
		meta, path, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if ok && len(f) == 3 && f[0] == "160000" && f[1] == "commit" {
			out[path] = f[2]
		}
	}
	return out, nil
}

// IsAncestor reports whether commit a is an ancestor of (or equal to) b.
// Both must be in the repository.
func (r Runner) IsAncestor(ctx context.Context, a, b string) (bool, error) {
	_, status, err := r.exec(ctx, newCmd("merge-base", "--is-ancestor", a, b))
	if status == 1 {
		return false, nil
	}
	return err == nil, err
}

// HeadBranch is the branch HEAD is on ("" when detached) and HEAD's commit
// ("" when unborn).
func (r Runner) HeadBranch(ctx context.Context) (branch, sha string, err error) {
	// One git process for both; it fails when HEAD is unborn (or git cannot
	// run here), and the two single reads below then tell which.
	if out, err := r.Run(ctx, newCmd("rev-parse", "HEAD^{commit}", "--symbolic-full-name", "HEAD")); err == nil {
		sha, ref, ok := strings.Cut(strings.TrimSpace(string(out)), "\n")
		if ok && IsFullOID(sha) {
			if ref == "HEAD" {
				ref = ""
			}
			return strings.TrimPrefix(ref, "refs/heads/"), sha, nil
		}
	}
	out, status, err := r.exec(ctx, newCmd("rev-parse", "--verify", "--quiet", "--symbolic-full-name", "HEAD"))
	if err != nil && status != 1 {
		return "", "", err
	}
	branch = strings.TrimPrefix(strings.TrimSpace(string(out)), "refs/heads/")
	if branch == "HEAD" {
		branch = ""
	}
	sha, _, err = r.Commit(ctx, "HEAD")
	return branch, sha, err
}

// EmptyTree reports whether HEAD's tree is empty (or HEAD is unborn).
func (r Runner) EmptyTree(ctx context.Context) (bool, error) {
	out, status, err := r.exec(ctx, newCmd("rev-parse", "--verify", "--quiet", "HEAD^{tree}"))
	if status == 1 {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	switch strings.TrimSpace(string(out)) {
	case "4b825dc642cb6eb9a060e54bf8d69288fbee4904", "6ef19b41225c5369f1c104d45d8d85efa9b057b53b14b4b9b939dd74decc5321":
		return true, nil
	}
	return false, nil
}

// IndexEmpty reports whether the index lists no path (`git ls-files` is
// empty), as after a clone that stopped before its checkout.
func (r Runner) IndexEmpty(ctx context.Context) (bool, error) {
	out, err := r.Run(ctx, newCmd("ls-files", "-z"))
	return len(out) == 0, err
}

// Ref is one local branch.
type Ref struct{ Name, SHA, Upstream string }

// branchesFormat prints, NUL-separated, a branch's full name, commit, and
// upstream ref ("" for none).
const branchesFormat = "--format=%(refname)%00%(objectname)%00%(upstream)"

// LocalBranches lists refs/heads/*. It reads them with for-each-ref, not
// `git branch`, which fails outright when HEAD names an invalid ref (git
// clone points HEAD at refs/heads/.invalid until its fetch ends).
func (r Runner) LocalBranches(ctx context.Context) ([]Ref, error) {
	out, err := r.Run(ctx, newCmd("for-each-ref", branchesFormat, "refs/heads/"))
	if err != nil {
		return nil, err
	}
	var refs []Ref
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(line, "\x00")
		if len(f) != 3 || !strings.HasPrefix(f[0], "refs/heads/") {
			continue
		}
		refs = append(refs, Ref{Name: strings.TrimPrefix(f[0], "refs/heads/"), SHA: f[1], Upstream: f[2]})
	}
	return refs, nil
}

// DeleteBranch deletes branch only while it still points at tip (CAS).
func (r Runner) DeleteBranch(ctx context.Context, branch, tip string) error {
	_, err := r.Run(ctx, newCmd("update-ref", "-d", "refs/heads/"+branch, tip))
	return err
}

// MoveBranch points branch at to only while it still points at from (CAS).
func (r Runner) MoveBranch(ctx context.Context, branch, to, from string) error {
	_, err := r.Run(ctx, newCmd("update-ref", "refs/heads/"+branch, to, from))
	return err
}

// CloneSeed makes a hardlink clone (never --shared: its objects must not
// depend on the source) of the local repository src at path, with its git
// dir at gitDir and no checkout. Its remote is SeedRemote, so dropping that
// remote later drops every ref the source lent. Run in path's parent repo.
func (r Runner) CloneSeed(ctx context.Context, src, gitDir, path string) error {
	_, err := r.Run(ctx, newCmd("clone", "--quiet", "--no-checkout", "--origin="+SeedRemote, "--separate-git-dir="+gitDir, src, path))
	return err
}

// CloneRemote clones url at path, git dir at gitDir, without a checkout.
func (r Runner) CloneRemote(ctx context.Context, url, gitDir, path string) error {
	_, err := r.Run(ctx, newCmd("clone", "--quiet", "--no-checkout", "--separate-git-dir="+gitDir, url, path))
	return err
}

// DropSeed removes SeedRemote with its refs and configuration.
func (r Runner) DropSeed(ctx context.Context) error {
	_, err := r.Run(ctx, newCmd("remote", "remove", SeedRemote))
	return err
}

// AddOrigin records url as origin; it fetches nothing.
func (r Runner) AddOrigin(ctx context.Context, url string) error {
	_, err := r.Run(ctx, newCmd("remote", "add", "origin", url))
	return err
}

// FetchObject fetches commit oid from src (origin, or an absolute path to a
// local repository) without updating any ref.
func (r Runner) FetchObject(ctx context.Context, src, oid string) error {
	_, err := r.Run(ctx, newCmd("fetch", "--quiet", src, oid))
	return err
}

// ResetIndex reads HEAD into the index (a mixed reset) without touching the
// worktree. It is only for an index that lists nothing, where it unstages
// nothing; the caller checks that.
func (r Runner) ResetIndex(ctx context.Context) error {
	_, err := r.Run(ctx, newCmd("reset", "--quiet"))
	return err
}

// RestoreMissing writes every file the index lists that is missing from the
// worktree. A file already there is kept as it is (it shows as modified
// when it differs), so nothing is overwritten. checkout-index exits 1 when
// it skipped such a file; the files it could write are written either way.
func (r Runner) RestoreMissing(ctx context.Context) error {
	_, status, err := r.exec(ctx, newCmd("checkout-index", "--all", "--quiet"))
	if status == 1 {
		return nil
	}
	return err
}

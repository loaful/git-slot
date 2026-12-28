package gitx

import (
	"strings"
	"testing"
)

// argv splits s into a Cmd; the word O stands for a full object id.
func argv(s string) Cmd {
	f := strings.Fields(s)
	for i, w := range f {
		if w == "O" {
			f[i] = "0123456789abcdef0123456789abcdef01234567"
		}
	}
	return newCmd(f[0], f[1:]...)
}

// forbidden are the argv forms spec I2 bans, plus the evasions a denylist
// misses (git accepts unambiguous long-option prefixes and short clusters).
// Each must be refused with and without AllowDiscard.
var forbidden = []string{
	"reset --hard", "reset --hard HEAD", "reset --har", "reset --merge", "reset HEAD~1",
	"checkout -f main", "checkout --force main", "checkout -qf main", "checkout --forc main",
	"checkout -- .", "checkout file.txt", "checkout main -- file.txt", "checkout --detach main -- file.txt",
	"switch -f main", "switch --force main", "switch -qf main", "switch --discard-changes main",
	"switch --discard-c main", "switch -C b", "switch --force-create b", "switch -c b -f",
	"branch -D b", "branch -d b", "branch --delete b", "branch -qD b", "branch --del b",
	"branch -f b HEAD", "branch --force b HEAD", "branch -M a b", "branch -C a b",
	"worktree remove --force p", "worktree remove -f p", "worktree remove -ff p", "worktree remove --forc p",
	"worktree add -f p", "worktree add --force p main",
	"submodule deinit x", "submodule deinit --all", "submodule foreach rm",
	"stash", "stash push", "stash pop", "stash drop",
	"clean -x", "clean -fdx", "clean -xdf", "clean -X", "clean -fdX", "clean -fd -x", "clean -ffd",
	"clean -fd -e -x", "clean -fd .", "clean -n",
	"clean -fd -e !*", "clean -fd -e *", "clean -fd -e !build", "clean -fd -e a/../b", "clean -fd -e ../x",
	"clean -fd -e #x", "clean -fd -e [ab]", "clean -fd -e a?", "clean -fd -e a\\b", "clean -fd -e a//b",
	"clean -fd -e orphan", "clean -fd -e /*/", "clean -fd -e /!x/", "clean -fd -e /a/../b/", "clean -fd -e /.git/",
	"clean -fd -e //", "clean -fd -e /a\\/", "clean -fd -e /a//b/",
	"clone --shared a b", "clone -s a b", "clone --shar a b", "clone -sn a b",
	"clone --reference r a b", "clone --reference-if-able r a b",
	"restore .", "restore --staged .", "restore --source=HEAD~1 --staged --worktree -- .",
	"restore --source=HEAD --staged --worktree -- src", "restore --source=HEAD --worktree -- .",
	"update-ref -d refs/heads/b", "update-ref refs/heads/b 1234", "update-ref --stdin",
	"gc --prune=now", "prune", "reflog expire --all", "push origin main", "filter-branch",
	"config core.hooksPath /tmp", "-c alias.x=reset", "--git-dir=/x status",
	"rev-parse --git-common-dir --force",
	"ls-remote origin HEAD", "ls-remote --symref upstream HEAD", "ls-remote --symref origin main",
	"ls-remote --upload-pack=x --symref origin HEAD", "ls-remote --symref --exec=x origin HEAD",
	"fetch origin", "fetch --quiet origin +main", "fetch --quiet origin main:main", "fetch --quiet origin refs/heads/main:refs/remotes/origin/main",
	"fetch --quiet --force origin main", "fetch --quiet --prune origin main", "fetch --quiet --upload-pack=x origin main",
	"fetch --quiet other main", "fetch --quiet origin main extra", "fetch --quiet origin -main", "fetch --all",
	"status", "status --porcelain=v1", "status --porcelain=v1 -z --untracked-files=normal path",
	"status --porcelain=v1 -z --untracked-files=normal --ignored", "status --porcelain=v2 -z --untracked-files=normal",
	"rev-list HEAD", "rev-list --max-count=1 HEAD --not --branches --tags --remotes",
	"diff-index --cached --quiet HEAD -- src", "diff-index --cached --quiet HEAD", "fetch --quiet --no-tags origin +refs/heads/*:refs/heads/*",
	"fetch --quiet --no-tags origin +refs/heads/*:refs/remotes/origin/* +refs/tags/*:refs/remotes/origin-tags/*", "rev-list --max-count=1 0123456789abcdef0123456789abcdef01234567 --not --glob=refs/heads/*",
	"rev-list --max-count=1 0123456789abcdef0123456789abcdef01234567 --all",
	"rev-list --max-count=1 0123456789abcdef0123456789abcdef01234567 --not --branches --tags --remotes --reflog",
	"rev-list --max-count=1 0123456789abcdef0123456789abcdef01234567 --not --branches --tags",
	// s3: submodule forms. Each near-miss of an exact form is refused.
	"config --list", "config --null --get x", "config --null --list --global", "config --null --list x",
	"config --null --list --blob=HEAD:.gitmodules", "config --null --list --blob=0123456789abcdef0123456789abcdef01234567:x", "config --null --list --blob 0123456789abcdef0123456789abcdef01234567:.gitmodules",
	"ls-tree HEAD", "ls-tree -z --full-tree HEAD a", "ls-tree -z --full-tree -r 0123456789abcdef0123456789abcdef01234567", "ls-tree --full-tree -z 0123456789abcdef0123456789abcdef01234567 a",
	"ls-tree -z --full-tree 0123456789abcdef0123456789abcdef01234567 ../x", "ls-tree -z --full-tree 0123456789abcdef0123456789abcdef01234567 /abs", "ls-tree -z --full-tree 0123456789abcdef0123456789abcdef01234567 a//b",
	"ls-files", "ls-files -z --others", "ls-files -z -s",
	"merge-base --is-ancestor HEAD main", "merge-base --is-ancestor 0123456789abcdef0123456789abcdef01234567 0123456789abcdef0123456789abcdef01234567 0123456789abcdef0123456789abcdef01234567",
	"reset", "reset --quiet HEAD", "reset --quiet --soft", "reset -q",
	"checkout-index --all", "checkout-index --all --quiet --force", "checkout-index -f -a", "checkout-index --all --quiet x",
	"remote remove origin", "remote rm git-slot-seed", "remote add upstream x", "remote add origin -x", "remote set-url origin x", "remote -v",
	"remote add origin x y",
	"fetch --quiet relative/path 0123456789abcdef0123456789abcdef01234567", "fetch --quiet /abs/../x 0123456789abcdef0123456789abcdef01234567", "fetch --quiet /abs main", "fetch --quiet origin 0123456789abcdef0123456789abcdef01234567 extra",
	"switch --no-recurse-submodules -f 0123456789abcdef0123456789abcdef01234567", "clone --recurse-submodules a b",
	// s4: park's delivery oracle. Each near-miss of an exact form is refused.
	"merge-base O O", "merge-base --all HEAD main", "merge-base --all O O O", "merge-base HEAD main", "merge-base O O O", "merge-base --octopus O O",
	"rev-list --max-count=21 O --not --remotes", "rev-list --max-count=21 O --not --remotes=upstream", "rev-list --max-count=21 O --not --remotes=*",
	"rev-list --max-count=22 O --not --remotes=origin", "rev-list --max-count=21 O --not --remotes=origin --all", "rev-list --max-count=21 O --not --remotes=origin HEAD",
	"rev-list --max-count=21 O --remotes=origin", "rev-list --max-count=21 O --not O O", "rev-list --max-count=21 HEAD", "rev-list --max-count=21 O --not HEAD", "rev-list --max-count=21 O O", "rev-list O --not O", "rev-list O --not O O", "rev-list O O", "rev-list HEAD --not O", "rev-list O --not --remotes origin",
	"rev-list --max-count=1 O --not --branches --tags --remotes=origin",
	"diff-tree -p O O", "diff-tree -p --full-index HEAD main", "diff-tree -p --full-index --output=/tmp/x O O", "diff-tree -p --full-index --ext-diff O O",
	"diff-tree -p --full-index --textconv O O", "diff-tree --stdin -p", "diff-tree --stdin -p --full-index --binary", "diff-tree --stdin -p --full-index O",
	"diff-tree -p --full-index O O", "diff-tree --stdin -p --full-index", "diff-tree -r -z --name-only O O", "diff-tree -r -z --no-renames --name-only O O",
	"diff-tree -r -z --no-renames --name-only --ignore-submodules=dirty O O", "diff-tree -r -z --no-renames --name-only --ignore-submodules=none HEAD main",
	"diff-tree -r -z --no-renames --name-only --ignore-submodules=none --ext-diff O O", "diff-tree -r -z --no-renames --name-only --ignore-submodules=none O O O",
	"diff-tree -r --no-renames --name-only --ignore-submodules=none O O", "diff-tree -r -z -M --name-only --ignore-submodules=none O O",
	"diff-tree -t -z --no-renames --name-only --ignore-submodules=none O O", "diff-tree -r -t -z --no-renames --name-only --ignore-submodules=none O O O",
	"diff-tree -r -t -z --no-renames --name-only --ignore-submodules=dirty O O",
	"patch-id", "patch-id --stable", "patch-id --unstable", "patch-id --stable --verbose", "patch-id --stable x",
	"switch --overwrite-ignore --detach O", "status --porcelain=v1 -z --untracked-files=all --ignored", "status --porcelain=v1 -z --untracked-files=no",
}

func TestForbiddenArgvRefused(t *testing.T) {
	for _, s := range forbidden {
		for _, caps := range []Capability{0, AllowDiscard} {
			if err := check(argv(s).With(caps)); err == nil {
				t.Errorf("git %s (caps %d) was allowed", s, caps)
			}
		}
	}
}

// discardForms are the only argv forms that discard work; each passes only
// with AllowDiscard.
var discardForms = []string{
	"restore --source=HEAD --staged --worktree --no-recurse-submodules -- .",
	"clean -fd",
	"clean -fd -e /orphan/",
	"clean -fd -e /a/b/ -e /c/",
	"clean -fd -e /libs/old/ -e /.hidden/",
	"clean -fd -e /\\!x/ -e /a\\*/",
}

func TestForbiddenArgvDiscardNeedsCapability(t *testing.T) {
	for _, s := range discardForms {
		err := check(argv(s))
		if err == nil {
			t.Errorf("git %s passed without AllowDiscard", s)
		} else if !strings.Contains(err.Error(), "AllowDiscard") {
			t.Errorf("git %s refusal does not name AllowDiscard: %v", s, err)
		}
		if err := check(argv(s).With(AllowDiscard)); err != nil {
			t.Errorf("git %s refused with AllowDiscard: %v", s, err)
		}
	}
}

// safeNeighbours are near relatives of forbidden forms that later Slices
// need; they prove the guard discriminates instead of refusing everything.
var safeNeighbours = []string{
	"rev-parse --path-format=absolute --git-common-dir",
	"rev-parse --show-toplevel",
	"rev-parse --verify -q HEAD",
	"rev-parse HEAD^{commit} --symbolic-full-name HEAD",
	"switch --detach main",
	"switch -c b --no-track origin/main",
	"switch --create=b --no-track HEAD",
	"switch -qc b HEAD",
	"checkout --detach 0123abcd",
	"branch --no-track b HEAD",
	"branch --unset-upstream b",
	"branch --show-current",
	"worktree add --detach --lock --reason git-slot:free p HEAD",
	"worktree remove p",
	"worktree lock --reason=git-slot:attached p",
	"worktree unlock p",
	"worktree list --porcelain",
	"submodule status --recursive",
	"clone --no-checkout --separate-git-dir d a b",
	"clone -nq a b",
	"ls-remote --symref origin HEAD",
	"fetch --quiet origin main",
	"fetch --quiet origin release/2.0",
	"fetch --quiet --no-tags origin +refs/heads/*:refs/remotes/origin/* +refs/tags/*:refs/git-slot/origin-tags/*",
	"for-each-ref --format=%(refname)%00%(objecttype)%00%(objectname)%00%(*objecttype)%00%(*objectname)",
	"for-each-ref --format=%(refname)%00%(objectname)%00%(upstream) refs/heads/",
	"diff-index --cached --quiet HEAD --",
	"rev-list --max-count=1 0123456789abcdef0123456789abcdef01234567 --not --remotes=origin --glob=refs/git-slot/origin-tags/*",
	"ls-remote origin refs/heads/feat/login",
	"rev-list --max-count=1 0123456789abcdef0123456789abcdef01234567 --not --remotes --glob=refs/git-slot/origin-tags/*",
	"status --porcelain=v1 -z --untracked-files=normal",
	"rev-list --max-count=1 0123456789abcdef0123456789abcdef01234567 --not --branches --tags --remotes --glob=refs/git-slot/origin-tags/*",
	"rev-parse --verify --quiet --symbolic-full-name refs/remotes/origin/HEAD",
	"branch --list --format=%(upstream) b",
	"switch --quiet --no-guess b",
	"switch --quiet --no-guess --no-track -c b 0123456789abcdef0123456789abcdef01234567",
	"worktree lock --reason git-slot:free p",
	"config --null --list", "config --null --list --blob=0123456789abcdef0123456789abcdef01234567:.gitmodules",
	"ls-tree -z --full-tree 0123456789abcdef0123456789abcdef01234567 libs/a deep/n c", "ls-tree -z --full-tree 0123456789abcdef0123456789abcdef01234567",
	"ls-files -z", "merge-base --is-ancestor 0123456789abcdef0123456789abcdef01234567 0123456789abcdef0123456789abcdef01234567", "reset --quiet", "checkout-index --all --quiet",
	"remote remove git-slot-seed", "remote add origin ../x.git", "remote add origin git@host:a/b.git", "remote add origin /p/with/x.git",
	"fetch --quiet /abs/store/modules/a 0123456789abcdef0123456789abcdef01234567", "fetch --quiet origin 0123456789abcdef0123456789abcdef01234567",
	"switch --quiet --no-recurse-submodules --detach 0123456789abcdef0123456789abcdef01234567", "switch --quiet --no-recurse-submodules --no-guess b",
	"clone --quiet --no-checkout --origin=git-slot-seed --separate-git-dir=/x/modules/a /src/a p",
	"clone --quiet --no-checkout --separate-git-dir=/x/modules/a git@host:a/b.git p",
	// s4: park.
	"merge-base --all O O",
	"rev-list --max-count=21 O --not --remotes=origin", "rev-list --max-count=21 O --not --remotes=origin O", "rev-list --max-count=21 O --not O", "rev-list --max-count=21 O",
	"diff-tree -r -z --no-renames --name-only --ignore-submodules=none O O",
	"diff-tree -r -t -z --no-renames --name-only --ignore-submodules=none O O",
	"switch --quiet --no-recurse-submodules --no-overwrite-ignore --detach O",
	"status --porcelain=v1 -z --untracked-files=all",
}

func TestForbiddenArgvSafeNeighboursPass(t *testing.T) {
	for _, s := range safeNeighbours {
		if err := check(argv(s)); err != nil {
			t.Errorf("git %s refused: %v", s, err)
		}
	}
}

// TestForbiddenArgvDenylistOutranksAllowlist: a later Slice that adds a
// forbidden option to a subcommand's allowlist must still be refused.
func TestForbiddenArgvDenylistOutranksAllowlist(t *testing.T) {
	for sub, opts := range denied {
		r, ok := rules[sub]
		if !ok {
			continue
		}
		for _, o := range opts {
			for _, sr := range append([]rule{r}, values(r.subs)...) {
				if sr.allows(o) {
					t.Errorf("%s: denied option %s is also allowlisted", sub, o)
				}
			}
		}
	}
	saved := rules["switch"]
	defer func() { rules["switch"] = saved }()
	widened := saved
	widened.long = map[string]bool{"force": false, "detach": false}
	rules["switch"] = widened
	if err := check(argv("switch --force main")); err == nil || !strings.Contains(err.Error(), "I2") {
		t.Fatalf("an allowlisted --force must still be refused by the I2 denylist, got %v", err)
	}
}

func values(m map[string]rule) []rule {
	out := make([]rule, 0, len(m))
	for _, r := range m {
		out = append(out, r)
	}
	return out
}

// TestForbiddenArgvUpdateRefIsRealCAS: git treats an empty or all-zero old
// value of `update-ref -d` as "don't care", and resolves a symbolic one
// (refs/heads/b) to the current tip; each deletes unconditionally. Only a
// full, non-zero object id makes the delete a compare-and-swap.
func TestForbiddenArgvUpdateRefIsRealCAS(t *testing.T) {
	zero := strings.Repeat("0", 40)
	tip := "0123456789abcdef0123456789abcdef01234567"
	for _, c := range []Cmd{
		newCmd("update-ref", "-d", "refs/heads/b", ""),
		newCmd("update-ref", "-d", "refs/heads/b", zero),
		newCmd("update-ref", "-d", "refs/heads/b", strings.Repeat("0", 64)),
		newCmd("update-ref", "-d", "refs/heads/b", "refs/heads/b"),
		newCmd("update-ref", "-d", "refs/heads/b", "HEAD"),
		newCmd("update-ref", "-d", "refs/heads/b", "0123abcd"),
		newCmd("update-ref", "refs/heads/b", tip, ""),
		newCmd("update-ref", "refs/heads/b", tip, "main"),
		newCmd("update-ref", "refs/heads/b", "main", zero),
	} {
		if err := check(c); err == nil {
			t.Errorf("git %q was allowed", c.Argv())
		}
	}
	for _, c := range []Cmd{
		newCmd("update-ref", "-d", "refs/heads/b", tip),
		newCmd("update-ref", "refs/heads/b", tip, zero),
		newCmd("update-ref", "-m", "why", "refs/heads/b", tip, tip),
	} {
		if err := check(c); err != nil {
			t.Errorf("git %q refused: %v", c.Argv(), err)
		}
	}
}

func TestCleanUntrackedBuildsEscapedAnchoredPatterns(t *testing.T) {
	cases := map[string]string{
		"orphan module":  `/orphan\ module/`,
		"orphan module/": `/orphan\ module/`,
		"libs/old":       `/libs/old/`,
		"!*":             `/\!\*/`,
		"#x":             `/\#x/`,
		"a[b]?\\c":       `/a\[b\]\?\\c/`,
		"\u6a21\u5757":   "/\u6a21\u5757/",
		" lead":          `/\ lead/`,
	}
	for dir, want := range cases {
		c, err := CleanUntracked(dir)
		if err != nil {
			t.Errorf("CleanUntracked(%q): %v", dir, err)
			continue
		}
		if got := c.Argv(); len(got) != 4 || got[3] != want {
			t.Errorf("CleanUntracked(%q) = %q, want -e %q", dir, got, want)
		}
		if err := check(c.With(AllowDiscard)); err != nil {
			t.Errorf("guard refused the builder's own form for %q: %v", dir, err)
		}
	}
	for _, bad := range []string{"", "/abs", "../x", "a/../b", "./a", "a//b", ".git", ".GIT/x", "a\x00b", "a\nb", "a\u202eb", "a\x1bb"} {
		if _, err := CleanUntracked(bad); err == nil {
			t.Errorf("CleanUntracked(%q) accepted", bad)
		}
	}
}

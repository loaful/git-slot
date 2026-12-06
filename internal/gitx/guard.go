// Package gitx is the only place in git-slot that builds a git argv or runs
// git. Every Cmd passes check before it runs: a deny-by-default allowlist of
// subcommands and their exact options, under a hard denylist for the forms
// spec invariant I2 (no silent loss) bans. The two argv forms that discard
// work pass only with the AllowDiscard capability.
package gitx

import (
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/sanitize"
)

// Capability widens what check accepts for one Cmd.
type Capability uint8

// AllowDiscard admits exactly the two discard forms of `park --discard`:
// `restore --source=HEAD --staged --worktree --no-recurse-submodules -- .` and
// `clean -fd [-e <p>]...`.
const AllowDiscard Capability = 1

// Cmd is one git invocation: a subcommand and its arguments. It has no slot
// for git's global options (-C, -c, --git-dir), so config injection and
// directory redirection cannot be expressed; the Runner sets the directory.
// Only gitx builds Cmds.
type Cmd struct {
	sub  string
	args []string
	caps Capability
}

func newCmd(sub string, args ...string) Cmd {
	return Cmd{sub: sub, args: append([]string(nil), args...)}
}

// With returns c with caps added. Call sites that discard work name
// gitx.AllowDiscard explicitly.
func (c Cmd) With(caps Capability) Cmd {
	c.caps |= caps
	return c
}

// Argv is the command line after "git", for diagnostics.
func (c Cmd) Argv() []string { return append([]string{c.sub}, c.args...) }

// rule allowlists one subcommand's options. A long option maps to whether it
// takes a value ("--name v" or "--name=v"); so does a short option char.
type rule struct {
	long map[string]bool
	// inline are long options whose value is optional and only ever
	// inline: "--name" or "--name=v", never a separate word (git's
	// optional-argument options, such as rev-list --remotes[=<pattern>]).
	inline map[string]bool
	short  map[byte]bool
	// subs, when set, makes the first positional a nested command
	// (worktree add) with its own rule.
	subs map[string]rule
	// maxPos bounds positionals (-1: unbounded).
	maxPos int
	// endOfRevs admits a trailing "--" with nothing after it: it keeps a
	// revision such as HEAD from being read as a path, and names no path.
	endOfRevs bool
	// check validates the parsed command as a whole.
	check func(p parsed) error
}

func (r rule) allows(opt string) bool {
	if strings.HasPrefix(opt, "--") {
		_, ok := r.long[opt[2:]]
		return ok || r.inline[opt[2:]]
	}
	_, ok := r.short[opt[1]]
	return ok
}

type parsed struct {
	args   []string
	sub    string
	nested string
	flags  map[string]bool
	pos    []string
}

// denied are the options I2 bans, refused even if a later edit allowlists
// them. Long options are also refused as abbreviations ("--forc").
var denied = map[string][]string{
	"reset":    {"--hard", "--merge", "--keep"},
	"checkout": {"-f", "--force"},
	"switch":   {"-f", "--force", "--discard-changes", "-C", "--force-create"},
	"branch":   {"-d", "-D", "--delete", "-f", "--force", "-M", "-C"},
	"worktree": {"-f", "--force"},
	"clean":    {"-x", "-X"},
	"clone":    {"-s", "--shared", "--reference", "--reference-if-able"},
}

// bannedSubs are subcommands I2 bans outright.
var bannedSubs = map[string]bool{"stash": true}

// bannedNested are nested commands I2 bans.
var bannedNested = map[string]map[string]bool{"submodule": {"deinit": true, "foreach": true}}

func flags(longs ...string) map[string]bool {
	m := map[string]bool{}
	for _, l := range longs {
		name, takes := strings.CutSuffix(l, "=")
		m[name] = takes
	}
	return m
}

func shorts(spec string) map[byte]bool {
	m := map[byte]bool{}
	for i := 0; i < len(spec); i++ {
		if i+1 < len(spec) && spec[i+1] == ':' {
			m[spec[i]] = true
			i++
			continue
		}
		m[spec[i]] = false
	}
	return m
}

// rules is the allowlist. A Slice that needs a new argv form adds its exact
// options here and a builder beside Runner; TestForbiddenArgv* keep the
// denylist out of it.
var rules = map[string]rule{
	"rev-parse": {
		long:   flags("git-common-dir", "git-dir", "absolute-git-dir", "show-toplevel", "is-inside-work-tree", "verify", "quiet", "symbolic-full-name", "path-format="),
		short:  shorts("q"),
		maxPos: -1,
	},
	"switch": {
		long:   flags("detach", "create=", "no-track", "no-guess", "quiet", "no-recurse-submodules", "no-overwrite-ignore"),
		short:  shorts("c:q"),
		maxPos: 1,
	},
	"checkout": {
		long:   flags("detach", "quiet"),
		short:  shorts("q"),
		maxPos: 1,
		check: func(p parsed) error {
			if !p.flags["--detach"] {
				return fmt.Errorf("git checkout is allowed only as `checkout --detach <commit>`; a bare checkout of a path overwrites local changes")
			}
			return nil
		},
	},
	"branch": {
		long:   flags("no-track", "unset-upstream", "show-current", "list", "format=", "quiet"),
		short:  shorts("q"),
		maxPos: 2,
	},
	"worktree": {
		subs: map[string]rule{
			"add":    {long: flags("detach", "lock", "reason=", "no-checkout", "quiet"), short: shorts("q"), maxPos: 2},
			"list":   {long: flags("porcelain"), short: shorts("z"), maxPos: 0},
			"lock":   {long: flags("reason="), maxPos: 1},
			"unlock": {maxPos: 1},
			"remove": {maxPos: 1},
			"prune":  {maxPos: 0},
			"repair": {maxPos: -1},
		},
	},
	"submodule": {
		subs: map[string]rule{
			"status": {long: flags("recursive", "cached"), maxPos: -1},
		},
	},
	"clone": {
		long:   flags("no-checkout", "separate-git-dir=", "origin=", "quiet"),
		short:  shorts("no:q"),
		maxPos: 2,
	},
	"status": {
		long: flags("porcelain=", "untracked-files="), short: shorts("z"), maxPos: 0,
		check: oneOf(exactly("--porcelain=v1", "-z", "--untracked-files=normal"), exactly("--porcelain=v1", "-z", "--untracked-files=all")),
	},
	"rev-list": {
		long: flags("max-count=", "not", "branches", "tags"), inline: map[string]bool{"remotes": true, "glob": true}, maxPos: 2,
		check: oneOf(
			exactly("--max-count=1", argOID, "--not", "--branches", "--tags", "--remotes", originTagsGlob),
			exactly("--max-count=1", argOID, "--not", "--remotes", originTagsGlob),
			exactly("--max-count=1", argOID, "--not", "--remotes=origin", originTagsGlob),
			exactly(unpushedCount, argOID, "--not", "--remotes=origin"),
			exactly(unpushedCount, argOID, "--not", "--remotes=origin", argOID),
			exactly(unpushedCount, argOID, "--not", argOID),
			exactly(unpushedCount, argOID),
		),
	},
	"ls-remote": {
		long: flags("symref"), maxPos: 2,
		check: oneOf(exactly("--symref", "origin", "HEAD"), exactly("origin", argHeadRef)),
	},
	"fetch": {
		long: flags("quiet", "no-tags"), maxPos: 4,
		check: oneOf(exactly("--quiet", "origin", argBranch), exactly("--quiet", argSource, argOID), exactly("--quiet", "--no-tags", "origin", OriginBranches, OriginTags)),
	},
	"config": {
		long: flags("null", "list", "blob="), maxPos: 0,
		check: oneOf(exactly("--null", "--list"), exactly("--null", "--list", argGitmodulesBlob)),
	},
	"ls-tree": {
		long: flags("full-tree"), short: shorts("z"), maxPos: -1,
		check: func(p parsed) error {
			if len(p.args) < 3 || p.args[0] != "-z" || p.args[1] != "--full-tree" || !IsFullOID(p.args[2]) {
				return fmt.Errorf("the only allowed form is `git ls-tree -z --full-tree <oid> <path>...`")
			}
			for _, path := range p.args[3:] {
				if err := relPath(path); err != nil {
					return fmt.Errorf("path %q %v", path, err)
				}
			}
			return nil
		},
	},
	"for-each-ref": {
		long: flags("format="), maxPos: 1,
		check: oneOf(exactly(refsFormat), exactly(branchesFormat, "refs/heads/")),
	},
	"diff-index": {
		long: flags("cached", "quiet"), maxPos: 1, endOfRevs: true,
		check: exactly("--cached", "--quiet", "HEAD", "--"),
	},
	"ls-files": {
		short: shorts("z"), maxPos: 0,
		check: exactly("-z"),
	},
	"merge-base": {
		long: flags("is-ancestor", "all"), maxPos: 2,
		check: oneOf(exactly("--is-ancestor", argOID, argOID), exactly("--all", argOID, argOID)),
	},
	"diff-tree": {
		long: flags("no-renames", "name-only", "ignore-submodules="), short: shorts("rtz"), maxPos: 2,
		check: oneOf(
			exactly("-r", "-z", "--no-renames", "--name-only", "--ignore-submodules=none", argOID, argOID),
			exactly("-r", "-t", "-z", "--no-renames", "--name-only", "--ignore-submodules=none", argOID, argOID)),
	},
	"reset": {
		long: flags("quiet"), maxPos: 0,
		check: exactly("--quiet"),
	},
	"checkout-index": {
		long: flags("all", "quiet"), maxPos: 0,
		check: exactly("--all", "--quiet"),
	},
	"remote": {
		subs: map[string]rule{
			"remove": {maxPos: 1, check: exactly("remove", SeedRemote)},
			"add":    {maxPos: 2, check: exactly("add", "origin", argURL)},
		},
	},
	"update-ref": {
		short:  shorts("dm:"),
		maxPos: 3,
		check: func(p parsed) error {
			want := 3
			if p.flags["-d"] {
				want = 2
			}
			if len(p.pos) != want {
				return fmt.Errorf("git update-ref must name the old value (compare-and-swap): `update-ref <ref> <new> <old>` or `update-ref -d <ref> <old>`")
			}
			// git reads an empty or all-zero old value of a delete as "don't
			// care" and resolves a symbolic one to the current tip, so only
			// a full, non-zero object id makes it a compare-and-swap.
			for _, v := range p.pos[1:] {
				if !IsFullOID(v) {
					return fmt.Errorf("git update-ref values must be full hex object ids, got %q", v)
				}
			}
			if old := p.pos[len(p.pos)-1]; p.flags["-d"] && strings.Trim(old, "0") == "" {
				return fmt.Errorf("git update-ref -d with an all-zero old value deletes unconditionally")
			}
			return nil
		},
	},
}

// Placeholders in an exactly form: one argument of that kind.
const (
	argOID    = "<oid>"
	argBranch = "<branch>"
	// argHeadRef is refs/heads/<branch>.
	argHeadRef = "refs/heads/<branch>"
	// argSource is origin or an absolute path to a local repository.
	argSource = "<source>"
	// argURL is a remote URL: no leading "-", no control characters.
	argURL = "<url>"
	// argGitmodulesBlob is --blob=<oid>:.gitmodules.
	argGitmodulesBlob = "--blob=<oid>:.gitmodules"
)

// SeedRemote names the remote a hardlink clone of a local module store
// gets; removing it drops every ref the borrowed store brought. No user
// remote is ever removed: this is the only name `remote remove` takes.
const SeedRemote = "git-slot-seed"

// oneOf admits a command that any of checks admits.
func oneOf(checks ...func(parsed) error) func(parsed) error {
	return func(p parsed) error {
		var errs []string
		for _, c := range checks {
			err := c(p)
			if err == nil {
				return nil
			}
			errs = append(errs, err.Error())
		}
		return fmt.Errorf("%s", strings.Join(errs, "; or "))
	}
}

// relPath accepts a literal path relative to a repository root.
func relPath(p string) error {
	switch {
	case p == "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "-"):
		return fmt.Errorf("is empty, absolute, or starts with '-'")
	case !utf8.ValidString(p) || sanitize.Strip(p) != p || strings.ContainsAny(p, "\x00\n"):
		return fmt.Errorf("contains control, bidi, or zero-width characters")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("has an empty, '.', or '..' component")
		}
	}
	return nil
}

// isURL accepts a remote URL git can be handed as a positional.
func isURL(u string) bool {
	return u != "" && !strings.HasPrefix(u, "-") && utf8.ValidString(u) && sanitize.Strip(u) == u && !strings.ContainsAny(u, "\x00\n\r\t")
}

// exactly admits one argv form: the arguments must equal form, where a
// placeholder matches one argument of its kind. Network and history forms
// use it so no option a later edit allowlists (--upload-pack, --force,
// +refspec) can ride along.
func exactly(form ...string) func(parsed) error {
	return func(p parsed) error {
		want := strings.Join(form, " ")
		if len(p.args) != len(form) {
			return fmt.Errorf("the only allowed form is `git %s %s`", p.sub, want)
		}
		for i, f := range form {
			a := p.args[i]
			ok := a == f
			switch f {
			case argOID:
				ok = IsFullOID(a)
			case argBranch:
				ok = sanitize.Check(sanitize.Branch, a) == ""
			case argHeadRef:
				b, isHead := strings.CutPrefix(a, "refs/heads/")
				ok = isHead && sanitize.Check(sanitize.Branch, b) == ""
			case argSource:
				ok = a == "origin" || (filepath.IsAbs(a) && filepath.Clean(a) == a && relPath(a[1:]) == nil)
			case argURL:
				ok = isURL(a)
			case argGitmodulesBlob:
				oid, ok2 := strings.CutPrefix(a, "--blob=")
				oid, ok3 := strings.CutSuffix(oid, ":.gitmodules")
				ok = ok2 && ok3 && IsFullOID(oid)
			}
			if !ok {
				return fmt.Errorf("the only allowed form is `git %s %s`", p.sub, want)
			}
		}
		return nil
	}
}

// IsFullOID reports a full SHA-1 or SHA-256 object id in lowercase hex.
func IsFullOID(v string) bool {
	if len(v) != 40 && len(v) != 64 {
		return false
	}
	return strings.Trim(v, "0123456789abcdef") == ""
}

// i2 is the refusal for a banned form.
func i2(c Cmd, what string) error {
	return fmt.Errorf("git %s refused: %s is banned by invariant I2 (no silent loss)", strings.Join(c.Argv(), " "), what)
}

// check is the guard every Cmd passes before it runs.
func check(c Cmd) error {
	if c.sub == "" || strings.HasPrefix(c.sub, "-") {
		return fmt.Errorf("git %q refused: a Cmd starts with a subcommand, never a global option", strings.Join(c.Argv(), " "))
	}
	if bannedSubs[c.sub] {
		return i2(c, "git "+c.sub)
	}
	switch c.sub {
	case "restore", "clean":
		return checkDiscard(c)
	}
	r, known := rules[c.sub]
	if err := deniedIn(c, r, known); err != nil {
		return err
	}
	if !known {
		return fmt.Errorf("git %s refused: subcommand %q is not on gitx's allowlist", strings.Join(c.Argv(), " "), c.sub)
	}
	p, err := parse(c, r)
	if err != nil {
		return err
	}
	return p.err(c)
}

// err runs the selected rule's whole-command check.
func (p parsed) err(c Cmd) error {
	r := rules[p.sub]
	if p.nested != "" {
		r = r.subs[p.nested]
	}
	if r.check == nil {
		return nil
	}
	if err := r.check(p); err != nil {
		return fmt.Errorf("git %s refused: %w", strings.Join(c.Argv(), " "), err)
	}
	return nil
}

// deniedIn refuses any denied option, including long-option abbreviations
// and chars inside short clusters. With a known rule, a short cluster stops
// at its first value-taking option so a value is never read as options.
func deniedIn(c Cmd, r rule, known bool) error {
	bad := denied[c.sub]
	if len(bad) == 0 {
		return nil
	}
	for _, a := range c.args {
		if a == "--" {
			return nil
		}
		switch {
		case strings.HasPrefix(a, "--") && len(a) > 2:
			name, _, _ := strings.Cut(a, "=")
			for _, d := range bad {
				if strings.HasPrefix(d, "--") && strings.HasPrefix(d, name) {
					return i2(c, d)
				}
			}
		case strings.HasPrefix(a, "-") && len(a) > 1:
			for j := 1; j < len(a); j++ {
				opt := "-" + a[j:j+1]
				for _, d := range bad {
					if d == opt {
						return i2(c, d)
					}
				}
				if known && r.short[a[j]] {
					break
				}
			}
		}
	}
	return nil
}

func parse(c Cmd, r rule) (parsed, error) {
	p := parsed{sub: c.sub, args: c.args, flags: map[string]bool{}}
	refuse := func(format string, a ...any) (parsed, error) {
		return p, fmt.Errorf("git %s refused: %s", strings.Join(c.Argv(), " "), fmt.Sprintf(format, a...))
	}
	for i := 0; i < len(c.args); i++ {
		a := c.args[i]
		switch {
		case a == "--" && r.endOfRevs && i == len(c.args)-1:
			continue
		case a == "--":
			return refuse(`"--" pathspecs are not allowed for git %s`, c.sub)
		case strings.HasPrefix(a, "--"):
			name, _, inline := strings.Cut(a[2:], "=")
			if r.inline[name] {
				p.flags["--"+name] = true
				continue
			}
			takes, ok := r.long[name]
			if !ok {
				return refuse("option --%s is not on the allowlist for git %s", name, c.sub)
			}
			if !takes && inline {
				return refuse("option --%s takes no value", name)
			}
			if takes && !inline {
				if i+1 >= len(c.args) || strings.HasPrefix(c.args[i+1], "-") {
					return refuse("option --%s needs a value", name)
				}
				i++
			}
			p.flags["--"+name] = true
		case strings.HasPrefix(a, "-") && len(a) > 1:
			for j := 1; j < len(a); j++ {
				takes, ok := r.short[a[j]]
				if !ok {
					return refuse("option -%c is not on the allowlist for git %s", a[j], c.sub)
				}
				p.flags["-"+a[j:j+1]] = true
				if takes {
					if j+1 == len(a) {
						if i+1 >= len(c.args) || strings.HasPrefix(c.args[i+1], "-") {
							return refuse("option -%c needs a value", a[j])
						}
						i++
					}
					break
				}
			}
		case r.subs != nil && p.nested == "":
			if bannedNested[c.sub][a] {
				return p, i2(c, "git "+c.sub+" "+a)
			}
			sr, ok := r.subs[a]
			if !ok {
				return refuse("git %s %s is not on the allowlist", c.sub, a)
			}
			if len(p.flags) > 0 {
				return refuse("options before git %s %s are not allowed", c.sub, a)
			}
			p.nested, r = a, sr
		default:
			p.pos = append(p.pos, a)
		}
	}
	if r.subs != nil && p.nested == "" {
		return refuse("git %s needs one of its allowlisted commands", c.sub)
	}
	if r.maxPos >= 0 && len(p.pos) > r.maxPos {
		return refuse("git %s takes at most %d positional arguments", strings.TrimSpace(c.sub+" "+p.nested), r.maxPos)
	}
	return p, nil
}

// CleanUntracked builds `git clean -fd` that removes untracked files but
// keeps each directory in keep. A keep entry is a literal path relative to
// the worktree root (spaces and any Unicode allowed); gitx escapes it into
// an anchored gitignore pattern, so it can never glob, negate, or comment.
// The result runs only with AllowDiscard.
func CleanUntracked(keep ...string) (Cmd, error) {
	args := []string{"-fd"}
	for _, dir := range keep {
		pat, err := keepPattern(dir)
		if err != nil {
			return Cmd{}, envelope.New(envelope.CodeInternal, "clean keep dir %q: %v", dir, err)
		}
		args = append(args, "-e", pat)
	}
	return newCmd("clean", args...), nil
}

// keepPattern validates a literal relative directory and renders it as the
// anchored pattern /<escaped>/: every gitignore metacharacter and every
// space is backslash-escaped.
func keepPattern(dir string) (string, error) {
	dir = strings.TrimSuffix(dir, "/")
	switch {
	case dir == "":
		return "", fmt.Errorf("is empty")
	case strings.HasPrefix(dir, "/"):
		return "", fmt.Errorf("is absolute; give a path relative to the worktree root")
	case !utf8.ValidString(dir) || strings.ContainsAny(dir, "\x00\n\t") || sanitize.Strip(dir) != dir:
		return "", fmt.Errorf("contains control, bidi, or zero-width characters")
	}
	segs := strings.Split(dir, "/")
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("has an empty, '.', or '..' component")
		}
	}
	if strings.EqualFold(segs[0], ".git") {
		return "", fmt.Errorf("is inside .git")
	}
	var b strings.Builder
	b.WriteByte('/')
	for _, r := range dir {
		if strings.ContainsRune(`\*?[]!# `, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('/')
	return b.String(), nil
}

// isKeepPattern accepts exactly what keepPattern renders: it unescapes the
// pattern and requires re-rendering to give the same bytes, so an
// unescaped glob, negation, or comment cannot pass.
func isKeepPattern(p string) bool {
	if len(p) < 3 || p[0] != '/' || p[len(p)-1] != '/' {
		return false
	}
	var lit strings.Builder
	body := p[1 : len(p)-1]
	for i := 0; i < len(body); i++ {
		if body[i] == '\\' {
			if i+1 == len(body) {
				return false
			}
			i++
		}
		lit.WriteByte(body[i])
	}
	again, err := keepPattern(lit.String())
	return err == nil && again == p
}

// discardRestore is the one restore form: reset index and worktree of every
// tracked path to HEAD. It never recurses into submodules, whatever
// submodule.recurse says: park discards each submodule on its own, and an
// uninitialized one has nothing to restore.
var discardRestore = []string{"--source=HEAD", "--staged", "--worktree", "--no-recurse-submodules", "--", "."}

// checkDiscard admits restore and clean only in their exact discard forms,
// and only with AllowDiscard. clean never takes -x/-X (ignored files are the
// warm caches I3 protects).
func checkDiscard(c Cmd) error {
	form := ""
	switch c.sub {
	case "restore":
		form = "restore --source=HEAD --staged --worktree --no-recurse-submodules -- ."
		if strings.Join(c.args, "\x00") != strings.Join(discardRestore, "\x00") {
			return fmt.Errorf("git %s refused: the only allowed restore is `git %s`", strings.Join(c.Argv(), " "), form)
		}
	case "clean":
		form = "clean -fd [-e /<escaped dir>/]..."
		for _, a := range c.args {
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsAny(a, "xX") {
				return i2(c, "git clean -x/-X")
			}
		}
		if len(c.args) == 0 || c.args[0] != "-fd" {
			return fmt.Errorf("git %s refused: the only allowed clean is `git %s`", strings.Join(c.Argv(), " "), form)
		}
		rest := c.args[1:]
		for len(rest) > 0 {
			if len(rest) < 2 || rest[0] != "-e" || !isKeepPattern(rest[1]) {
				return fmt.Errorf("git %s refused: the only allowed clean is `git %s`, each pattern built by gitx.CleanUntracked", strings.Join(c.Argv(), " "), form)
			}
			rest = rest[2:]
		}
	}
	if c.caps&AllowDiscard == 0 {
		return fmt.Errorf("git %s refused: `git %s` discards work and requires the AllowDiscard capability", strings.Join(c.Argv(), " "), form)
	}
	return nil
}

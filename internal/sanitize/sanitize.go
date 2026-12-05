// Package sanitize validates every value a caller passes before any I/O. Each
// argument and flag declares a Kind; a Kind is an allowlist, so a value that
// does not match is refused rather than cleaned.
package sanitize

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Kind is the class of an input value.
type Kind string

const (
	// Branch is a local branch name: git check-ref-format rules, ASCII only.
	Branch Kind = "branch"
	// Slot names a pool slot: 0 (the main worktree), a number, or slot-N.
	Slot Kind = "slot"
	// Rev is a revision: a branch, tag, SHA, or rev suffix (~ ^ @{n}); no
	// ranges and no path syntax.
	Rev Kind = "rev"
	// Path is a filesystem location the caller chose. Spaces and ".." are
	// allowed; invisible and terminal-steering characters are not.
	Path Kind = "path"
	// Digest is a lowercase hex SHA-256.
	Digest Kind = "digest"
	// Lease is a slot occupancy's lease, as assign returns it.
	Lease Kind = "lease"
	// Name is a command id such as "skill.install".
	Name Kind = "name"
	// Fields is a comma-separated list of lowercase field names (--fields).
	Fields Kind = "fields"
	// Target names a slot (0, N, slot-N) or a branch, read in that order.
	Target Kind = "target"
)

var descriptions = map[Kind]string{
	Branch: "a local branch name: [A-Za-z0-9] then [A-Za-z0-9._/+-], no '..', '//', '/.', '@{', trailing '/', '.' or '.lock', at most 200 bytes",
	Slot:   "0 (the main worktree), a positive number, or slot-N (leading zeros allowed)",
	Rev:    "a branch, tag, or SHA with optional ~N, ^N, @{N}; no '..' ranges, no ':' paths",
	Path:   "a filesystem path; no control, bidi, or zero-width characters, no leading '-'",
	Digest: "64 lowercase hex characters (SHA-256)",
	Lease:  "32 lowercase hex characters: the lease assign returned for the slot's occupancy",
	Name:   "a command id: lowercase words joined by '.', e.g. skill.install",
	Fields: "1 to 32 lowercase field names [a-z][a-z0-9_]* joined by ',', at most 256 bytes",
	Target: "a slot (0, N, slot-N) or, failing that, a branch name",
}

// Kinds lists every kind in a stable order.
func Kinds() []Kind { return []Kind{Branch, Slot, Rev, Path, Digest, Lease, Name, Fields, Target} }

// Describe says what the kind accepts.
func (k Kind) Describe() string { return descriptions[k] }

var (
	branchRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/+-]*$`)
	slotRe   = regexp.MustCompile(`^(?:[0-9]+|slot-[0-9]+)$`)
	revRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/+~^@{}-]*$`)
	digestRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	leaseRe  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	nameRe   = regexp.MustCompile(`^[a-z][a-z0-9-]*(?:\.[a-z][a-z0-9-]*)*$`)
	fieldsRe = regexp.MustCompile(`^[a-z][a-z0-9_]*(?:,[a-z][a-z0-9_]*){0,31}$`)
)

// Strip removes what could steer a terminal or hide text in output copied
// from another program: control characters other than newline and tab
// (ANSI escapes lose their ESC), DEL, C1, bidi, and zero-width characters.
func Strip(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || isBidi(r) || isZeroWidth(r):
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
}

// SlotNumber parses a value of kind Slot ("3", "03", "slot-03") into its
// number.
func SlotNumber(v string) (int, bool) {
	if Check(Slot, v) != "" {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(v, "slot-"))
	return n, err == nil
}

// Check returns why v is refused as kind k, or "" when it is accepted.
func Check(k Kind, v string) string {
	if why := universal(v); why != "" {
		return why
	}
	switch k {
	case Path:
		return ""
	case Branch:
		return branch(v)
	case Slot:
		if why := match(slotRe, v, k); why != "" {
			return why
		}
		if _, err := strconv.Atoi(strings.TrimPrefix(v, "slot-")); err != nil {
			return "is too large a slot number"
		}
		return ""
	case Rev:
		// "..", "^-", "^@", "^!" are range or parent-set notations: they
		// name several commits, not one.
		for _, bad := range []string{"..", "//", "^-", "^@", "^!"} {
			if strings.Contains(v, bad) {
				return "contains " + `"` + bad + `"`
			}
		}
		return match(revRe, v, k)
	case Fields:
		if len(v) > 256 {
			return "is longer than 256 bytes"
		}
		return match(fieldsRe, v, k)
	case Target:
		if Check(Slot, v) == "" {
			return ""
		}
		if why := branch(v); why != "" {
			return "is neither a slot nor a branch: " + why
		}
		return ""
	case Digest:
		return match(digestRe, v, k)
	case Lease:
		return match(leaseRe, v, k)
	case Name:
		return match(nameRe, v, k)
	}
	return "has an undeclared input kind " + string(k)
}

// universal refuses what no kind accepts: empty values, invalid UTF-8,
// control characters (C0, DEL, C1, which covers ANSI escapes), bidi
// controls, zero-width characters, and a leading '-' that a downstream
// program would read as an option.
func universal(v string) string {
	if v == "" {
		return "is empty"
	}
	if !utf8.ValidString(v) {
		return "is not valid UTF-8"
	}
	if strings.HasPrefix(v, "-") {
		return `starts with "-"`
	}
	for _, r := range v {
		switch {
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			return "contains a control character"
		case isBidi(r):
			return "contains a Unicode bidi control character"
		case isZeroWidth(r):
			return "contains a zero-width character"
		}
	}
	return ""
}

func isBidi(r rune) bool {
	return (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) || r == 0x200E || r == 0x200F || r == 0x061C
}

func isZeroWidth(r rune) bool {
	return (r >= 0x200B && r <= 0x200D) || r == 0x2060 || r == 0xFEFF
}

func match(re *regexp.Regexp, v string, k Kind) string {
	if re.MatchString(v) {
		return ""
	}
	return "is not " + descriptions[k]
}

func branch(v string) string {
	if len(v) > 200 {
		return "is longer than 200 bytes"
	}
	if why := match(branchRe, v, Branch); why != "" {
		return why
	}
	for _, bad := range []string{"..", "//", "/."} {
		if strings.Contains(v, bad) {
			return "contains " + `"` + bad + `"`
		}
	}
	if strings.HasSuffix(v, "/") || strings.HasSuffix(v, ".") {
		return `ends with "/" or "."`
	}
	for _, seg := range strings.Split(v, "/") {
		if strings.HasSuffix(seg, ".lock") {
			return `has a component ending in ".lock"`
		}
	}
	if v == "HEAD" {
		return `is "HEAD", which git reserves`
	}
	return ""
}

// ShellWord quotes w for a POSIX shell unless it is plainly safe.
func ShellWord(w string) string {
	if w != "" && strings.Trim(w, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_./:@+,=-") == "" {
		return w
	}
	return "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
}

// Command renders words as one shell command line, each word quoted by
// ShellWord: the form of every next_action.
func Command(words ...string) string {
	out := make([]string, len(words))
	for i, w := range words {
		out[i] = ShellWord(w)
	}
	return strings.Join(out, " ")
}

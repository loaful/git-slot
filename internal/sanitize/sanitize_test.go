package sanitize

import (
	"strings"
	"testing"
)

// gatePayloads are verify-cli-contract.sh's hostile ids; every id kind must
// refuse each one.
var gatePayloads = []string{"../../etc/passwd", "res_123?fields=secret", "res_123#frag", "res_123%2f..", "res_123\x07", "\u202eevil", "zero\u200bwidth", "two words"}

var idKinds = []Kind{Branch, Slot, Rev, Digest, Lease, Name, Fields, Target}

func TestHostileGatePayloadsRefusedByEveryIDKind(t *testing.T) {
	for _, k := range idKinds {
		for _, p := range gatePayloads {
			if Check(k, p) == "" {
				t.Errorf("%s accepted hostile %q", k, p)
			}
		}
	}
}

// universal are refused by every kind, path included.
var refusedByAll = map[string]string{
	"control":     "a\x01b",
	"newline":     "a\nb",
	"escape":      "a\x1b[31mb",
	"del":         "a\x7fb",
	"c1":          "a\u0085b",
	"bidi":        "a\u202eb",
	"isolate":     "a\u2066b",
	"lrm":         "a\u200eb",
	"zero-width":  "a\u200bb",
	"bom":         "a\ufeffb",
	"word-joiner": "a\u2060b",
	"leading -":   "-rf",
	"empty":       "",
	"bad utf8":    "a\xffb",
}

func TestUniversalRefusals(t *testing.T) {
	for _, k := range append(idKinds, Path) {
		for name, v := range refusedByAll {
			if Check(k, v) == "" {
				t.Errorf("%s accepted %s %q", k, name, v)
			}
		}
	}
}

func TestBranchFollowsRefFormatRules(t *testing.T) {
	for _, ok := range []string{"main", "feature/login", "fix/a-b_c.d", "release/1.2.3", "user+tag", "A1"} {
		if why := Check(Branch, ok); why != "" {
			t.Errorf("branch %q refused: %s", ok, why)
		}
	}
	for _, bad := range []string{"a..b", "a//b", "a/", "/a", "a.", "a.lock", "a/.b", ".a", "a@{1}", "a~1", "a^", "a:b", "a\\b", "a b", "a?b", "a#b", "a%b", "a*", "a[b", strings.Repeat("a", 201)} {
		if Check(Branch, bad) == "" {
			t.Errorf("branch %q accepted", bad)
		}
	}
}

func TestSlotAcceptsNumbersAndSlotNames(t *testing.T) {
	for _, ok := range []string{"0", "1", "07", "123", "slot-01", "slot-7", "1234", "slot-1000"} {
		if why := Check(Slot, ok); why != "" {
			t.Errorf("slot %q refused: %s", ok, why)
		}
	}
	for _, bad := range []string{"99999999999999999999", "slot-99999999999999999999", "slot-", "slot01", "a", "-1", "1.5", "slot-0a"} {
		if Check(Slot, bad) == "" {
			t.Errorf("slot %q accepted", bad)
		}
	}
}

func TestRevAllowsRevisionSyntaxButNoRanges(t *testing.T) {
	for _, ok := range []string{"HEAD", "HEAD~2", "main^", "origin/main", "v1.2.0", "HEAD@{1}", "0123abcd"} {
		if why := Check(Rev, ok); why != "" {
			t.Errorf("rev %q refused: %s", ok, why)
		}
	}
	for _, bad := range []string{"a..b", "a...b", "HEAD:file", "a b", "a//b", "--all"} {
		if Check(Rev, bad) == "" {
			t.Errorf("rev %q accepted", bad)
		}
	}
}

func TestLeaseIs128BitLowercaseHex(t *testing.T) {
	good := strings.Repeat("0123456789abcdef", 2)
	if why := Check(Lease, good); why != "" {
		t.Fatalf("lease refused: %s", why)
	}
	for _, bad := range []string{good[:31], good + "0", strings.ToUpper(good), "lease=" + good} {
		if Check(Lease, bad) == "" {
			t.Errorf("lease %q accepted", bad)
		}
	}
}

func TestDigestIsLowercaseSHA256Hex(t *testing.T) {
	good := strings.Repeat("0123456789abcdef", 4)
	if why := Check(Digest, good); why != "" {
		t.Fatalf("digest refused: %s", why)
	}
	for _, bad := range []string{good[:63], good + "0", strings.ToUpper(good), "sha256:" + good} {
		if Check(Digest, bad) == "" {
			t.Errorf("digest %q accepted", bad)
		}
	}
}

func TestNameIsDottedCommandID(t *testing.T) {
	for _, ok := range []string{"schema", "skill.install", "errors", "shell-init"} {
		if why := Check(Name, ok); why != "" {
			t.Errorf("name %q refused: %s", ok, why)
		}
	}
	for _, bad := range []string{"Skill", "skill..install", ".skill", "skill.", "skill/install", "1skill"} {
		if Check(Name, bad) == "" {
			t.Errorf("name %q accepted", bad)
		}
	}
}

// TestPathAllowsWhatFilesystemsAllow: a path names a place the caller chose,
// so traversal syntax and spaces are legitimate; only invisible or
// terminal-steering characters and a leading dash are refused.
func TestPathAllowsWhatFilesystemsAllow(t *testing.T) {
	for _, ok := range []string{"/Users/me/My Projects/repo", "../repo", ".", "/tmp/a#b", "C%20D", "日本語/dir"} {
		if why := Check(Path, ok); why != "" {
			t.Errorf("path %q refused: %s", ok, why)
		}
	}
}

func TestKindsAreListed(t *testing.T) {
	got := map[Kind]bool{}
	for _, k := range Kinds() {
		got[k] = true
		if k.Describe() == "" {
			t.Errorf("%s has no description", k)
		}
	}
	for _, k := range append(idKinds, Path) {
		if !got[k] {
			t.Errorf("Kinds() misses %s", k)
		}
	}
}

func TestSlotNumber(t *testing.T) {
	for v, want := range map[string]int{"0": 0, "3": 3, "03": 3, "slot-03": 3, "slot-120": 120, "1234": 1234, "slot-1000": 1000} {
		if n, ok := SlotNumber(v); !ok || n != want {
			t.Errorf("SlotNumber(%q) = %d, %v; want %d", v, n, ok, want)
		}
	}
	for _, v := range []string{"", "x", "slot-", "-3", "99999999999999999999"} {
		if _, ok := SlotNumber(v); ok {
			t.Errorf("SlotNumber(%q) accepted", v)
		}
	}
}

func TestStripKeepsLayoutDropsSteering(t *testing.T) {
	in := "a\x1b[31mb\tc\nd\x07e\x7ff\u0085g\u202eh\u200bi\xffj"
	if got, want := Strip(in), "a[31mb\tc\ndefghij"; got != want {
		t.Fatalf("Strip(%q) = %q, want %q", in, got, want)
	}
}

func TestBranchAndRevRefuseGitSpecialForms(t *testing.T) {
	for _, bad := range []string{"HEAD", "foo.lock/bar", "a/b.lock/c"} {
		if Check(Branch, bad) == "" {
			t.Errorf("branch %q accepted", bad)
		}
	}
	for _, bad := range []string{"HEAD^-", "HEAD^-2", "main^@", "main^!"} {
		if Check(Rev, bad) == "" {
			t.Errorf("rev %q accepted", bad)
		}
	}
	for _, ok := range []string{"HEAD", "HEAD^2", "main~3"} {
		if why := Check(Rev, ok); why != "" {
			t.Errorf("rev %q refused: %s", ok, why)
		}
	}
}

func TestFieldsIsABoundedCommaList(t *testing.T) {
	for _, ok := range []string{"id", "id,branch,path", "changed_files"} {
		if why := Check(Fields, ok); why != "" {
			t.Errorf("fields %q refused: %s", ok, why)
		}
	}
	for _, bad := range []string{"id,", ",id", "id,,path", "Id", "id path", "a.b", strings.Repeat("a,", 32) + "a", strings.Repeat("x", 257)} {
		if Check(Fields, bad) == "" {
			t.Errorf("fields %q accepted", bad)
		}
	}
}

func TestTargetIsSlotOrBranch(t *testing.T) {
	for _, ok := range []string{"0", "3", "slot-02", "feature/x", "main"} {
		if why := Check(Target, ok); why != "" {
			t.Errorf("target %q refused: %s", ok, why)
		}
	}
	for _, bad := range []string{"HEAD", "a..b", "a//b", "x.lock"} {
		if Check(Target, bad) == "" {
			t.Errorf("target %q accepted", bad)
		}
	}
}

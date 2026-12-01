package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/git-slot/internal/envelope"
)

func shellInit(t *testing.T, shell string) string {
	t.Helper()
	r := newWorld(t).run(Build(), "shell-init", shell)
	if r.code != 0 || r.err != "" || !strings.Contains(r.out, "slot") {
		t.Fatalf("shell-init %s: %+v", shell, r)
	}
	return r.out
}

func TestShellInitRefusesUnknownShells(t *testing.T) {
	w := newWorld(t)
	for _, sh := range []string{"tcsh", "powershell", "sh"} {
		r := w.run(Build(), "shell-init", sh)
		if r.code != 2 || r.out != "" || !strings.Contains(r.err, "bash, zsh, fish") {
			t.Errorf("shell-init %s: errors stay off stdout, exit 2: %+v", sh, r)
		}
	}
	wantError(t, w.run(Build(), "shell-init", "tcsh", "--json"), 2, envelope.CodeUsage)
	if r := w.run(Build(), "shell-init"); r.code != 2 || r.out != "" || !strings.Contains(r.err, "missing <shell>") {
		t.Errorf("shell-init without a shell: %+v", r)
	}
	m := wantOK(t, w.run(Build(), "shell-init", "fish", "--json"))
	if d := m["data"].(map[string]any); d["shell"] != "fish" || !strings.Contains(d["script"].(string), "function slot") {
		t.Fatalf("--json wraps the script: %v", d)
	}
}

func TestShellInitSyntax(t *testing.T) {
	for shell, check := range map[string][]string{
		"bash": {"bash", "-n"}, "zsh": {"zsh", "-n"}, "fish": {"fish", "-n"},
	} {
		t.Run(shell, func(t *testing.T) {
			bin, err := exec.LookPath(check[0])
			if err != nil {
				t.Skipf("%s is not installed; its syntax is unchecked", check[0])
			}
			f := filepath.Join(t.TempDir(), "init")
			if err := os.WriteFile(f, []byte(shellInit(t, shell)), 0o644); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command(bin, append(check[1:], f)...).CombinedOutput(); err != nil {
				t.Fatalf("%s -n: %v\n%s", shell, err, out)
			}
		})
	}
}

// stubGitSlot logs its argv and acts like git-slot would for the wrapper:
// `--pretty path -- 2` prints a path (and path without --pretty prints JSON,
// which a wrapper that forgot --pretty would cd into and fail), assign
// writes a slot into the cd file the wrapper made, fail exits 3.
const stubGitSlot = `#!/bin/sh
{ printf 'argv'; for a in "$@"; do printf ' [%s]' "$a"; done; printf '\n'; } >> "$STUB_LOG"
if [ "$1" = path ]; then printf '{"ok":true,"data":{"path":"x"}}\n'; exit 0; fi
if [ "$1" = --pretty ] && [ "$2" = path ]; then
  [ "$3" = -- ] || exit 9
  case "$4" in
    2) printf '%s\n' "$STUB_ROOT/slot-02"; exit 0 ;;
    *) printf 'error [not_found]: no slot\n' >&2; exit 4 ;;
  esac
fi
case "$1" in
  assign)
    [ -n "${GIT_SLOT_CD_FILE:-}" ] && [ -f "$GIT_SLOT_CD_FILE" ] || exit 8
    printf '%s' "$STUB_ROOT/slot-07" > "$GIT_SLOT_CD_FILE" ;;
  gone) printf '%s' "$STUB_ROOT/nowhere" > "$GIT_SLOT_CD_FILE" ;;
  fail) exit 3 ;;
esac
exit 0
`

const posixScenario = `set -u
. "$INIT"
cd "$START"; slot cd 2; echo "cd2 rc=$? pwd=$PWD"
cd "$START"; slot assign 'feat x'; echo "assign rc=$? pwd=$PWD"
cd "$START"; slot fail 'a b' c; echo "fail rc=$? pwd=$PWD"
cd "$START"; slot gone; echo "gone rc=$? pwd=$PWD"
cd "$START"; slot cd 9; echo "cd9 rc=$? pwd=$PWD"
cd "$START"; slot cd; echo "cdusage rc=$? pwd=$PWD"
cd "$START"; slot; echo "bare rc=$? pwd=$PWD"
echo "leftover=$(ls -A "$TMPDIR" | wc -l | tr -d ' ')"
echo "exported=${GIT_SLOT_CD_FILE-unset}"
`

const fishScenario = `source $INIT
cd $START; slot cd 2; echo "cd2 rc=$status pwd=$PWD"
cd $START; slot assign 'feat x'; echo "assign rc=$status pwd=$PWD"
cd $START; slot fail 'a b' c; echo "fail rc=$status pwd=$PWD"
cd $START; slot gone; echo "gone rc=$status pwd=$PWD"
cd $START; slot cd 9; echo "cd9 rc=$status pwd=$PWD"
cd $START; slot cd; echo "cdusage rc=$status pwd=$PWD"
cd $START; slot; echo "bare rc=$status pwd=$PWD"
echo "leftover="(count (ls -A $TMPDIR))
if set -q GIT_SLOT_CD_FILE; echo "exported=$GIT_SLOT_CD_FILE"; else; echo "exported=unset"; end
`

type session struct {
	name  string
	argv  []string // shell and its no-config flags
	init  string   // the shell-init dialect
	scene string
}

func sessions(t *testing.T) []session {
	var out []session
	add := func(name, bin string, flags []string, init, scene string) {
		path := bin
		if !filepath.IsAbs(bin) {
			p, err := exec.LookPath(bin)
			if err != nil {
				t.Logf("%s is not installed; its session is skipped", bin)
				return
			}
			path = p
		} else if _, err := os.Stat(bin); err != nil {
			t.Logf("%s is missing; its session is skipped", bin)
			return
		}
		out = append(out, session{name: name, argv: append([]string{path}, flags...), init: init, scene: scene})
	}
	add("bash", "bash", []string{"--norc", "--noprofile"}, "bash", posixScenario)
	// macOS ships bash 3.2, where set -u is strictest about "$@".
	add("bin-bash", "/bin/bash", []string{"--norc", "--noprofile"}, "bash", posixScenario)
	add("zsh", "zsh", []string{"-f"}, "zsh", posixScenario)
	add("fish", "fish", []string{"--no-config"}, "fish", fishScenario)
	return out
}

// TestShellInitSessionsWithStub sources the wrapper in a real shell with a
// stub git-slot first on PATH and checks cd, the cd-file hand-off, argument
// and exit-code pass-through, set -u, and temp-file cleanup.
func TestShellInitSessionsWithStub(t *testing.T) {
	ss := sessions(t)
	if len(ss) == 0 {
		t.Skip("no shell installed")
	}
	for _, s := range ss {
		t.Run(s.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range []string{"bin", "start", "slot-02", "slot-07", "tmp", "home"} {
				if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(root, "bin", "git-slot"), []byte(stubGitSlot), 0o755); err != nil {
				t.Fatal(err)
			}
			initFile := filepath.Join(root, "init")
			scene := filepath.Join(root, "scene")
			if err := os.WriteFile(initFile, []byte(shellInit(t, s.init)), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(scene, []byte(s.scene), 0o644); err != nil {
				t.Fatal(err)
			}
			log := filepath.Join(root, "argv.log")
			cmd := exec.Command(s.argv[0], append(s.argv[1:], scene)...)
			cmd.Env = []string{
				"PATH=" + filepath.Join(root, "bin") + ":/usr/bin:/bin",
				"HOME=" + filepath.Join(root, "home"), "TMPDIR=" + filepath.Join(root, "tmp"),
				"INIT=" + initFile, "START=" + filepath.Join(root, "start"),
				"STUB_ROOT=" + root, "STUB_LOG=" + log,
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("session: %v\n%s", err, out)
			}
			start := filepath.Join(root, "start")
			for _, want := range []string{
				"cd2 rc=0 pwd=" + filepath.Join(root, "slot-02"),
				"assign rc=0 pwd=" + filepath.Join(root, "slot-07"),
				"fail rc=3 pwd=" + start,
				"gone rc=0 pwd=" + start,
				"cd9 rc=4 pwd=" + start,
				"cdusage rc=2 pwd=" + start,
				"bare rc=0 pwd=" + start,
				"leftover=0",
				"exported=unset",
			} {
				if !strings.Contains(string(out), want+"\n") {
					t.Errorf("want line %q", want)
				}
			}
			argv, _ := os.ReadFile(log)
			for _, want := range []string{"argv [--pretty] [path] [--] [2]\n", "argv [assign] [feat x]\n", "argv [fail] [a b] [c]\n", "argv\n"} {
				if !strings.Contains(string(argv), want) {
					t.Errorf("git-slot argv lacks %q", want)
				}
			}
			if t.Failed() {
				t.Logf("session output:\n%s\nargv log:\n%s", out, argv)
			}
		})
	}
}

// TestShellInitBashSessionWithTheRealBinary: the wrapper around the built
// git-slot, in a real repository, under set -u.
func TestShellInitBashSessionWithTheRealBinary(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	w := newRepoWorld(t)
	bin := filepath.Join(t.TempDir(), "bin")
	if out, err := exec.Command("go", "build", "-o", filepath.Join(bin, "git-slot"), "github.com/loaful/git-slot/cmd/git-slot").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	tmp := t.TempDir()
	initFile := filepath.Join(tmp, "init")
	if err := os.WriteFile(initFile, []byte(shellInit(t, "bash")), 0o644); err != nil {
		t.Fatal(err)
	}
	scene := `set -u
. "$INIT"
cd "$REPO"; slot assign feat >/dev/null; echo "assign rc=$? pwd=$PWD"
slot cd 0; echo "cd0 rc=$? pwd=$PWD"
slot cd feat; echo "cdfeat rc=$? pwd=$PWD"
cd "$REPO"; slot assign feat --no-cd >/dev/null; echo "nocd rc=$? pwd=$PWD"
slot path nope >/dev/null 2>&1; echo "nope rc=$?"
slot cd nope 2>/dev/null; echo "cdnope rc=$? pwd=$PWD"
`
	cmd := exec.Command(bash, "--norc", "--noprofile", "-c", scene)
	cmd.Env = []string{
		"PATH=" + bin + ":" + filepath.Dir(gitPath) + ":/usr/bin:/bin",
		"HOME=" + w.home, "TMPDIR=" + t.TempDir(),
		"GIT_SLOT_STATE_DIR=" + w.env["GIT_SLOT_STATE_DIR"], "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"INIT=" + initFile, "REPO=" + w.repo,
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("session: %v\n%s", err, out)
	}
	for _, want := range []string{
		"assign rc=0 pwd=" + w.slot(1),
		"cd0 rc=0 pwd=" + w.repo,
		"cdfeat rc=0 pwd=" + w.slot(1),
		"nocd rc=0 pwd=" + w.repo,
		"nope rc=4",
		"cdnope rc=4 pwd=" + w.repo,
	} {
		if !strings.Contains(string(out), want+"\n") {
			t.Errorf("want line %q in:\n%s", want, out)
		}
	}
}

package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/est7/git-slot/internal/envelope"
)

// hookWorld is a repoWorld with a dump script: every hook command in these
// tests is `sh dump.sh <tag> [exit]`, which saves its stdin, its GIT_SLOT_*
// variables, its working directory, and whether the slot exists under
// out/<tag>, appends <tag> to out/order, and exits with [exit].
type hookWorld struct {
	*repoWorld
	out, script string
}

func newHookWorld(t *testing.T) *hookWorld {
	t.Helper()
	w := &hookWorld{repoWorld: newRepoWorld(t)}
	w.out = filepath.Join(w.root, "out")
	w.script = filepath.Join(w.root, "dump.sh")
	vars := ""
	for _, v := range []string{"EVENT", "PHASE", "ID", "PATH", "MAIN", "BRANCH", "SUBMODULES_INITIALIZED", "SUBMODULES_UNINITIALIZED"} {
		vars += `printf 'GIT_SLOT_` + v + `=%s\n' "$GIT_SLOT_` + v + `"` + "\n"
	}
	body := `d="` + w.out + `/$1"; mkdir -p "$d"
cat > "$d/stdin.json"
{
` + vars + `} > "$d/env"
pwd -P > "$d/pwd"
if [ -e "$GIT_SLOT_PATH" ]; then echo yes; else echo no; fi > "$d/slot_exists"
echo "$1" >> "` + w.out + `/order"
echo "hook $1 says hi"; echo "hook $1 warns" >&2
exit "${2:-0}"
`
	w.writeFile(w.script, body)
	return w
}

func (w *hookWorld) writeFile(path, body string) {
	w.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

// cmd is the hook command that dumps under tag and exits with exit.
func (w *hookWorld) cmd(tag string, exit int) string {
	return fmt.Sprintf("sh '%s' %s %d", w.script, tag, exit)
}

func (w *hookWorld) stateDir() string { return w.env["GIT_SLOT_STATE_DIR"] }

// project writes the project config; user the user config. Each line is a
// TOML line.
func (w *hookWorld) project(lines ...string) {
	w.writeFile(filepath.Join(w.repo, ".config", "git-slot.toml"), strings.Join(lines, "\n")+"\n")
}

func (w *hookWorld) user(lines ...string) {
	w.writeFile(filepath.Join(w.stateDir(), "config.toml"), strings.Join(lines, "\n")+"\n")
}

// hook is a TOML line for a named hook in a phase table.
func hookLine(phase, name, command string) string {
	return fmt.Sprintf("[%s]\n%s = %q", phase, name, command)
}

// approveAll approves every project hook hook ls lists.
func (w *hookWorld) approveAll() {
	w.t.Helper()
	for _, it := range data(w.t, w.do("hook", "ls"))["items"].([]any) {
		h := it.(map[string]any)
		if h["source"] == "project" && h["approved"] == false {
			data(w.t, w.do("hook", "approve", "--confirm", h["digest"].(string)))
		}
	}
}

func (w *hookWorld) dumped(tag, file string) string {
	w.t.Helper()
	b, err := os.ReadFile(filepath.Join(w.out, tag, file))
	if err != nil {
		w.t.Fatalf("hook %s did not run: %v", tag, err)
	}
	return string(b)
}

func (w *hookWorld) stdin(tag string) map[string]any {
	w.t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(w.dumped(tag, "stdin.json")), &m); err != nil {
		w.t.Fatalf("hook %s stdin is not one JSON object: %v", tag, err)
	}
	return m
}

func (w *hookWorld) order() []string {
	b, err := os.ReadFile(filepath.Join(w.out, "order"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		w.t.Fatal(err)
	}
	return strings.Fields(string(b))
}

func (w *hookWorld) ran(tag string) bool {
	_, err := os.Stat(filepath.Join(w.out, tag))
	return err == nil
}

// strictFingerprint is fingerprint without exceptions: lock files, the
// state dir's files, and directories all count.
func strictFingerprint(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			fi, err := os.Lstat(p)
			if err != nil {
				return err
			}
			if fi.IsDir() {
				out[p] = "dir"
				return nil
			}
			out[p] = fmt.Sprintf("%d %v %d", fi.Size(), fi.Mode(), fi.ModTime().UnixNano())
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func sameFiles(t *testing.T, what string, before, after map[string]string) {
	t.Helper()
	var diff []string
	for p, v := range after {
		if before[p] != v {
			diff = append(diff, "changed or new: "+p)
		}
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			diff = append(diff, "removed: "+p)
		}
	}
	sort.Strings(diff)
	if len(diff) > 0 {
		t.Fatalf("%s wrote:\n%s", what, strings.Join(diff, "\n"))
	}
}

func logPath(t *testing.T, r result) string {
	t.Helper()
	m := envelopeOf(t, r)
	p, _ := m["meta"].(map[string]any)["log_path"].(string)
	return p
}

// TestHookUnapprovedPreflightBeforeAnyWrite: one unapproved project hook in
// any phase a verb can run refuses the verb with exit 6 before it writes
// anything: no slot, no lock file, no fetch, no state file.
func TestHookUnapprovedPreflightBeforeAnyWrite(t *testing.T) {
	w := newHookWorld(t)
	// Only post-create is unapproved, and the user hooks need none.
	w.user(hookLine("pre-assign", "mine", w.cmd("user-pre", 0)))
	w.project(hookLine("post-create", "seed", w.cmd("post-create", 0)))
	before := strictFingerprint(t, w.root, w.stateDir())
	r := w.do("assign", "feat")
	e := wantError(t, r, 6, envelope.CodeHookUnapproved)
	if m := envelopeOf(t, r); m["changed"] != false {
		t.Fatalf("hook_unapproved must be changed:false: %v", m)
	}
	un := e["details"].(map[string]any)["unapproved"].([]any)
	digest := un[0].(map[string]any)["digest"].(string)
	if len(un) != 1 || !strings.Contains(e["next_action"].(string), "git-slot hook approve --confirm "+digest) {
		t.Fatalf("next_action must approve the digest: %v", e)
	}
	sameFiles(t, "a refused assign", before, strictFingerprint(t, w.root, w.stateDir()))
	if _, err := os.Stat(filepath.Join(w.root, "repo.slots")); !os.IsNotExist(err) {
		t.Fatal("the pool dir exists")
	}
	if w.ran("user-pre") {
		t.Fatal("no hook may run before every hook is approved")
	}

	// park and remove check their own phases the same way.
	data(t, w.do("assign", "feat", "--no-hooks"))
	w.project(hookLine("post-park", "after", w.cmd("post-park", 0)))
	before = strictFingerprint(t, w.root, w.stateDir())
	wantError(t, w.do("park", "feat"), 6, envelope.CodeHookUnapproved)
	sameFiles(t, "a refused park", before, strictFingerprint(t, w.root, w.stateDir()))
	data(t, w.do("park", "feat", "--no-hooks"))
	w.project(hookLine("pre-remove", "guard", w.cmd("pre-remove", 0)))
	before = strictFingerprint(t, w.root, w.stateDir())
	wantError(t, w.do("remove", "1", "--confirm", "1"), 6, envelope.CodeHookUnapproved)
	sameFiles(t, "a refused remove", before, strictFingerprint(t, w.root, w.stateDir()))
}

func TestHookApproveNeedsTheExactDigest(t *testing.T) {
	w := newHookWorld(t)
	w.user(hookLine("pre-park", "mine", "true"))
	w.project(hookLine("pre-park", "guard", "exit 0"))
	items := data(t, w.do("hook", "ls"))["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("hook ls: %v", items)
	}
	u, p := items[0].(map[string]any), items[1].(map[string]any)
	if u["source"] != "user" || u["approved"] != true || p["source"] != "project" || p["approved"] != false ||
		p["phase"] != "pre-park" || p["name"] != "guard" || p["command"] != "exit 0" || len(p["digest"].(string)) != 64 {
		t.Fatalf("hook ls rows: %v %v", u, p)
	}
	digest := p["digest"].(string)
	wantError(t, w.do("hook", "approve"), 2, envelope.CodeConfirmationRequired)
	wantError(t, w.do("hook", "approve", "-y"), 2, envelope.CodeConfirmationRequired)
	wantError(t, w.do("hook", "approve", "--confirm", "not-a-digest"), 2, envelope.CodeInvalidInput)
	wantError(t, w.do("hook", "approve", "--confirm", strings.Repeat("a", 64)), 4, envelope.CodeNotFound)
	wantError(t, w.do("hook", "approve", "--confirm", u["digest"].(string)), 4, envelope.CodeNotFound)
	if _, err := os.Stat(filepath.Join(w.stateDir(), "approvals.json")); !os.IsNotExist(err) {
		t.Fatal("a refused approval wrote approvals.json")
	}
	got := data(t, w.do("hook", "approve", "--confirm", digest))
	if got["changed"] != true || got["hook"].(map[string]any)["name"] != "guard" {
		t.Fatalf("approve: %v", got)
	}
	fi, err := os.Stat(filepath.Join(w.stateDir(), "approvals.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("approvals.json must be 0600: %v %v", fi, err)
	}
	if again := data(t, w.do("hook", "approve", "--confirm", digest)); again["changed"] != false {
		t.Fatalf("approving twice is changed:false: %v", again)
	}
	if p := data(t, w.do("hook", "ls"))["items"].([]any)[1].(map[string]any); p["approved"] != true {
		t.Fatalf("approved hook: %v", p)
	}
}

// TestHookDigestChangesWithCommandText: editing an approved command makes it
// a new, unapproved hook.
func TestHookDigestChangesWithCommandText(t *testing.T) {
	w := newHookWorld(t)
	w.project(hookLine("post-assign", "seed", w.cmd("seed", 0)))
	w.approveAll()
	data(t, w.do("assign", "feat"))
	w.project(hookLine("post-assign", "seed", w.cmd("seed", 1)))
	e := wantError(t, w.do("assign", "other"), 6, envelope.CodeHookUnapproved)
	un := e["details"].(map[string]any)["unapproved"].([]any)[0].(map[string]any)
	if un["command"] != w.cmd("seed", 1) {
		t.Fatalf("the refusal names the edited command: %v", un)
	}
}

func assignHooks(w *hookWorld, fail map[string]int) []string {
	var lines []string
	for _, ph := range []string{"pre-create", "pre-assign", "post-create", "post-assign"} {
		lines = append(lines, hookLine(ph, "dump", w.cmd(ph, fail[ph])))
	}
	return lines
}

func envMap(s string) map[string]string {
	out := map[string]string{}
	var key string
	for _, line := range strings.Split(strings.TrimSuffix(s, "\n"), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && strings.HasPrefix(k, "GIT_SLOT_") {
			key = k
			out[k] = v
			continue
		}
		out[key] += "\n" + line
	}
	return out
}

// TestHookAssignStdinJSONAndEnv: a creating assign runs pre-create and
// pre-assign before anything exists, post-create on the new free slot,
// and post-assign on the result, each with its JSON on stdin and the
// scalar variables, and returns the log in meta.log_path.
func TestHookAssignStdinJSONAndEnv(t *testing.T) {
	w := newHookWorld(t)
	w.project(assignHooks(w, nil)...)
	w.approveAll()
	tip := w.git(w.repo, "rev-parse", "origin/main")
	r := w.do("assign", "feat")
	res := data(t, r)
	if got := strings.Join(w.order(), ","); got != "pre-create,pre-assign,post-create,post-assign" {
		t.Fatalf("phase order: %s", got)
	}
	s := w.slot(1)
	for _, ph := range []string{"pre-create", "pre-assign", "post-create", "post-assign"} {
		env := envMap(w.dumped(ph, "env"))
		event := strings.SplitN(ph, "-", 2)[1]
		want := map[string]string{"GIT_SLOT_EVENT": event, "GIT_SLOT_PHASE": ph, "GIT_SLOT_ID": "slot-01", "GIT_SLOT_PATH": s,
			"GIT_SLOT_MAIN": w.repo, "GIT_SLOT_BRANCH": "feat", "GIT_SLOT_SUBMODULES_INITIALIZED": "", "GIT_SLOT_SUBMODULES_UNINITIALIZED": ""}
		for k, v := range want {
			if env[k] != v {
				t.Errorf("%s: %s=%q, want %q", ph, k, env[k], v)
			}
		}
	}
	for _, ph := range []string{"pre-create", "pre-assign"} {
		if w.dumped(ph, "slot_exists") != "no\n" {
			t.Errorf("%s must run before the slot exists", ph)
		}
		if strings.TrimSpace(w.dumped(ph, "pwd")) != w.repo {
			t.Errorf("%s runs in slot 0 while the slot does not exist", ph)
		}
		plan := w.stdin(ph)
		if plan["slot"] != float64(1) || plan["branch"] != "feat" || plan["created_slot"] != true || plan["created_branch"] != true || plan["head"] != tip {
			t.Errorf("%s plan: %v", ph, plan)
		}
		if _, has := plan["changed"]; has {
			t.Errorf("%s gets the plan, not a result: %v", ph, plan)
		}
	}
	created := w.stdin("post-create")
	if created["slot"] != float64(1) || created["path"] != s || created["head"] != tip || created["branch"] != "feat" {
		t.Errorf("post-create result: %v", created)
	}
	if strings.TrimSpace(w.dumped("post-create", "pwd")) != s {
		t.Error("post-create runs in the new slot")
	}
	if got := w.stdin("post-assign"); got["changed"] != true || got["slot"] != float64(1) || got["path"] != s || got["dry_run"] != false {
		t.Errorf("post-assign result: %v", got)
	}
	if res["slot"] != float64(1) {
		t.Fatalf("assign: %v", res)
	}
	lp := logPath(t, r)
	if !strings.HasPrefix(lp, filepath.Join(w.stateDir(), "logs")+string(filepath.Separator)) {
		t.Fatalf("meta.log_path %q is not under the state dir", lp)
	}
	b, err := os.ReadFile(lp)
	if err != nil || !strings.Contains(string(b), "hook post-assign says hi") || !strings.Contains(string(b), "hook pre-create warns") {
		t.Fatalf("hook output must go to the log: %v\n%s", err, b)
	}

	// Rerunning reuses the slot: no create hooks, assign hooks see changed:false.
	if err := os.RemoveAll(w.out); err != nil {
		t.Fatal(err)
	}
	data(t, w.do("assign", "feat"))
	if got := strings.Join(w.order(), ","); got != "pre-assign,post-assign" {
		t.Fatalf("an idempotent assign runs only the assign hooks: %s", got)
	}
	if w.stdin("post-assign")["changed"] != false {
		t.Fatal("post-assign sees changed:false on a rerun")
	}
}

// TestHookPreRejectionWritesNothing: a pre-* hook that exits non-zero stops
// the verb before any lock or write, with exit 5 hook_rejected naming the
// hook and the log.
func TestHookPreRejectionWritesNothing(t *testing.T) {
	w := newHookWorld(t)
	w.project(assignHooks(w, map[string]int{"pre-assign": 3})...)
	w.approveAll()
	r := w.do("assign", "feat")
	e := wantError(t, r, 5, envelope.CodeHookRejected)
	d := e["details"].(map[string]any)
	if d["phase"] != "pre-assign" || d["name"] != "dump" || d["exit_code"] != float64(3) || d["log_path"] != logPath(t, r) || logPath(t, r) == "" {
		t.Fatalf("details: %v", d)
	}
	if envelopeOf(t, r)["changed"] != false {
		t.Fatal("a rejection changes nothing")
	}
	if got := strings.Join(w.order(), ","); got != "pre-create,pre-assign" {
		t.Fatalf("hooks that ran: %s", got)
	}
	if _, err := os.Stat(filepath.Join(w.root, "repo.slots")); !os.IsNotExist(err) {
		t.Fatal("a rejected assign created the pool")
	}
	if b := w.git(w.repo, "branch", "--list", "feat"); b != "" {
		t.Fatalf("a rejected assign created the branch: %q", b)
	}
}

// TestHookPostCreateFailureLeavesTheSlotFree: assign's post-create hook
// failing stops it on the new slot, which stays free: exit 5 hook_failed,
// changed:true, and next_action reruns that hook.
func TestHookPostCreateFailureLeavesTheSlotFree(t *testing.T) {
	w := newHookWorld(t)
	w.project(assignHooks(w, map[string]int{"post-create": 1})...)
	w.approveAll()
	r := w.do("assign", "feat")
	e := wantError(t, r, 5, envelope.CodeHookFailed)
	if m := envelopeOf(t, r); m["changed"] != true {
		t.Fatalf("the slot was created: changed must be true: %v", m)
	}
	if e["next_action"] != "git-slot hook run post-create slot-01" {
		t.Fatalf("next_action: %v", e["next_action"])
	}
	if w.ran("post-assign") {
		t.Fatal("post-assign ran after a failed post-create")
	}
	row := rows(t, w.do("ls"))[0]
	if row["state"] != "free" || row["branch"] != "" {
		t.Fatalf("the new slot must stay free: %v", row)
	}
	// The next_action reruns the hook on the free slot once it is fixed.
	w.project(assignHooks(w, nil)...)
	w.approveAll()
	os.RemoveAll(w.out)
	next := strings.Fields(e["next_action"].(string))[1:]
	data(t, w.do(next...))
	if c := w.stdin("post-create"); c["slot"] != float64(1) || c["path"] != w.slot(1) {
		t.Fatalf("hook run post-create: %v", c)
	}
	// A rerun takes the free slot without creating one.
	os.RemoveAll(w.out)
	if res := data(t, w.do("assign", "feat")); res["slot"] != float64(1) || res["created_slot"] != false {
		t.Fatalf("rerun: %v", res)
	}
	if got := strings.Join(w.order(), ","); got != "pre-assign,post-assign" {
		t.Fatalf("rerun hooks: %s", got)
	}
}

// TestHookPostFailureAfterTargetIsExit7: a post-assign or post-park hook
// that fails after the target state was reached is exit 7 hook_failed,
// changed:true, with the result in data.
func TestHookPostFailureAfterTargetIsExit7(t *testing.T) {
	w := newHookWorld(t)
	w.project(hookLine("post-assign", "dump", w.cmd("post-assign", 2)), hookLine("post-park", "dump", w.cmd("post-park", 4)))
	w.approveAll()
	r := w.do("assign", "feat")
	wantError(t, r, 7, envelope.CodeHookFailed)
	m := envelopeOf(t, r)
	if m["changed"] != true || m["data"].(map[string]any)["slot"] != float64(1) || logPath(t, r) == "" {
		t.Fatalf("post-assign failure: %v", m)
	}
	if row := rows(t, w.do("ls"))[0]; row["state"] != "attached" || row["branch"] != "feat" {
		t.Fatalf("the slot holds the branch: %v", row)
	}
	r = w.do("park", "feat")
	wantError(t, r, 7, envelope.CodeHookFailed)
	if m := envelopeOf(t, r); m["changed"] != true || m["data"].(map[string]any)["outcome"] != "deliver" {
		t.Fatalf("post-park failure: %v", m)
	}
	if row := rows(t, w.do("ls"))[0]; row["state"] != "free" {
		t.Fatalf("the slot is parked: %v", row)
	}
	if got := w.stdin("post-park"); got["changed"] != true || got["slot"] != float64(1) {
		t.Fatalf("post-park result: %v", got)
	}
}

// TestHookNoHooksFlagSkipsHooksAndApproval: --no-hooks runs assign, park,
// and remove with failing and unapproved hooks configured, and runs none.
func TestHookNoHooksFlagSkipsHooksAndApproval(t *testing.T) {
	w := newHookWorld(t)
	w.user(hookLine("pre-assign", "u", w.cmd("u", 1)))
	var lines []string
	for _, ph := range []string{"pre-create", "post-create", "pre-assign", "post-assign", "pre-park", "post-park", "pre-remove", "post-remove"} {
		lines = append(lines, hookLine(ph, "x", w.cmd(ph, 1)))
	}
	w.project(lines...)
	for _, args := range [][]string{{"assign", "feat", "--no-hooks"}, {"park", "feat", "--no-hooks"}, {"remove", "1", "--confirm", "1", "--no-hooks"}} {
		r := w.do(args...)
		data(t, r)
		if logPath(t, r) != "" {
			t.Fatalf("%v ran a hook", args)
		}
	}
	if len(w.order()) != 0 {
		t.Fatalf("hooks ran: %v", w.order())
	}
	if _, err := os.Stat(filepath.Join(w.stateDir(), "logs")); !os.IsNotExist(err) {
		t.Fatal("--no-hooks created a hook log")
	}
}

// TestHookDryRunRunsNoHooks: a preview runs no hook and needs no approval.
func TestHookDryRunRunsNoHooks(t *testing.T) {
	w := newHookWorld(t)
	w.project(assignHooks(w, nil)...)
	before := strictFingerprint(t, w.stateDir())
	data(t, w.do("assign", "feat", "--dry-run"))
	if len(w.order()) != 0 {
		t.Fatal("a dry run ran hooks")
	}
	sameFiles(t, "a dry run", before, strictFingerprint(t, w.stateDir()))
}

// TestHookPlanChangedBetweenHooksAndLock: when the world changes between
// the plan the pre-* hooks saw and the plan under the lock, the verb
// refuses with retryable plan_changed and writes nothing.
func TestHookPlanChangedBetweenHooksAndLock(t *testing.T) {
	w := newHookWorld(t)
	// The pre-assign hook creates the branch the plan was going to create.
	w.project(hookLine("pre-assign", "race", fmt.Sprintf("git -C '%s' branch feat origin/main 2>/dev/null || true", w.repo)))
	w.approveAll()
	r := w.do("assign", "feat")
	e := wantError(t, r, 5, envelope.CodePlanChanged)
	if e["retryable"] != true || envelopeOf(t, r)["changed"] != false {
		t.Fatalf("plan_changed must be retryable with nothing changed: %v", e)
	}
	if _, err := os.Stat(filepath.Join(w.root, "repo.slots")); !os.IsNotExist(err) {
		t.Fatal("plan_changed created the pool")
	}
	// The retry sees a plan that holds.
	data(t, w.do("assign", "feat"))

	// park: the pre-park hook commits in the slot, so its tip moves.
	w.project(hookLine("pre-park", "race", fmt.Sprintf("git -C '%s' -c user.name=t -c user.email=t@t commit -q --allow-empty -m late", w.slot(1))))
	w.approveAll()
	w.git(w.slot(1), "push", "-q", "origin", "feat")
	pushed := w.git(w.slot(1), "rev-parse", "HEAD")
	wantError(t, w.do("park", "feat"), 5, envelope.CodePlanChanged)
	// Only the hook's own commit moved the slot: park detached nothing,
	// deleted no branch, and left the mark.
	if b := w.git(w.slot(1), "branch", "--show-current"); b != "feat" || strings.TrimSpace(w.mark(1)) != "git-slot:attached" ||
		w.git(w.slot(1), "rev-parse", "HEAD~1") != pushed {
		t.Fatalf("plan_changed park changed the slot: branch %q mark %q", b, w.mark(1))
	}
	if row := rows(t, w.do("ls"))[0]; row["state"] != "attached" || row["branch"] != "feat" {
		t.Fatalf("slot must stay attached: %v", row)
	}
}

// TestHookParkAndRemovePlansAndResults: pre-park sees the plan (after the
// --confirm check), post-park the result; pre-remove and post-remove the
// remove plan and result, post-remove from slot 0 once the slot is gone.
func TestHookParkAndRemovePlansAndResults(t *testing.T) {
	w := newHookWorld(t)
	var lines []string
	for _, ph := range []string{"pre-park", "post-park", "pre-remove", "post-remove"} {
		lines = append(lines, hookLine(ph, "dump", w.cmd(ph, 0)))
	}
	w.project(lines...)
	w.approveAll()
	data(t, w.do("assign", "feat"))
	w.writeFile(filepath.Join(w.slot(1), "scratch.txt"), "x\n")
	wantError(t, w.do("park", "feat", "--discard"), 2, envelope.CodeConfirmationRequired)
	if w.ran("pre-park") {
		t.Fatal("pre-park ran before --confirm was checked")
	}
	data(t, w.do("park", "feat", "--discard", "--confirm", "1"))
	plan := w.stdin("pre-park")
	if plan["outcome"] != "abandon" || plan["branch"] != "feat" || plan["slot"] != float64(1) || fmt.Sprint(plan["discard"]) != "[scratch.txt]" {
		t.Fatalf("pre-park plan: %v", plan)
	}
	if _, has := plan["changed"]; has {
		t.Fatal("pre-park gets the plan, not a result")
	}
	env := envMap(w.dumped("pre-park", "env"))
	if env["GIT_SLOT_EVENT"] != "park" || env["GIT_SLOT_BRANCH"] != "feat" || env["GIT_SLOT_ID"] != "slot-01" {
		t.Fatalf("pre-park env: %v", env)
	}
	if res := w.stdin("post-park"); res["changed"] != true || res["outcome"] != "abandon" {
		t.Fatalf("post-park result: %v", res)
	}

	data(t, w.do("remove", "1", "--confirm", "1"))
	if p := w.stdin("pre-remove"); p["slot"] != float64(1) || p["path"] != w.slot(1) || p["head"] == "" {
		t.Fatalf("pre-remove plan: %v", p)
	}
	if w.dumped("pre-remove", "slot_exists") != "yes\n" || w.dumped("post-remove", "slot_exists") != "no\n" {
		t.Fatal("pre-remove runs before the slot goes, post-remove after")
	}
	if strings.TrimSpace(w.dumped("post-remove", "pwd")) != w.repo {
		t.Fatal("post-remove runs in slot 0")
	}
	if res := w.stdin("post-remove"); res["changed"] != true || res["slot_id"] != "slot-01" {
		t.Fatalf("post-remove result: %v", res)
	}
}

// TestHookRunVerb: `hook run <phase> <slot>` feeds a phase's hooks what
// the matching dry run reports for the slot; approval still applies.
func TestHookRunVerb(t *testing.T) {
	w := newHookWorld(t)
	w.project(hookLine("pre-park", "dump", w.cmd("pre-park", 0)), hookLine("post-create", "dump", w.cmd("post-create", 6)))
	data(t, w.do("assign", "feat", "--no-hooks"))
	wantError(t, w.do("hook", "run", "pre-park", "1"), 6, envelope.CodeHookUnapproved)
	w.approveAll()
	r := w.do("hook", "run", "pre-park", "1")
	got := data(t, r)
	if got["phase"] != "pre-park" || got["slot_id"] != "slot-01" || logPath(t, r) == "" {
		t.Fatalf("hook run: %v", got)
	}
	if p := w.stdin("pre-park"); p["outcome"] != "deliver" || p["branch"] != "feat" {
		t.Fatalf("hook run pre-park plan: %v", p)
	}
	r = w.do("hook", "run", "post-create", "slot-01")
	wantError(t, r, 5, envelope.CodeHookFailed)
	if c := w.stdin("post-create"); c["slot"] != float64(1) || c["branch"] != "feat" {
		t.Fatalf("hook run post-create data: %v", c)
	}
	wantError(t, w.do("hook", "run", "pre-nothing", "1"), 2, envelope.CodeUsage)
	wantError(t, w.do("hook", "run", "pre-park", "9"), 4, envelope.CodeNotFound)
	if row := rows(t, w.do("ls"))[0]; row["state"] != "attached" {
		t.Fatalf("hook run changed the slot: %v", row)
	}
}

// TestHookTimeoutRejectsAndKills: a pre hook that outlives --timeout is
// killed and rejects the command.
func TestHookTimeoutRejectsAndKills(t *testing.T) {
	w := newHookWorld(t)
	w.user(hookLine("pre-assign", "slow", "sleep 30"))
	r := w.do("assign", "feat", "--timeout", "3s")
	e := wantError(t, r, 5, envelope.CodeHookRejected)
	if e["details"].(map[string]any)["timed_out"] != true {
		t.Fatalf("details: %v", e)
	}
}

// TestHookSubmoduleListsReachTheHooks: post-create and post-assign get
// the slot's initialized and uninitialized active submodules, one
// slot-relative path per line, including a clone that failed (assign then
// still reaches its target: exit 7 submodules_incomplete, hooks ran).
func TestHookSubmoduleListsReachTheHooks(t *testing.T) {
	w := newSubWorld(t)
	if err := os.RemoveAll(filepath.Join(w.repo, ".git", "modules", "bee")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(w.b, w.b+".away"); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(w.root, "lists")
	dump := func(ph string) string {
		return fmt.Sprintf(`mkdir -p '%s' && printf '%%s' "$GIT_SLOT_SUBMODULES_INITIALIZED" > '%s/%s.init' && printf '%%s' "$GIT_SLOT_SUBMODULES_UNINITIALIZED" > '%s/%s.uninit'`, out, out, ph, out, ph)
	}
	cfg := strings.Join([]string{hookLine("post-create", "lists", dump("post-create")), hookLine("post-assign", "lists", dump("post-assign"))}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(w.env["GIT_SLOT_STATE_DIR"], "config.toml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	r := w.do("assign", "feat")
	wantError(t, r, 7, envelope.CodeSubmodulesIncomplete)
	lines := func(name string) string {
		b, err := os.ReadFile(filepath.Join(out, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		l := strings.Split(string(b), "\n")
		sort.Strings(l)
		return strings.Join(l, ",")
	}
	for _, ph := range []string{"post-create", "post-assign"} {
		if got := lines(ph + ".init"); got != "libs/a,libs/a/deep/n" {
			t.Errorf("%s initialized: %q", ph, got)
		}
		if got := lines(ph + ".uninit"); got != "libs/b" {
			t.Errorf("%s uninitialized: %q", ph, got)
		}
	}
}

// TestHookRejectedDestructivePreflightKeepsEverything: the preflight of an
// abandon or a remove is the real command stopped at its gate, so a pre-*
// hook that rejects must leave every change, commit, branch, and slot.
func TestHookRejectedDestructivePreflightKeepsEverything(t *testing.T) {
	w := newHookWorld(t)
	w.user(hookLine("pre-park", "deny", "exit 1"), hookLine("pre-remove", "deny", "exit 1"))
	data(t, w.do("assign", "feat"))
	s := w.slot(1)
	w.writeFile(filepath.Join(s, "scratch.txt"), "keep me\n")
	unpushed := w.commit(s, "unpushed")
	wantError(t, w.do("park", "feat", "--discard", "--confirm", "1"), 5, envelope.CodeHookRejected)
	if _, err := os.Stat(filepath.Join(s, "scratch.txt")); err != nil {
		t.Fatalf("a rejected abandon discarded the untracked file: %v", err)
	}
	if b := w.git(s, "branch", "--show-current"); b != "feat" || w.git(s, "rev-parse", "HEAD") != unpushed || strings.TrimSpace(w.mark(1)) != "git-slot:attached" {
		t.Fatalf("a rejected abandon moved the slot: branch %q mark %q", b, w.mark(1))
	}
	data(t, w.do("park", "feat", "--discard", "--confirm", "1", "--no-hooks"))
	wantError(t, w.do("remove", "1", "--confirm", "1"), 5, envelope.CodeHookRejected)
	if row := rows(t, w.do("ls"))[0]; row["state"] != "free" || row["path"] != s {
		t.Fatalf("a rejected remove deleted the slot: %v", row)
	}
}

// TestHookPreHooksKeepSubmoduleAndSquashOutcomes: a verb with pre-* hooks
// plans through its gate (the preview, the fetch) before writing; with
// hooks that approve everything, the outcomes stay those of a run without
// hooks: a failed clone is still exit 7, a slot with submodules still
// goes, and a squash merge origin made while the local origin/main is
// stale is still delivered (a no-fetch plan would refuse it).
func TestHookPreHooksKeepSubmoduleAndSquashOutcomes(t *testing.T) {
	sw := newSubWorld(t)
	approve := strings.Join([]string{hookLine("pre-assign", "ok", "true"), hookLine("pre-create", "ok", "true"),
		hookLine("pre-park", "ok", "true"), hookLine("pre-remove", "ok", "true")}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(sw.env["GIT_SLOT_STATE_DIR"], "config.toml"), []byte(approve), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(sw.repo, ".git", "modules", "bee")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(sw.b, sw.b+".away"); err != nil {
		t.Fatal(err)
	}
	r := sw.do("assign", "feat")
	wantError(t, r, 7, envelope.CodeSubmodulesIncomplete)
	if u := envelopeOf(t, r)["data"].(map[string]any)["submodules_uninitialized"].([]any); len(u) != 1 || u[0] != "libs/b" {
		t.Fatalf("uninitialized: %v", u)
	}
	if err := os.Rename(sw.b+".away", sw.b); err != nil {
		t.Fatal(err)
	}
	data(t, sw.do("assign", "feat"))
	sw.park(1, "feat")
	if gone := data(t, sw.do("remove", "1", "--confirm", "1")); gone["changed"] != true {
		t.Fatalf("remove with submodules: %v", gone)
	}

	w := newRepoWorld(t)
	if err := os.WriteFile(filepath.Join(w.env["GIT_SLOT_STATE_DIR"], "config.toml"), []byte(approve), 0o644); err != nil {
		t.Fatal(err)
	}
	data(t, w.do("assign", "feat"))
	s := w.slot(1)
	put := func(dir string) {
		if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("one\ntwo\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		w.git(dir, "add", "f.txt")
		w.git(dir, "commit", "-q", "-m", "f")
	}
	put(s)
	// origin squash-merges the same change from another clone; this
	// repository's origin/main does not know yet.
	other := filepath.Join(w.root, "other")
	w.git(w.root, "clone", "-q", w.origin, other)
	w.commit(other, "unrelated")
	put(other)
	w.git(other, "push", "-q", "origin", "main")
	wantError(t, w.do("park", "feat", "--dry-run"), 5, envelope.CodeUnpushedCommits)
	res := data(t, w.do("park", "feat"))
	if m := res["members"].([]any)[0].(map[string]any); m["delivered"] != "squash" {
		t.Fatalf("hooked park of a squash-merged slot: %v", m)
	}
}

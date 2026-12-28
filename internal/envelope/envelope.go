// Package envelope owns the output contract of every git-slot invocation: a
// closed set of error codes, the exit code each maps to (spec §3.2), and the
// one function that writes stdout. It is the only package that may touch the
// process's stdout and stderr; an AST test in package cli enforces that.
package envelope

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// Version is the envelope schema version, the "v" field. The shape changes
// only by addition.
const Version = 1

// Code is a closed enum of error codes. Callers branch on it, so a new value
// is a contract change: add it to codeTable with its exit class and
// description, and never renumber an existing one.
type Code string

const (
	CodeInternal             Code = "internal"
	CodeGitFailed            Code = "git_failed"
	CodeCancelled            Code = "cancelled"
	CodeUsage                Code = "usage"
	CodeInvalidInput         Code = "invalid_input"
	CodeConfirmationRequired Code = "confirmation_required"
	CodeConfirmationMismatch Code = "confirmation_mismatch"
	CodeTTYRequired          Code = "tty_required"
	CodeUnknownConfigKey     Code = "unknown_config_key"
	CodeInvalidConfig        Code = "invalid_config"
	CodeNotFound             Code = "not_found"
	CodeResourceLocked       Code = "resource_locked"
	CodePreconditionFailed   Code = "precondition_failed"
	CodeRollbackIncomplete   Code = "rollback_incomplete"
	CodePoolFull             Code = "pool_full"
	CodeBaseUnset            Code = "base_unset"
	CodeSlotNotFree          Code = "slot_not_free"
	CodeMainWorktree         Code = "main_worktree"
	CodeBranchCheckedOut     Code = "branch_checked_out"
	CodeStartPointConflict   Code = "start_point_conflict"
	CodeRemoteAuth           Code = "remote_auth"
	CodeDirty                Code = "dirty"
	CodeAnchorConflict       Code = "anchor_conflict"
	CodeSubmodulesIncomplete Code = "submodules_incomplete"
	CodeUnpushedCommits      Code = "unpushed_commits"
	CodeHookUnapproved       Code = "hook_unapproved"
	CodeHookRejected         Code = "hook_rejected"
	CodeHookFailed           Code = "hook_failed"
	CodePlanChanged          Code = "plan_changed"
	CodeLeaseMismatch        Code = "lease_mismatch"
	CodeSlotBroken           Code = "slot_broken"
	CodeBranchExists         Code = "branch_exists"
)

// CodeInfo is one row of `git-slot schema errors`.
type CodeInfo struct {
	Code        Code   `json:"code"`
	Exit        int    `json:"exit"`
	Retryable   bool   `json:"retryable"`
	Description string `json:"description"`
}

var codeTable = []CodeInfo{
	{CodeInternal, 1, false, "unexpected failure inside git-slot; details or a crash dump say where"},
	{CodeCancelled, 1, true, "a deadline or cancellation stopped a git command before it finished; retry, or allow more time"},
	{CodeGitFailed, 1, false, "a git command failed; details.argv and details.stderr say which and why. Exit 7 (changed: true, data holds the result) when park released the slot but kept a branch that moved after it was checked (details.kept)"},
	{CodeUsage, 2, false, "unknown command or flag, a missing argument, or a malformed value; next_action is the help page"},
	{CodeInvalidInput, 2, false, "a value failed its input kind (branch, slot, target, rev, path, digest, name, fields); details.kind and details.reason say why"},
	{CodeConfirmationRequired, 2, false, "a destructive verb ran without its --confirm <target>; -y/--yes never counts"},
	{CodeConfirmationMismatch, 2, false, "--confirm named a different target than the command acts on"},
	{CodeTTYRequired, 2, false, "an interactive command (tui, or a bare git-slot) needs a terminal, and refuses --json and --no-input; agents use the non-interactive verbs"},
	{CodeUnknownConfigKey, 2, false, "a config file has a top-level key git-slot does not accept; only max_slots and the 8 hook tables exist"},
	{CodeInvalidConfig, 2, false, "a config file is not valid TOML or a value has the wrong type or range"},
	{CodeNotFound, 4, false, "the named slot, branch, directory, or file does not exist"},
	{CodeResourceLocked, 5, true, "another git-slot process holds the lock; retry after details.retry_after_ms"},
	{CodePreconditionFailed, 5, false, "the environment does not allow the operation (for example HOME is unset, or the directory is not in a git repository)"},
	{CodeRollbackIncomplete, 1, false, "an operation failed and undoing its partial change failed too; details.recover lists the commands that finish the repair"},
	{CodePoolFull, 5, false, "every slot is taken and max_slots is reached; park or remove a slot, or raise max_slots"},
	{CodeBaseUnset, 5, false, "no start point for a new branch: origin did not answer and origin/HEAD is not set locally; pass --from <rev>"},
	{CodeSlotNotFree, 5, false, "the slot is busy, attached to a branch, or broken; details.state and details.problems say which"},
	{CodeMainWorktree, 5, false, "slot 0 is the main worktree: it is never assigned, parked, or removed"},
	{CodeBranchCheckedOut, 5, false, "the branch is checked out in another worktree (details.path): slot 0, a worktree outside the pool, or a slot other than --slot"},
	{CodeStartPointConflict, 5, false, "--from names a different commit than the branch the slot takes (the local branch, else origin/<branch>); drop --from to reuse it"},
	{CodeRemoteAuth, 3, false, "origin refused authentication; fix the credentials (details.stderr says what git saw) and retry"},
	{CodeDirty, 5, false, "a member (the parent or a submodule, details.member) has uncommitted changes or an operation in progress; nothing was changed"},
	{CodeAnchorConflict, 5, false, "a submodule's branch and the commit the parent records for it have diverged (details.member); nothing was changed"},
	{CodeUnpushedCommits, 5, false, "park would drop commits that reached no origin (details.members names each member and its commits); nothing was changed. Push them, or abandon them with --discard --confirm <slot>"},
	{CodeLeaseMismatch, 5, false, "park --lease named an occupancy the slot no longer holds (it was released, reassigned, or removed and recreated) or never held; nothing was changed. A mismatch found before the pre-park hooks runs no hook; one found after them runs no post-park hook. details.state says what the slot is now"},
	{CodeSlotBroken, 5, false, "park --lease matched the slot's occupancy, but the slot is too broken to release (details.problems: what is in the way, each with its next_action); nothing was changed"},
	{CodeBranchExists, 5, false, "assign --new-branch found the branch already there (details.reason: a local branch, origin's namesake, or a worktree that holds it); nothing was changed. A branch another process creates after those checks is refused at the switch, and a worktree it starts on an unborn branch of that name is refused when the last worktree read, right before the switch, sees it; either way a slot assign created stays free (changed: true, data.attached false). An unborn checkout started after that last read is outside the guarantee"},
	{CodeHookUnapproved, 6, false, "a project hook the command could run has not been approved; details.unapproved lists each (phase, name, command, digest) and next_action approves one. Nothing was changed"},
	{CodeHookRejected, 5, false, "a pre-* hook exited non-zero (or timed out); the command stopped before its first write. details name the hook and meta.log_path holds its output"},
	{CodePlanChanged, 5, true, "between the pre-* hooks and the lock the plan they approved changed (another process moved the slot or branch); nothing was changed, retry"},
	{CodeHookFailed, 7, false, "a post-* hook failed after the command reached its target (exit 7, changed: true); a post-create hook inside assign exits 5 instead, leaving the new slot free. details name the hook and meta.log_path holds its output"},
	{CodeSubmodulesIncomplete, 7, false, "the slot holds the branch but some active submodules could not be cloned (data.submodules_uninitialized; one with no local copy whose origin refuses or does not answer is skipped instead) or their interrupted checkout healed (state unanchored in data.submodules); rerunning assign retries"},
}

// ExitClass is one published exit status and what it means.
type ExitClass struct {
	Exit    int    `json:"exit"`
	Name    string `json:"name"`
	Meaning string `json:"meaning"`
}

// exitClasses is spec §3.2. A code's exit must be one of these; tool-specific
// classes 6 and 7 are fixed by the spec, never renumbered.
var exitClasses = []ExitClass{
	{0, "ok", "success, a preview (--dry-run), or an idempotent no-op (changed: false)"},
	{1, "runtime", "runtime failure, or a rollback that did not complete"},
	{2, "usage", "bad arguments, a hostile or malformed id, or a destructive verb without --confirm"},
	{3, "auth", "the remote refused authentication"},
	{4, "not_found", "the target does not exist"},
	{5, "conflict", "a conflict or failed precondition (dirty, locked, pool full, ...)"},
	{6, "hook_unapproved", "a project hook has not been approved"},
	{7, "incomplete", "the target state was reached but an attachment (hook, submodule) did not complete"},
}

// ExitIncomplete is exit class 7: the target state was reached but an
// attachment did not complete.
const ExitIncomplete = 7

// ExitClasses lists exit statuses 0..7 in order.
func ExitClasses() []ExitClass { return append([]ExitClass(nil), exitClasses...) }

// Codes lists every error code, sorted by exit then name.
func Codes() []CodeInfo {
	out := append([]CodeInfo(nil), codeTable...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Exit != out[j].Exit {
			return out[i].Exit < out[j].Exit
		}
		return out[i].Code < out[j].Code
	})
	return out
}

func info(c Code) (CodeInfo, bool) {
	for _, row := range codeTable {
		if row.Code == c {
			return row, true
		}
	}
	return CodeInfo{}, false
}

// ExitCode maps a code to its exit status; an undeclared code is a runtime
// failure (1).
func ExitCode(c Code) int {
	if row, ok := info(c); ok {
		return row.Exit
	}
	return 1
}

// Error is a failure with a code from the closed enum.
type Error struct {
	Code      Code   `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
	Hint      string `json:"hint,omitempty"`
	// NextAction is the exact command that moves the caller forward.
	NextAction string `json:"next_action,omitempty"`
	Details    any    `json:"details,omitempty"`
	// Changed says the command changed state before it failed; it is
	// written at the envelope's top level.
	Changed bool `json:"-"`
	// Exit overrides the code's exit status when set (WithExit): one code
	// can mean two outcomes, as hook_failed does (7 after the target was
	// reached, 5 when assign's post-create hook leaves the slot free).
	Exit int `json:"-"`
}

// ExitStatus is the process exit status this error reports.
func (e *Error) ExitStatus() int {
	if e.Exit != 0 {
		return e.Exit
	}
	return ExitCode(e.Code)
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Message }

// New builds an Error; Retryable comes from the code's table row.
func New(code Code, format string, args ...any) *Error {
	row, _ := info(code)
	return &Error{Code: code, Message: fmt.Sprintf(format, args...), Retryable: row.Retryable}
}

// WithHint sets the hint and returns the same error.
func (e *Error) WithHint(h string) *Error { e.Hint = h; return e }

// WithNextAction sets the runnable next step and returns the same error.
func (e *Error) WithNextAction(cmd string) *Error { e.NextAction = cmd; return e }

// WithDetails sets details and returns the same error.
func (e *Error) WithDetails(d any) *Error { e.Details = d; return e }

// WithExit overrides the code's exit status. Only the failure classes 1..7
// exist; any other value is a bug at the call site, so it panics.
func (e *Error) WithExit(exit int) *Error {
	if exit < 1 || exit > 7 {
		panic(fmt.Sprintf("envelope: exit %d is not a failure class (1..7)", exit))
	}
	e.Exit = exit
	return e
}

// MarkChanged records that state changed before the failure.
func (e *Error) MarkChanged() *Error { e.Changed = true; return e }

// As converts any error to an *Error; an untyped error is internal.
func As(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: CodeInternal, Message: err.Error()}
}

// Meta describes the invocation that produced the envelope.
type Meta struct {
	// Command is the verb's id ("skill.install"); "" before one resolved.
	Command  string `json:"command"`
	AsOf     string `json:"as_of"`
	Complete bool   `json:"complete"`
	TraceID  string `json:"trace_id,omitempty"`
	// LogPath is the file that holds the output of the hooks this
	// invocation ran; "" when none ran.
	LogPath string `json:"log_path,omitempty"`
}

// MetaFor stamps the command id and time.
func MetaFor(command string, now time.Time, complete bool) Meta {
	return Meta{Command: command, AsOf: now.UTC().Format(time.RFC3339), Complete: complete}
}

type success struct {
	OK       bool     `json:"ok"`
	V        int      `json:"v"`
	Data     any      `json:"data"`
	Meta     Meta     `json:"meta"`
	Warnings []string `json:"warnings"`
}

type failure struct {
	OK       bool     `json:"ok"`
	V        int      `json:"v"`
	Error    *Error   `json:"error"`
	Changed  bool     `json:"changed"`
	Exit     int      `json:"exit"`
	Data     any      `json:"data,omitempty"`
	Meta     Meta     `json:"meta"`
	Warnings []string `json:"warnings"`
}

// Format selects the machine envelope or human text.
type Format int

const (
	FormatJSON Format = iota
	FormatText
)

// Renderer turns a verb's data into human text.
type Renderer func(data any) string

// Response is one invocation's outcome. Err with Data is a partial result:
// the target was reached but something attached to it failed.
type Response struct {
	Meta     Meta
	Data     any
	Warnings []string
	Err      *Error
}

// Streams are the two output channels; Process returns the real ones.
type Streams struct {
	Out, Err io.Writer
	// OutTTY says stdout is a terminal, which selects text by default.
	OutTTY bool
}

// Write prints r and returns the exit status. JSON mode writes exactly one
// envelope to stdout and nothing to stderr. Text mode writes data to stdout
// and every diagnostic to stderr, so a failure leaves stdout empty.
func Write(s Streams, f Format, r Response, render Renderer) int {
	warnings := r.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	if f == FormatJSON {
		enc := json.NewEncoder(s.Out)
		enc.SetEscapeHTML(false)
		if r.Err != nil {
			exit := r.Err.ExitStatus()
			_ = enc.Encode(failure{V: Version, Error: r.Err, Changed: r.Err.Changed, Exit: exit, Data: r.Data, Meta: r.Meta, Warnings: warnings})
			return exit
		}
		// A success the caller never received is not a success.
		if err := enc.Encode(success{OK: true, V: Version, Data: r.Data, Meta: r.Meta, Warnings: warnings}); err != nil {
			return 1
		}
		return 0
	}
	if r.Err != nil {
		fmt.Fprintf(s.Err, "error [%s]: %s\n", r.Err.Code, r.Err.Message)
		if r.Err.Details != nil {
			fmt.Fprint(s.Err, ensureNL(indentJSON(r.Err.Details)))
		}
		if r.Err.Hint != "" {
			fmt.Fprintf(s.Err, "hint: %s\n", r.Err.Hint)
		}
		if r.Err.NextAction != "" {
			fmt.Fprintf(s.Err, "next: %s\n", r.Err.NextAction)
		}
		for _, w := range warnings {
			fmt.Fprintf(s.Err, "warning: %s\n", w)
		}
		return r.Err.ExitStatus()
	}
	fmt.Fprint(s.Out, ensureNL(safe(render, r.Data)))
	for _, w := range warnings {
		fmt.Fprintf(s.Err, "warning: %s\n", w)
	}
	return 0
}

// safe runs a renderer and falls back to indented JSON if it panics, so a
// renderer that meets unexpected data cannot turn a success into a crash.
func safe(render Renderer, v any) (s string) {
	if render == nil {
		return indentJSON(v)
	}
	defer func() {
		if recover() != nil {
			s = indentJSON(v)
		}
	}()
	return render(v)
}

func indentJSON(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	return b.String()
}

func ensureNL(s string) string {
	if s == "" || strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

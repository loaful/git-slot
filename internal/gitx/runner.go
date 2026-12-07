package gitx

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/sanitize"
)

// Runner runs guarded git commands in one directory.
type Runner struct {
	// Dir is the working directory (git's -C); never a global option.
	Dir string
	// Environ is the base environment; nil means the process environment.
	Environ []string
	// program is "git" except in tests.
	program string
	// gitDir: Dir is a git dir (a module store), not a worktree.
	gitDir bool
	// proof: reads that prove delivery see only the original objects.
	proof bool
	// noFetch: a partial clone's missing object fails instead of being
	// fetched (implied by proof).
	noFetch bool
}

// dropped are variables that would redirect git away from Dir or override
// what the runner pins.
var dropped = []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_PREFIX", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_TERMINAL_PROMPT", "GIT_OPTIONAL_LOCKS", "LC_ALL"}

// environ is the base environment minus redirection, plus three pins: git
// never prompts (an agent cannot answer), speaks in the C locale (its
// messages are parsed), and takes no optional locks, so a read such as
// `git status` in a slot never holds index.lock against the git-slot process
// that owns the slot.
func (r Runner) environ() []string {
	base := r.Environ
	if base == nil {
		base = os.Environ()
	}
	out := make([]string, 0, len(base)+3)
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		keep := true
		for _, d := range dropped {
			if k == d {
				keep = false
				break
			}
		}
		if keep {
			out = append(out, kv)
		}
	}
	out = append(out, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0")
	if r.gitDir {
		// A module store keeps core.worktree, relative to itself, after its
		// checkout is deleted (`git rm` of the submodule); git would chdir
		// there and die. Reads of the store need no worktree, so pin both
		// to the store.
		out = append(out, "GIT_DIR=.", "GIT_WORK_TREE=.")
	}
	if r.proof {
		// Replace refs and grafts substitute local objects and ancestry for
		// what origin holds; a proof reads neither. exec keeps the last
		// value of a repeated key.
		out = append(out, "GIT_NO_REPLACE_OBJECTS=1", "GIT_GRAFT_FILE="+os.DevNull)
	}
	if r.proof || r.noFetch {
		// A partial clone would fetch (write) what it lacks.
		out = append(out, "GIT_NO_LAZY_FETCH=1")
	}
	return out
}

// NoFetch returns a Runner that reads git's ordinary view of objects
// (replace refs included) but fails on a partial clone's missing object
// instead of fetching it.
func (r Runner) NoFetch() Runner { r.noFetch = true; return r }

// Proof returns a Runner whose reads prove delivery: no replace refs, no
// grafts, and no lazy fetch of a partial clone's missing objects.
func (r Runner) Proof() Runner { r.proof = true; return r }

type withoutInterruptSignalsKey struct{}

// WithoutInterruptSignals marks ctx as belonging to a caller (such as the TUI)
// that owns SIGINT and SIGTERM handling and cancels ctx on shutdown. Runner
// still isolates git in its own process group, kills the group when ctx ends,
// and forwards SIGHUP/SIGQUIT, without re-raising SIGINT/SIGTERM to the
// process.
func WithoutInterruptSignals(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, withoutInterruptSignalsKey{}, true)
}

func withoutInterruptSignals(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(withoutInterruptSignalsKey{}).(bool)
	return v
}

const (
	maxStderr = 4 << 10
	// waitDelay bounds how long exec waits for inherited stdio pipes to close
	// after git exits or is killed (matching internal/hook/runner.go).
	waitDelay = 2 * time.Second
)

// Run checks c and runs it with stdin closed, returning stdout. A refused
// argv is a programming error (internal); a failing git is git_failed with
// the argv, exit status, and bounded stderr in details.
func (r Runner) Run(ctx context.Context, c Cmd) ([]byte, error) {
	out, _, err := r.exec(ctx, c)
	return out, err
}

// In returns a Runner for another worktree with the same environment.
func (r Runner) In(dir string) Runner { r.Dir = dir; r.gitDir = false; return r }

// InGitDir returns a Runner for a git dir with no usable worktree (a module
// store, read for its refs, objects, and config) with the same environment.
// git runs there whatever the store's core.worktree says.
func (r Runner) InGitDir(dir string) Runner { r.Dir = dir; r.gitDir = true; return r }

// exec is Run that also reports the exit status of a git that ran and
// failed (0 when it succeeded or never ran), so a query can read "absent"
// from its documented status instead of parsing stderr.
func (r Runner) exec(ctx context.Context, c Cmd) ([]byte, int, error) {
	if err := check(c); err != nil {
		return nil, 0, envelope.New(envelope.CodeInternal, "%v", err)
	}
	if r.Dir == "" {
		return nil, 0, envelope.New(envelope.CodeInternal, "git %s has no directory; a Runner always names one", c.sub)
	}
	program := r.program
	if program == "" {
		program = "git"
	}
	cmd := exec.CommandContext(ctx, program, c.Argv()...)
	cmd.Dir = r.Dir
	cmd.Env = r.environ()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = waitDelay
	configureProcessGroup(cmd)
	err := cmd.Start()
	var killedByCtx bool
	if err == nil {
		stop := watchGroup(ctx, cmd.Process.Pid)
		err = cmd.Wait()
		killedByCtx = stop(err)
	}
	if err == nil && !killedByCtx {
		return stdout.Bytes(), 0, nil
	}
	if err == nil {
		err = ctx.Err()
	}
	status, failure := r.failed(ctx, c, err, stderr.String())
	return nil, status, failure
}

// failed describes a git that ran and failed, or could not start, as the
// envelope error exec returns, with its exit status (0 when it never ran).
func (r Runner) failed(ctx context.Context, c Cmd, err error, stderr string) (int, error) {
	clean := sanitize.Strip(stderr)
	details := map[string]any{"argv": append([]string{"git"}, c.Argv()...), "dir": r.Dir, "stderr": bounded(clean)}
	if ctx.Err() != nil {
		return 0, envelope.New(envelope.CodeCancelled, "git %s stopped: %v", c.sub, ctx.Err()).WithDetails(details)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		details["exit_code"] = exit.ExitCode()
		code := envelope.CodeGitFailed
		if authRefused(clean) {
			code = envelope.CodeRemoteAuth
		}
		return exit.ExitCode(), envelope.New(code, "git %s failed: %s", c.sub, firstLine(clean)).WithDetails(details)
	}
	return 0, envelope.New(envelope.CodeGitFailed, "git %s could not run: %v", c.sub, err).WithDetails(details)
}

// authMarks are what git and its transports print (LC_ALL=C) when a remote
// refuses the credentials, as opposed to being unreachable.
var authMarks = []string{
	"Permission denied (publickey",
	"Authentication failed",
	"could not read Username",
	"could not read Password",
	"terminal prompts disabled",
	"The requested URL returned error: 401",
	"The requested URL returned error: 403",
	"Host key verification failed",
}

// authRefused reports a remote that refused authentication.
func authRefused(stderr string) bool {
	for _, m := range authMarks {
		if strings.Contains(stderr, m) {
			return true
		}
	}
	return false
}

func bounded(s string) string {
	if len(s) <= maxStderr {
		return s
	}
	return s[:maxStderr] + "…(truncated)"
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}

// CommonDir is the absolute git common dir, shared by every worktree of the
// repository: where git-slot keeps its locks.
func (r Runner) CommonDir(ctx context.Context) (string, error) {
	return r.path(ctx, "--git-common-dir")
}

// TopLevel is the absolute root of the worktree that contains Dir.
func (r Runner) TopLevel(ctx context.Context) (string, error) {
	return r.path(ctx, "--show-toplevel")
}

func (r Runner) path(ctx context.Context, which string) (string, error) {
	out, err := r.Run(ctx, newCmd("rev-parse", "--path-format=absolute", which))
	if err != nil {
		return "", err
	}
	return filepath.Clean(strings.TrimSpace(string(out))), nil
}

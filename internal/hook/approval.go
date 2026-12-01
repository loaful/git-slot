// Package hook owns git-slot's hooks: the digest that approves a project
// hook, the approvals file, and the runner that executes a phase's hooks.
// It is the one package besides gitx that starts processes (/bin/sh), and
// the architecture test names it as such.
//
// A command first calls Verify with every phase it can run. Verify reads
// and writes nothing beyond the approvals file it reads, so a command can
// refuse an unapproved project hook before its first write. The Runner it
// returns runs exactly the hooks it verified.
package hook

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/loaful/git-slot/internal/config"
	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/lock"
)

// RepoIdentity is the repository part of a project hook's digest: the git
// common dir with symlinks resolved. Every worktree of one repository (slot
// 0 and each slot) shares it, so one approval covers them all; a clone
// elsewhere, or the same repository moved, is a different repository and
// needs its own approvals. The origin URL is not used: adding or changing
// a remote would silently change every digest.
func RepoIdentity(commonDir string) (string, error) {
	p, err := filepath.EvalSymlinks(commonDir)
	if err != nil {
		return "", envelope.New(envelope.CodeInternal, "resolve the git common dir %s: %v", commonDir, err)
	}
	return p, nil
}

// digestDomain separates git-slot hook digests from any other SHA-256 use.
const digestDomain = "git-slot hook v1"

// Digest is sha256(repo || phase || name || command), each field preceded
// by its length as 8 big-endian bytes, so no two field lists encode alike
// (name "ab" + command "c" differs from name "a" + command "bc").
func Digest(repo string, h config.Hook) string {
	sum := sha256.New()
	for _, f := range []string{digestDomain, repo, string(h.Phase), h.Name, h.Command} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(f)))
		sum.Write(n[:])
		sum.Write([]byte(f))
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// Approval is one approved project hook as approvals.json records it. Only
// Digest decides; the other fields say what was approved, for a person
// reading the file.
type Approval struct {
	Digest     string `json:"digest"`
	Repo       string `json:"repo"`
	Phase      string `json:"phase"`
	Name       string `json:"name"`
	Command    string `json:"command"`
	ApprovedAt string `json:"approved_at"`
}

type approvalsFile struct {
	V         int        `json:"v"`
	Approvals []Approval `json:"approvals"`
}

// ApprovalsFile is where approvals live: <state-dir>/approvals.json, 0600.
func ApprovalsFile(stateDir string) string { return filepath.Join(stateDir, "approvals.json") }

// loadApprovals reads the approvals file; a missing one is empty and is
// not created.
func loadApprovals(stateDir string) (approvalsFile, error) {
	path := ApprovalsFile(stateDir)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return approvalsFile{V: 1}, nil
	}
	if err != nil {
		return approvalsFile{}, envelope.New(envelope.CodeInternal, "read %s: %v", path, err)
	}
	var f approvalsFile
	if err := json.Unmarshal(b, &f); err != nil || f.V != 1 {
		return approvalsFile{}, envelope.New(envelope.CodeInvalidConfig, "%s is not a git-slot approvals file (v 1): %v", path, err).
			WithHint("move it aside; every project hook then needs approving again").
			WithDetails(map[string]any{"file": path})
	}
	return f, nil
}

func (f approvalsFile) has(digest string) bool {
	for _, a := range f.Approvals {
		if a.Digest == digest {
			return true
		}
	}
	return false
}

// save writes the file atomically (a temp file in the state dir, then
// rename) with mode 0600.
func (f approvalsFile) save(stateDir string) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return envelope.New(envelope.CodeInternal, "create the state dir %s: %v", stateDir, err)
	}
	sort.Slice(f.Approvals, func(i, j int) bool { return f.Approvals[i].Digest < f.Approvals[j].Digest })
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return envelope.New(envelope.CodeInternal, "encode approvals: %v", err)
	}
	tmp, err := os.CreateTemp(stateDir, ".approvals-*.json")
	if err != nil {
		return envelope.New(envelope.CodeInternal, "write approvals: %v", err)
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(b, '\n'))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o600)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), ApprovalsFile(stateDir))
	}
	if err != nil {
		return envelope.New(envelope.CodeInternal, "write approvals: %v", err)
	}
	return nil
}

// Entry is one configured hook as `hook ls` shows it. User hooks need no
// approval and always read approved.
type Entry struct {
	Phase    config.Phase  `json:"phase"`
	Name     string        `json:"name"`
	Source   config.Origin `json:"source"`
	Command  string        `json:"command"`
	Digest   string        `json:"digest"`
	Approved bool          `json:"approved"`
}

// List describes every hook in cfg, in run order.
func List(stateDir, repo string, cfg config.Config) ([]Entry, error) {
	f, err := loadApprovals(stateDir)
	if err != nil {
		return nil, err
	}
	out := []Entry{}
	for _, h := range cfg.Hooks {
		d := Digest(repo, h)
		out = append(out, Entry{Phase: h.Phase, Name: h.Name, Source: h.Origin, Command: h.Command, Digest: d,
			Approved: h.Origin == config.User || f.has(d)})
	}
	return out, nil
}

// Approve records digest when it is the digest of one of cfg's project
// hooks; changed is false when it was already approved. Any other digest
// (a user hook's, a stale one, a typo) is not_found, and touches nothing:
// approval names exactly the command text configured now. The read-modify-
// write runs under a lock on the state dir itself (no lock file), so
// parallel approvals all land; readers need no lock, since save replaces
// the file by rename.
func Approve(stateDir, repo string, cfg config.Config, digest string, now time.Time) (entry Entry, changed bool, err error) {
	h, found := projectHook(repo, cfg, digest)
	if !found {
		return Entry{}, false, envelope.New(envelope.CodeNotFound, "no project hook of this repository has digest %s", digest).
			WithHint("digests change with the command text; list the current ones").
			WithNextAction("git-slot hook ls").
			WithDetails(map[string]any{"digest": digest})
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return Entry{}, false, envelope.New(envelope.CodeInternal, "create the state dir %s: %v", stateDir, err)
	}
	release, err := lock.Dir(context.Background(), stateDir, lock.DefaultWait)
	if err != nil {
		return Entry{}, false, err
	}
	defer func() {
		if rerr := release(); err == nil && rerr != nil {
			err = envelope.New(envelope.CodeInternal, "unlock %s: %v", stateDir, rerr)
		}
	}()
	f, err := loadApprovals(stateDir)
	if err != nil {
		return Entry{}, false, err
	}
	e := Entry{Phase: h.Phase, Name: h.Name, Source: h.Origin, Command: h.Command, Digest: digest, Approved: true}
	if f.has(digest) {
		return e, false, nil
	}
	f.Approvals = append(f.Approvals, Approval{Digest: digest, Repo: repo, Phase: string(h.Phase), Name: h.Name, Command: h.Command,
		ApprovedAt: now.UTC().Format(time.RFC3339)})
	return e, true, f.save(stateDir)
}

// projectHook is the project hook of cfg whose digest is digest.
func projectHook(repo string, cfg config.Config, digest string) (config.Hook, bool) {
	for _, h := range cfg.Hooks {
		if h.Origin == config.Project && Digest(repo, h) == digest {
			return h, true
		}
	}
	return config.Hook{}, false
}

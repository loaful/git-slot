package slot

import (
	"context"

	"github.com/est7/git-slot/internal/envelope"
	"github.com/est7/git-slot/internal/sanitize"
)

// StartPoint is where a new branch starts, a closed sum: Explicit or
// RemoteDefault. The remote is always origin; there is no base config.
type StartPoint interface {
	// Echo is the start_point every result that used one reports.
	Echo() StartEcho
	sealedStart()
}

// Explicit is --from <rev>.
type Explicit struct{ Rev, SHA string }

// RemoteDefault is origin's default branch. Fresh says origin answered
// now; otherwise it is the local refs/remotes/origin/HEAD, possibly stale.
type RemoteDefault struct {
	Branch, SHA string
	Fresh       bool
}

// StartEcho is the start_point object in results.
type StartEcho struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
	// Source is explicit (--from), remote (asked origin now), or local
	// (offline: the local origin/HEAD).
	Source string `json:"source"`
}

func (e Explicit) Echo() StartEcho { return StartEcho{Ref: e.Rev, SHA: e.SHA, Source: "explicit"} }
func (d RemoteDefault) Echo() StartEcho {
	src := "local"
	if d.Fresh {
		src = "remote"
	}
	return StartEcho{Ref: "refs/remotes/origin/" + d.Branch, SHA: d.SHA, Source: src}
}
func (Explicit) sealedStart()      {}
func (RemoteDefault) sealedStart() {}

// WarnStaleBase marks a start point read offline from the local
// origin/HEAD.
const WarnStaleBase = "stale_base_source"

// resolveStart resolves --from, else origin's default branch: asked of
// origin with ls-remote and fetched (fetch false: only asked, for a dry
// run), else the local origin/HEAD with a stale_base_source warning, else
// base_unset.
func (r *Repo) resolveStart(ctx context.Context, from string, fetch bool) (StartPoint, []string, error) {
	if from != "" {
		sha, found, err := r.git.Commit(ctx, from)
		if err != nil {
			return nil, nil, err
		}
		if !found {
			return nil, nil, envelope.New(envelope.CodeNotFound, "--from %s names no commit", from).
				WithDetails(map[string]any{"from": from})
		}
		return Explicit{Rev: from, SHA: sha}, nil, nil
	}
	branch, sha, remoteErr := r.git.RemoteHead(ctx)
	if remoteErr == nil && fetch {
		remoteErr = r.fetched(ctx, branch, sha)
	}
	if remoteErr == nil {
		return RemoteDefault{Branch: branch, SHA: sha, Fresh: true}, nil, nil
	}
	if ctx.Err() != nil {
		return nil, nil, remoteErr
	}
	branch, sha, found, err := r.git.LocalRemoteHead(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		return nil, nil, envelope.New(envelope.CodeBaseUnset, "no start point: origin did not answer and refs/remotes/origin/HEAD is not set").
			WithHint("pass --from <rev>, or record origin's default branch locally").
			WithNextAction(sanitize.Command("git", "-C", r.Main, "remote", "set-head", "origin", "--auto")).
			WithDetails(map[string]any{"origin_error": envelope.As(remoteErr).Message})
	}
	return RemoteDefault{Branch: branch, SHA: sha}, []string{WarnStaleBase}, nil
}

// fetched fetches origin's branch and checks that sha arrived.
func (r *Repo) fetched(ctx context.Context, branch, sha string) error {
	if err := r.git.FetchBranch(ctx, branch); err != nil {
		return err
	}
	if _, found, err := r.git.Commit(ctx, sha); err != nil || found {
		return err
	}
	return envelope.New(envelope.CodeGitFailed, "fetched origin %s but %s is not in the repository", branch, sha)
}

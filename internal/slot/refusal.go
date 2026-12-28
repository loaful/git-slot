package slot

import (
	"fmt"
	"slices"
	"strings"
)

// A refusal says in one line what stands in the way of the whole slot; the
// members it is about are listed in its details.

// namesShown bounds the members a refusal's line names.
const namesShown = 3

// problemText says what a problem code means for the members that have it.
var problemText = map[ProblemCode]string{
	ProblemMissing:              "its directory is gone",
	ProblemUnregistered:         "git does not know it as a worktree",
	ProblemUnlocked:             "it is detached without git-slot's lock",
	ProblemForeignLock:          "its worktree lock is not git-slot's",
	ProblemDirty:                "uncommitted or untracked changes",
	ProblemStrandedCommits:      "commits no branch, tag, or remote ref reaches",
	ProblemOperationInProgress:  "an operation in progress",
	ProblemUpstreamDefault:      "a branch that tracks origin's default branch",
	ProblemOrphanDir:            "the directory of a submodule no longer declared",
	ProblemSubmoduleMissing:     "no directory",
	ProblemHalfCheckout:         "never checked out",
	ProblemSubmoduleDetached:    "detached",
	ProblemSubmoduleOtherBranch: "on another branch than the slot's",
	ProblemGitlinkNotInBranch:   "a branch without the commit the parent records",
	ProblemGitDirMissing:        "a git dir that is gone",
	ProblemNotAtGitlink:         "not detached at the commit the parent records",
	ProblemInterruptedClone:     "an unfinished clone",
	ProblemUnbornHead:           "no commit checked out",
}

// inTheWay is ps in one line: each kind of problem once, with the members
// that have it.
func inTheWay(ps []Problem) string {
	var order []string
	members := map[string][]string{}
	for _, p := range ps {
		what := problemText[p.Code]
		if (p.Code == ProblemSubmoduleDetached || p.Code == ProblemSubmoduleOtherBranch) && p.release == "" {
			what = "at another commit than the parent records"
		}
		if members[what] == nil {
			order = append(order, what)
		}
		members[what] = append(members[what], p.Member)
	}
	var out []string
	for _, what := range order {
		if ms := members[what]; len(ms) == 1 && ms[0] == "." {
			out = append(out, what)
		} else {
			out = append(out, what+" ("+names(ms)+")")
		}
	}
	return strings.Join(out, "; ")
}

// sharedFix is the next_action all of ps have in common, "" when they
// differ: then each problem in the details names its own.
func sharedFix(ps []Problem) string {
	for _, p := range ps {
		if p.NextAction != ps[0].NextAction {
			return ""
		}
	}
	return ps[0].NextAction
}

// names lists members, at most namesShown of them, each once.
func names(members []string) string {
	var list []string
	for _, m := range members {
		if m == "." {
			m = "the parent"
		}
		if !slices.Contains(list, m) {
			list = append(list, m)
		}
	}
	if more := len(list) - namesShown; more > 0 {
		return strings.Join(list[:namesShown], ", ") + fmt.Sprintf(" and %d more", more)
	}
	return strings.Join(list, ", ")
}

// memberNames is names over the "member" of refusal details.
func memberNames(details []map[string]any) string {
	var list []string
	for _, d := range details {
		list = append(list, d["member"].(string))
	}
	return names(list)
}

// ownChanges leaves out the members whose only changes are submodules that
// dirty lists themselves: git shows a changed submodule in its container
// too.
func ownChanges(dirty []map[string]any) []map[string]any {
	listed := map[string]bool{}
	for _, d := range dirty {
		listed[d["member"].(string)] = true
	}
	var out []map[string]any
	for _, d := range dirty {
		if slices.ContainsFunc(d["paths"].([]string), func(p string) bool { return !listed[p] }) {
			out = append(out, d)
		}
	}
	return out
}

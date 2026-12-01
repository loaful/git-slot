package cli

import (
	"strings"

	"github.com/loaful/git-slot/internal/registry"
	"github.com/loaful/git-slot/internal/sanitize"
)

// ShellInit is `git-slot shell-init`'s data.
type ShellInit struct {
	Shell  string `json:"shell"`
	Script string `json:"script"`
}

func shellInitVerb() *registry.Verb {
	return &registry.Verb{
		Path: []string{"shell-init"}, Summary: "print the `slot` shell function: run git-slot, then cd where it points",
		Output: registry.OutputText,
		Args:   []registry.Arg{{Name: "shell", Kind: sanitize.Name, Required: true, Help: "bash, zsh, or fish"}},
		Guardrails: []string{
			"prints the function and nothing else; it never edits a shell rc file",
			"`slot cd <target>` runs `git-slot path <target>` and cds there",
			"any other `slot ...` runs `git-slot ...` with GIT_SLOT_CD_FILE set for that one command, then cds where the command left it (assign, the tui) and returns git-slot's exit code",
		},
		Examples: []string{`eval "$(git-slot shell-init zsh)"`, `git-slot shell-init fish | source`},
		Run:      runShellInit, Text: func(d any) string { return d.(ShellInit).Script },
	}
}

func runShellInit(_ *registry.Env, in registry.Input) (registry.Result, error) {
	shell := in.Arg("shell")
	var script string
	switch shell {
	case "bash", "zsh":
		script = strings.ReplaceAll(posixInit, "{shell}", shell)
	case "fish":
		script = fishInit
	default:
		return registry.Result{}, registry.Usage([]string{"shell-init"}, "unknown shell %q; shells: bash, zsh, fish", shell)
	}
	return registry.Result{Data: ShellInit{Shell: shell, Script: script}}, nil
}

// posixInit serves bash and zsh. GIT_SLOT_CD_FILE is set on the git-slot
// command alone, so it never leaks into the shell or other programs; every
// expansion has a default, so it runs under set -u; a failing git-slot is
// caught with ||, so under set -e the temp file is still removed and the
// exit code returned; mktemp, cat, and rm run as commands, never as shell
// functions of the same name.
const posixInit = `# git-slot shell integration for {shell}. Add to your rc file:
#   eval "$(git-slot shell-init {shell})"
slot() {
  if [ "${1-}" = cd ]; then
    if [ "$#" -ne 2 ]; then
      printf 'usage: slot cd <slot|branch|0>\n' >&2
      return 2
    fi
    local __gs_dir
    __gs_dir=$(command git-slot --pretty path -- "$2") || return
    builtin cd -- "$__gs_dir"
    return
  fi
  local __gs_tmp __gs_file __gs_rc __gs_dir
  __gs_tmp=${TMPDIR:-/tmp}
  __gs_tmp=${__gs_tmp%/}
  __gs_file=$(command mktemp "${__gs_tmp:-/tmp}/git-slot-cd.XXXXXX") || return
  __gs_rc=0
  GIT_SLOT_CD_FILE=$__gs_file command git-slot "$@" || __gs_rc=$?
  __gs_dir=$(command cat -- "$__gs_file") || __gs_dir=
  command rm -f -- "$__gs_file"
  if [ -n "$__gs_dir" ] && [ -d "$__gs_dir" ]; then
    builtin cd -- "$__gs_dir" || return
  fi
  return "$__gs_rc"
}
`

const fishInit = `# git-slot shell integration for fish. Add to ~/.config/fish/config.fish:
#   git-slot shell-init fish | source
function slot --description 'run git-slot, then cd where it points'
    if test (count $argv) -ge 1; and test "$argv[1]" = cd
        if test (count $argv) -ne 2
            printf 'usage: slot cd <slot|branch|0>\n' >&2
            return 2
        end
        set -l dir (command git-slot --pretty path -- $argv[2])
        or return
        cd $dir
        return
    end
    set -l tmp /tmp
    if set -q TMPDIR; and test -n "$TMPDIR"
        set tmp (string trim --right --chars=/ -- $TMPDIR)
    end
    set -l file (command mktemp $tmp/git-slot-cd.XXXXXX)
    or return
    GIT_SLOT_CD_FILE=$file command git-slot $argv
    set -l rc $status
    set -l dir (command cat -- $file)
    command rm -f -- $file
    if test -n "$dir"; and test -d "$dir"
        cd $dir
        or return
    end
    return $rc
end
`

---
name: git-slot
description: Drive the git-slot CLI, which keeps a pool of warm git worktrees (slots) next to a repository and hands one to each branch. Use when a task needs its own worktree for a branch, needs to release one, or asks what git-slot can do. Skip plain git work inside the current checkout.
---

# git-slot

`git-slot` keeps reusable worktrees in `<repo>.slots/slot-NN` beside a repository. Gitignored build caches stay warm because a slot is reused, not recreated. The version of this file is locked to the binary: `git-slot skill show` prints the copy that matches it.

## Slots and their states

- Slot 0 is the repository's main worktree: `git-slot path 0` finds it, and nothing assigns or removes it. Slots 1..N live in `<repo>.slots/slot-NN` beside it.
- `git-slot ls` derives each slot's state on every call, from git and the slot locks; nothing is cached: `busy` (another git-slot is working in it), `free` (detached, clean, ready to hand out), `attached` (holds a branch, or the user detached HEAD inside it: `detached_by_user`), or `broken` (each `problems[]` entry has a `code` and the `next_action` that fixes it).
- `git-slot assign <branch>` is the way to get a worktree for a branch. It is idempotent: it returns the slot already holding the branch with `changed: false`. The slot takes the local branch when it exists, else a new local branch at `origin/<branch>` when only origin has it, else a new one at `--from <rev>` or origin's default branch; a new branch never tracks an upstream. `data.start_point` says which (`source`: `branch`, `origin_branch`, `explicit`, `remote`, or `local` with the warning `stale_base_source` when origin was unreachable; a refused login is `remote_auth`, exit 3).
- Submodules: the ones slot 0's config activates are cloned into the slot (a hardlink copy of slot 0's, else from origin) and each is put on the same branch, never tracking an upstream: created at the commit the parent records, kept when the branch already contains it, fast-forwarded when behind. `data.submodules[]` lists each with `state`, `action`, and `materialize`; `--dry-run` returns the same list as a plan. A submodule branch that diverged from the recorded commit stops assign with `anchor_conflict` (exit 5) and nothing changed; a submodule with changes stops it with `dirty`. A submodule that could not be cloned leaves the slot attached and exits 7 `submodules_incomplete` with `data.submodules_uninitialized`; run assign again to retry.
- Every slot is locked with git's own worktree lock, so `git worktree remove` and other tools refuse to delete it. Use `git-slot remove <slot> --confirm <slot>`, which deletes only a `free` slot (submodules included, unless their stores hold local branches).
- `git-slot park <slot|branch>` releases a slot when its work is done: every member (the parent and each submodule) is detached at origin's freshly fetched default tip (a submodule at the commit that tip records), each member's branch is deleted, and the slot is `free` again. By default it delivers: it refuses the whole slot, changing nothing, unless every member is clean and each commit is on an origin ref, inside the commit the member is released at, or squash-merged there (`data.members[].delivered`: `reachable` or `squash`); otherwise `dirty` or `unpushed_commits` (exit 5) names each member and its commits. To throw the work away, `park <slot|branch> --discard --confirm <slot>` (the slot number, even when you named the branch) drops changes and unpushed commits; ignored files such as build caches stay. Without `--confirm` it exits 2 and `error.details.paths` lists what it would discard; `--dry-run` shows the plan. A submodule origin's default branch no longer has keeps its directory and shows in `ls` as an `orphan_dir` problem on a still-`free` slot.
- Exit 5 means the pool refused: `pool_full` (max_slots reached), `slot_not_free`, `branch_checked_out`, `main_worktree`, `base_unset` (pass `--from`), `start_point_conflict`, `anchor_conflict`, `dirty`, or `unpushed_commits`.

## Calling it

- Off a terminal, or with `--json`, every command prints exactly one JSON envelope on stdout and nothing on stderr: `{"ok": true, "v": 1, "data": ..., "meta": ..., "warnings": []}`. A failure is `{"ok": false, "v": 1, "error": {"code", "message", "retryable", "hint", "next_action", "details"}, "changed": false, "exit": N, ...}`. Branch on `error.code` and the exit status, never on `message`. The one exception is a command whose schema says `"output": "text"` (output meant for `eval`): it prints raw text, and on failure leaves stdout empty and writes the diagnostic to stderr, unless you pass `--json`.
- `error.next_action` is the exact command that moves you forward; run it as given.
- `git-slot schema` describes every command, flag, and input kind as JSON, and works with no repository, config, HOME, or network. `git-slot schema errors` is the exit-code table.
- Destructive commands need `--confirm <target>` naming what they act on. `-y`/`--yes` is accepted everywhere and confirms nothing.
- A `resource_locked` error (exit 5) is retryable: wait `details.retry_after_ms`, or pass a longer `--wait`.
- Values are validated before any I/O. A malformed branch, slot, rev, or digest fails with exit 2 and `invalid_input`; fix the value rather than retrying.
- `git-slot tui` (and a bare `git-slot` at a terminal) is for people; it refuses an agent with `tty_required` (exit 2). Use `ls`, `assign`, `park`, `remove`, and `path` instead, which are what the interface itself runs. People get `cd` into slots from the `slot` shell function that `git-slot shell-init <bash|zsh|fish>` prints; to cd yourself, use `git-slot path <target> --pretty`.

## Commands

<!-- BEGIN GENERATED: commands -->
- `git-slot assign <branch> [--from <rev>] [--slot <slot>] [--dry-run] [--wait <duration>] [--timeout <duration>] [--no-cd]` — give a branch a slot: the slot already holding it, else the lowest free slot, else a new one (mutating, --dry-run)
  - `<branch>` (branch): the local branch; created --no-track from the start point when it does not exist
  - `--from`: start a new branch here instead of origin's default branch
  - `--slot`: use this free slot instead of the lowest one
  - `--dry-run`: report the slot, start point, and per-submodule plan (materialize and anchor actions) the run would apply; change nothing
  - `--wait`: how long to wait for another git-slot to release a lock before resource_locked
  - `--timeout`: give up when the whole command (network included) takes longer
  - `--no-cd`: do not hand the slot's path to the `slot` shell function (GIT_SLOT_CD_FILE)
- `git-slot park <target> [--discard] [--confirm <slot>] [--dry-run] [--wait <duration>] [--timeout <duration>]` — release a slot back to free: deliver its work (the default) or abandon it with --discard (mutating, --dry-run, needs --confirm)
  - `<target>` (target): a slot (3, slot-03) or the branch a slot holds
  - `--discard`: abandon: drop the slot's changes and unpushed commits (ignored files stay); needs --confirm
  - `--confirm`: with --discard, repeat the slot the target resolves to (3, slot-03); -y/--yes does not
  - `--dry-run`: report the plan (members, release targets, delivery, paths an abandon discards) or the refusal; change nothing and fetch nothing
  - `--wait`: how long to wait for another git-slot to release a lock before resource_locked
  - `--timeout`: give up when the whole command (network included) takes longer
- `git-slot ls [--changes] [--fields <fields>] [--limit <n>]` — list the pool's slots with their derived state, branch, head, path, and problems (read-only)
  - `--changes`: add each slot's changed paths (at most 20, with count and truncated)
  - `--fields`: keep only these item fields: branch,changes,detached_by_user,head,id,op,path,problems,slot,state
  - `--limit`: list at most this many slots; total and truncated say how many exist
- `git-slot path <target>` — print the directory of a slot, of the slot holding a branch, or of slot 0 (the main worktree) (read-only)
  - `<target>` (target): 0, a slot (3, slot-03), or a branch name
- `git-slot remove <slot> [--confirm <slot>] [--dry-run]` — delete a free slot's worktree; slot 0 and slots that are not free are refused (mutating, --dry-run, needs --confirm)
  - `<slot>` (slot): the slot to delete (3, 03, or slot-03)
  - `--confirm`: repeat the slot to confirm; -y/--yes does not
  - `--dry-run`: check that the slot could be removed; change nothing
- `git-slot version` — print the build version (read-only)
- `git-slot schema [target]` — describe every command, flag, input kind, and exit code as JSON (read-only)
  - `<target>` (name): a command id such as skill.install, a group name, or errors
- `git-slot skill show` — print the embedded SKILL.md (read-only)
- `git-slot skill install [--dry-run]` — write SKILL.md to ~/.agents/skills/git-slot and, when ~/.claude/skills exists, ~/.claude/skills/git-slot (mutating, --dry-run)
  - `--dry-run`: list the targets and whether each would change; write nothing
- `git-slot tui` — browse the pool on the terminal; cd into, assign, park, or remove a slot (mutating)
- `git-slot shell-init <shell>` — print the `slot` shell function: run git-slot, then cd where it points (read-only)
  - `<shell>` (name): bash, zsh, or fish
<!-- END GENERATED: commands -->

## Global flags

<!-- BEGIN GENERATED: global-flags -->
- `-C <path>`: run as if git-slot started in this directory (like git -C)
- `--json`: print one JSON envelope on stdout even at a terminal
- `--pretty`: print human text: data on stdout, diagnostics on stderr, even off a terminal
- `--no-input`: never prompt or open the terminal UI; fail with exit 2 instead
- `-h`, `--help`: show help for the command
- `-y`, `--yes`: accepted and ignored; it never confirms a destructive action (use --confirm)
<!-- END GENERATED: global-flags -->

## Exit codes

<!-- BEGIN GENERATED: exit-codes -->
| exit | class | meaning |
|---|---|---|
| 0 | ok | success, a preview (--dry-run), or an idempotent no-op (changed: false) |
| 1 | runtime | runtime failure, or a rollback that did not complete |
| 2 | usage | bad arguments, a hostile or malformed id, or a destructive verb without --confirm |
| 3 | auth | the remote refused authentication |
| 4 | not_found | the target does not exist |
| 5 | conflict | a conflict or failed precondition (dirty, locked, pool full, ...) |
| 6 | hook_unapproved | a project hook has not been approved |
| 7 | incomplete | the target state was reached but an attachment (hook, submodule) did not complete |

| code | exit | retryable | meaning |
|---|---|---|---|
| `cancelled` | 1 | true | a deadline or cancellation stopped a git command before it finished; retry, or allow more time |
| `git_failed` | 1 | false | a git command failed; details.argv and details.stderr say which and why |
| `internal` | 1 | false | unexpected failure inside git-slot; details or a crash dump say where |
| `rollback_incomplete` | 1 | false | an operation failed and undoing its partial change failed too; details.recover lists the commands that finish the repair |
| `confirmation_mismatch` | 2 | false | --confirm named a different target than the command acts on |
| `confirmation_required` | 2 | false | a destructive verb ran without its --confirm <target>; -y/--yes never counts |
| `invalid_config` | 2 | false | a config file is not valid TOML or a value has the wrong type or range |
| `invalid_input` | 2 | false | a value failed its input kind (branch, slot, rev, path, digest, name); details.kind and details.reason say why |
| `tty_required` | 2 | false | an interactive command (tui, or a bare git-slot) needs a terminal, and refuses --json and --no-input; agents use the non-interactive verbs |
| `unknown_config_key` | 2 | false | a config file has a top-level key git-slot does not accept; only max_slots and the 8 hook tables exist |
| `usage` | 2 | false | unknown command or flag, a missing argument, or a malformed value; next_action is the help page |
| `remote_auth` | 3 | false | origin refused authentication; fix the credentials (details.stderr says what git saw) and retry |
| `not_found` | 4 | false | the named slot, branch, directory, or file does not exist |
| `anchor_conflict` | 5 | false | a submodule's branch and the commit the parent records for it have diverged (details.member); nothing was changed |
| `base_unset` | 5 | false | no start point for a new branch: origin did not answer and origin/HEAD is not set locally; pass --from <rev> |
| `branch_checked_out` | 5 | false | the branch is checked out in another worktree (details.path): slot 0, a worktree outside the pool, or a slot other than --slot |
| `dirty` | 5 | false | a member (the parent or a submodule, details.member) has uncommitted changes or an operation in progress; nothing was changed |
| `main_worktree` | 5 | false | slot 0 is the main worktree: it is never assigned or removed |
| `pool_full` | 5 | false | every slot is taken and max_slots is reached; park or remove a slot, or raise max_slots |
| `precondition_failed` | 5 | false | the environment does not allow the operation (for example HOME is unset, or the directory is not in a git repository) |
| `resource_locked` | 5 | true | another git-slot process holds the lock; retry after details.retry_after_ms |
| `slot_not_free` | 5 | false | the slot is busy, attached to a branch, or broken; details.state and details.problems say which |
| `start_point_conflict` | 5 | false | --from names a different commit than the branch the slot takes (the local branch, else origin/<branch>); drop --from to reuse it |
| `unpushed_commits` | 5 | false | park would drop commits that reached no origin (details.members names each member and its commits); nothing was changed. Push them, or abandon them with --discard --confirm <slot> |
| `submodules_incomplete` | 7 | false | the slot holds the branch but some active submodules could not be cloned; data.submodules_uninitialized lists them, and rerunning assign retries |
<!-- END GENERATED: exit-codes -->

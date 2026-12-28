---
name: git-slot
description: Drive the git-slot CLI, which keeps a pool of warm git worktrees (slots) next to a repository and hands one to each branch. Use when a task needs its own worktree for a branch, needs to release one, or asks what git-slot can do. Skip plain git work inside the current checkout.
---

# git-slot

`git-slot` keeps reusable worktrees in `<repo>.slots/slot-NN` beside a repository. Gitignored build caches stay warm because a slot is reused, not recreated. The version of this file is locked to the binary: `git-slot skill show` prints the copy that matches it.

## Slots and their states

- Slot 0 is the repository's main worktree: `git-slot path 0` finds it, and nothing assigns or removes it. Slots 1..N live in `<repo>.slots/slot-NN` beside it.
- `git-slot ls` derives each slot's state on every call, from git and the slot locks; nothing is cached: `busy` (another git-slot is working in it), `free` (detached, clean, ready to hand out), `attached` (holds a branch, or the user detached HEAD inside it: `detached_by_user`), or `broken` (each `problems[]` entry has a `code` and the `next_action` that fixes it).
- `git-slot assign <branch>` is the way to get a worktree for a branch. It is idempotent: it returns the slot already holding the branch with `changed: false`. The slot takes the local branch when it exists, else a new local branch at `origin/<branch>` when only origin has it (asked of origin on every assign), else a new one at `--from <rev>` or origin's default branch; a new branch never tracks an upstream. `data.start_point` says which (`source`: `branch`, `origin_branch`, `explicit`, `remote`, or `local` with the warning `stale_base_source` when origin was unreachable; a refused login is `remote_auth`, exit 3).
- Submodules: the ones slot 0's config activates are cloned into the slot (a hardlink copy of slot 0's, else from origin) and each is put on the same branch, never tracking an upstream: the submodule's own local branch, else its `origin/<branch>`, else created at the commit the parent records (with `--new-branch` a submodule's origin is not asked, so the branch is created at the recorded commit unless the submodule already has a local branch of that name); kept when the branch already contains it, fast-forwarded when behind. A clean submodule left on another branch is moved to the slot's branch; one detached away from the recorded commit is refused (`precondition_failed`). `data.submodules[]` lists each with `state`, `action`, and `materialize`; `--dry-run` returns the same list as a plan. A submodule branch that diverged from the recorded commit (or a checked-out one that lacks it; `ls` shows `gitlink_not_in_branch`) stops assign with `anchor_conflict` (exit 5) and nothing changed; a submodule with changes stops it with `dirty`. A submodule you cannot reach (no copy in this slot or slot 0, and origin refuses or does not answer the clone) is skipped: assign exits 0, lists it in `data.submodules_uninitialized` with `state: uninitialized` and `skipped: true`, and prints nothing about it; `ls` and `park` ignore it. Any other failed clone or heal leaves the slot attached and exits 7 `submodules_incomplete`; run assign again to retry either. The parent's recorded commit (the gitlink) is the baseline: text output stays silent about a submodule at its gitlink and clean, and names one whose HEAD moved away from it or that has changes; `ls` lists those in `submodules[]` (`moved`, `dirty`, `head`, `gitlink`). A submodule clone that a cancelled or timed-out assign stopped before its fetch ended shows in `ls` as `interrupted_clone`: a free slot stays `free` and the next assign that takes it finishes the clone; in an attached slot, `git-slot assign <branch>` finishes it. Any other submodule whose HEAD names no commit (an orphan branch, or a store that keeps refs or staged files) is `unborn_head` (broken): git-slot never moves it; assign of the slot's branch refuses with `precondition_failed`, and park and remove refuse the broken slot (`slot_not_free`).
- Leases: when `assign` attaches a free or new slot it mints a `lease` for that occupancy and returns it in `data.lease` with `data.attached: true`; a rerun for the same occupancy returns the same lease, a branch switch or a hand-made detach inside the slot keeps it, and release ends it (a reassignment, or a remove and recreate, mints another). Keep the lease from the assign you made, and release with `git-slot park <slot> --lease <lease>`: a slot that was released, reassigned, recreated, or is free since returns `lease_mismatch` (exit 5) and nothing changes, so a successor that got the same slot, path, and even branch name is never parked. Do not take a lease from `ls`; a slot id or a branch name proves nothing about who holds the slot. `assign <branch> --new-branch` creates only a branch that exists nowhere (locally, at origin, or checked out anywhere), else `branch_exists` (exit 5). Every assign or park error after the slot changed still returns `data`: `attached` (assign) and `released` (park) say whether the mark was committed. `git-slot version --json` lists `capabilities`; check those, not the version.
- Every slot is locked with git's own worktree lock, so `git worktree remove` and other tools refuse to delete it. Use `git-slot remove <slot> --confirm <slot>`, which deletes only a `free` slot, its submodules, and its orphan dirs; it refuses, changing nothing, when any submodule checkout (active or not) or orphan dir holds changes, staged blobs, or an operation, or a submodule store holds a local branch or a HEAD, tag, or other ref at a commit neither a remote-tracking ref nor slot 0 reaches (a tag origin or slot 0 has as the same object is fine) (`dirty` or `precondition_failed`, exit 5, `details.member` names it), and when the slot directory is a symlink or not its own worktree.
- `git-slot park <slot|branch>` releases a slot when its work is done: every member (the parent and each submodule) is detached at origin's freshly fetched default tip (a submodule at the commit that tip records), each member's branch is deleted, and the slot is `free` again. By default it delivers: it refuses the whole slot, changing nothing, unless every member is clean and each commit is on an origin ref, inside the commit the member is released at, or squash-merged there byte for byte (one merge base, a non-empty net change, and the identical file at every path it changed: whitespace counts, an empty or reverted branch never counts, and local replace refs or a partial clone's missing objects are never used), and a submodule's release commit must be on its own origin (a branch or a tag) even when its tip is (`data.members[].delivered`: `reachable` or `squash`); otherwise `dirty` or `unpushed_commits` (exit 5) names each member and its commits. To throw the work away, `park <slot|branch> --discard --confirm <slot>` (the slot number, even when you named the branch) drops changes and unpushed commits; ignored files such as build caches stay (a file a restored `.gitignore` stops ignoring is kept and named in a warning). You may change the slot's branch with plain git and park it without another `assign`: a submodule left on another branch, or detached, is judged like any other while it is at the commit the parent records; at another commit it stops park (`slot_not_free`, with `--lease` `slot_broken`), and so do commits no origin has on a branch it left (`unpushed_commits`). `--discard` also releases a slot that is `broken` by `gitlink_not_in_branch` (say, a submodule commit amended after the parent recorded it). A refusal's `error.message` is one line for the whole slot; `error.details` lists each member once. Without `--confirm` it exits 2 and `error.details.paths` lists what it would discard; `--dry-run` shows the plan. A submodule origin's default branch no longer has keeps its directory and shows in `ls` as an `orphan_dir` problem on a still-`free` slot.
- No origin: in a repository with no `origin` remote, `park` releases onto the branch slot 0 has checked out (`start_point.source: slot0`) and keeps every branch ref; only that branch's tip counts as delivery (merged, or the exact rule), never a leftover tracking ref, so merge the work into that branch in slot 0 first. A detached or unborn slot 0 is `base_unset`, and a slot 0 branch that moves back while park runs leaves the slot attached with `plan_changed`. An origin that is configured but does not answer is not this case.
- Exit 5 means the pool refused: `pool_full` (max_slots reached), `slot_not_free`, `branch_checked_out`, `main_worktree`, `base_unset` (pass `--from`), `start_point_conflict`, `anchor_conflict`, `dirty`, `unpushed_commits`, `lease_mismatch` (the occupancy is over), `slot_broken` (broken under your lease), or `branch_exists` (`--new-branch`).

## Hooks

- Hooks are shell commands run around four events: `pre-create`/`post-create` (assign makes a new slot), `pre-assign`/`post-assign`, `pre-park`/`post-park`, `pre-remove`/`post-remove`. User hooks (`<state-dir>/config.toml`) run before project hooks (`<repo>/.config/git-slot.toml`).
- A project hook runs only once approved. Before it writes anything, a command checks every project hook of every phase it could run; one unapproved is `hook_unapproved` (exit 6, nothing changed) with `details.unapproved[]` (phase, name, command, digest). Read the command with `git-slot hook ls`, then `git-slot hook approve --confirm <digest>`; `-y` never approves. Editing a command changes its digest, so it needs approving again.
- `pre-*` hooks get the plan as JSON on stdin (what `--dry-run` reports, without `changed`); a non-zero exit is `hook_rejected` (exit 5, nothing changed). If anything in the plan changed between the hooks and the lock (the slot, or a commit origin decides, such as its default branch moving), the command stops with `plan_changed` (exit 5, retryable): run it again.
- `post-*` hooks get the result. A failure after the command succeeded is `hook_failed` (exit 7, the result is in `data`); a failing `post-create` inside assign leaves the new slot `free` and exits 5, with `next_action: git-slot hook run post-create <slot>`.
- Hook output never reaches your stdout or stderr: it goes to the file in `meta.log_path`. `--no-hooks` (assign, park, remove) runs none and skips approval; `--dry-run` runs none. `git-slot hook run <phase> <slot>` runs one phase against a slot to test it.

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
- `git-slot assign <branch> [--from <rev>] [--slot <slot>] [--new-branch] [--dry-run] [--wait <duration>] [--timeout <duration>] [--no-cd] [--no-hooks]` — give a branch a slot: the slot already holding it, else the lowest free slot, else a new one (mutating, --dry-run)
  - `<branch>` (branch): the local branch; created --no-track from the start point when it does not exist
  - `--from`: start a new branch here instead of origin's default branch
  - `--slot`: use this free slot instead of the lowest one
  - `--new-branch`: only create a new branch: refuse branch_exists when a local branch, origin's namesake, or a worktree holding it exists; submodule origins are not asked for it, so each submodule's branch starts at the commit its parent records unless the submodule already has a local branch of that name
  - `--dry-run`: report the slot, start point, and per-submodule plan (materialize and anchor actions) the run would apply; change nothing
  - `--wait`: how long to wait for another git-slot to release a lock before resource_locked
  - `--timeout`: give up when the whole command (network included) takes longer
  - `--no-cd`: do not hand the slot's path to the `slot` shell function (GIT_SLOT_CD_FILE)
  - `--no-hooks`: run no hook (user or project) and skip their approval check
- `git-slot park <target> [--discard] [--confirm <slot>] [--lease <lease>] [--dry-run] [--wait <duration>] [--timeout <duration>] [--no-hooks]` — release a slot back to free: deliver its work (the default) or abandon it with --discard (mutating, --dry-run, needs --confirm)
  - `<target>` (target): a slot (3, slot-03) or the branch a slot holds
  - `--discard`: abandon: drop the slot's changes and unpushed commits (ignored files stay); needs --confirm
  - `--confirm`: with --discard, repeat the slot the target resolves to (3, slot-03); -y/--yes does not
  - `--lease`: park only the occupancy assign returned this lease for; another occupancy, or a free slot, is lease_mismatch
  - `--dry-run`: report the plan (members, release targets, delivery, paths an abandon discards) or the refusal; change nothing and fetch nothing
  - `--wait`: how long to wait for another git-slot to release a lock before resource_locked
  - `--timeout`: give up when the whole command (network included) takes longer
  - `--no-hooks`: run no hook (user or project) and skip their approval check
- `git-slot ls [--changes] [--fields <fields>] [--limit <n>]` — list the pool's slots with their derived state, branch, head, path, and problems (read-only)
  - `--changes`: add each slot's changed paths (at most 20, with count and truncated)
  - `--fields`: keep only these item fields: branch,changes,detached_by_user,head,id,lease,op,path,problems,slot,state,submodules
  - `--limit`: list at most this many slots; total and truncated say how many exist
- `git-slot path <target>` — print the directory of a slot, of the slot holding a branch, or of slot 0 (the main worktree) (read-only)
  - `<target>` (target): 0, a slot (3, slot-03), or a branch name
- `git-slot remove <slot> [--confirm <slot>] [--dry-run] [--no-hooks]` — delete a free slot's worktree; slot 0 and slots that are not free are refused (mutating, --dry-run, needs --confirm)
  - `<slot>` (slot): the slot to delete (3, 03, or slot-03)
  - `--confirm`: repeat the slot to confirm; -y/--yes does not
  - `--dry-run`: check that the slot could be removed; change nothing
  - `--no-hooks`: run no hook (user or project) and skip their approval check
- `git-slot version` — print the build version (read-only)
- `git-slot schema [target]` — describe every command, flag, input kind, and exit code as JSON (read-only)
  - `<target>` (name): a command id such as skill.install, a group name, or errors
- `git-slot skill show` — print the embedded SKILL.md (read-only)
- `git-slot skill install [--dir <path>] [--dry-run]` — write SKILL.md to <dir>/git-slot, skills-switch's catalog when it exists, or ~/.agents/skills/git-slot (and ~/.claude/skills/git-slot when that exists) (mutating, --dry-run)
  - `--dir`: skills directory: write only <dir>/git-slot/SKILL.md (a relative dir resolves against -C or the working directory)
  - `--dry-run`: list the targets and whether each would change; write nothing
- `git-slot hook ls` — list every configured hook with its phase, source (user or project), command, digest, and whether it is approved (read-only)
- `git-slot hook run <phase> <slot>` — run one phase's hooks against a slot, fed what that phase's dry run reports for it (mutating)
  - `<phase>` (name): one of pre-create, post-create, pre-assign, post-assign, pre-park, post-park, pre-remove, post-remove
  - `<slot>` (slot): the slot (3, 03, or slot-03)
- `git-slot hook approve [--confirm <digest>]` — approve one project hook by the digest `hook ls` shows (mutating, needs --confirm)
  - `--confirm`: the digest to approve (64 hex characters from `hook ls`); -y/--yes does not approve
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
| `git_failed` | 1 | false | a git command failed; details.argv and details.stderr say which and why. Exit 7 (changed: true, data holds the result) when park released the slot but kept a branch that moved after it was checked (details.kept) |
| `internal` | 1 | false | unexpected failure inside git-slot; details or a crash dump say where |
| `rollback_incomplete` | 1 | false | an operation failed and undoing its partial change failed too; details.recover lists the commands that finish the repair |
| `confirmation_mismatch` | 2 | false | --confirm named a different target than the command acts on |
| `confirmation_required` | 2 | false | a destructive verb ran without its --confirm <target>; -y/--yes never counts |
| `invalid_config` | 2 | false | a config file is not valid TOML or a value has the wrong type or range |
| `invalid_input` | 2 | false | a value failed its input kind (branch, slot, target, rev, path, digest, name, fields); details.kind and details.reason say why |
| `tty_required` | 2 | false | an interactive command (tui, or a bare git-slot) needs a terminal, and refuses --json and --no-input; agents use the non-interactive verbs |
| `unknown_config_key` | 2 | false | a config file has a top-level key git-slot does not accept; only max_slots and the 8 hook tables exist |
| `usage` | 2 | false | unknown command or flag, a missing argument, or a malformed value; next_action is the help page |
| `remote_auth` | 3 | false | origin refused authentication; fix the credentials (details.stderr says what git saw) and retry |
| `not_found` | 4 | false | the named slot, branch, directory, or file does not exist |
| `anchor_conflict` | 5 | false | a submodule's branch and the commit the parent records for it have diverged (details.member); nothing was changed |
| `base_unset` | 5 | false | no start point for a new branch: origin did not answer and origin/HEAD is not set locally; pass --from <rev> |
| `branch_checked_out` | 5 | false | the branch is checked out in another worktree (details.path): slot 0, a worktree outside the pool, or a slot other than --slot |
| `branch_exists` | 5 | false | assign --new-branch found the branch already there (details.reason: a local branch, origin's namesake, or a worktree that holds it); nothing was changed. A branch another process creates after those checks is refused at the switch, and a worktree it starts on an unborn branch of that name is refused when the last worktree read, right before the switch, sees it; either way a slot assign created stays free (changed: true, data.attached false). An unborn checkout started after that last read is outside the guarantee |
| `dirty` | 5 | false | a member (the parent or a submodule, details.member) has uncommitted changes or an operation in progress; nothing was changed |
| `hook_rejected` | 5 | false | a pre-* hook exited non-zero (or timed out); the command stopped before its first write. details name the hook and meta.log_path holds its output |
| `lease_mismatch` | 5 | false | park --lease named an occupancy the slot no longer holds (it was released, reassigned, or removed and recreated) or never held; nothing was changed. A mismatch found before the pre-park hooks runs no hook; one found after them runs no post-park hook. details.state says what the slot is now |
| `main_worktree` | 5 | false | slot 0 is the main worktree: it is never assigned, parked, or removed |
| `plan_changed` | 5 | true | between the pre-* hooks and the lock the plan they approved changed (another process moved the slot or branch); nothing was changed, retry |
| `pool_full` | 5 | false | every slot is taken and max_slots is reached; park or remove a slot, or raise max_slots |
| `precondition_failed` | 5 | false | the environment does not allow the operation (for example HOME is unset, or the directory is not in a git repository) |
| `resource_locked` | 5 | true | another git-slot process holds the lock; retry after details.retry_after_ms |
| `slot_broken` | 5 | false | park --lease matched the slot's occupancy, but the slot is too broken to release (details.problems: what is in the way, each with its next_action); nothing was changed |
| `slot_not_free` | 5 | false | the slot is busy, attached to a branch, or broken; details.state and details.problems say which |
| `start_point_conflict` | 5 | false | --from names a different commit than the branch the slot takes (the local branch, else origin/<branch>); drop --from to reuse it |
| `unpushed_commits` | 5 | false | park would drop commits that reached no origin (details.members names each member and its commits); nothing was changed. Push them, or abandon them with --discard --confirm <slot> |
| `hook_unapproved` | 6 | false | a project hook the command could run has not been approved; details.unapproved lists each (phase, name, command, digest) and next_action approves one. Nothing was changed |
| `hook_failed` | 7 | false | a post-* hook failed after the command reached its target (exit 7, changed: true); a post-create hook inside assign exits 5 instead, leaving the new slot free. details name the hook and meta.log_path holds its output |
| `submodules_incomplete` | 7 | false | the slot holds the branch but some active submodules could not be cloned (data.submodules_uninitialized; one with no local copy whose origin refuses or does not answer is skipped instead) or their interrupted checkout healed (state unanchored in data.submodules); rerunning assign retries |
<!-- END GENERATED: exit-codes -->

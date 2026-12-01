# git-slot

`git-slot` manages a pool of reusable git worktrees, called slots, beside a repository and assigns one slot to each branch. Because `git-slot` reuses slots instead of recreating them, gitignored build outputs and local caches survive branch switches. Both people and coding agents run the same verbs, with versioned JSON envelopes off a terminal, typed input checks before I/O, and explicit `--confirm <target>` gates on destructive commands.

## Quick start

Install `git-slot`, load the `slot` shell function, and run a full branch cycle:

```sh
go install github.com/loaful/git-slot/cmd/git-slot@latest
eval "$(git-slot shell-init zsh)"   # or bash; for fish, use: git-slot shell-init fish | source

# Grab a warm slot, create feat/login --no-track from origin's default branch, and cd into it.
slot assign feat/login

# Inspect every slot's derived state, branch, head, and problems.
slot ls

# After pushing or merging, verify the slot is clean and delivered, delete the branch, and free the slot.
slot park feat/login
```

For coding agents, run off a terminal or pass `--json`, and install the embedded skill file that matches the binary:

```sh
git-slot assign feat/login --no-cd --json
git-slot skill install
```

## Why git-slot

### Warm build caches and a pool cap

Slots live in `<repo>.slots/slot-NN` and stay on disk between branches. Every branch switch passes `--no-overwrite-ignore`, and `park --discard` runs `git clean -fd` without `-x`. Gitignored build caches, local properties, and dependency directories stay intact with no hardcoded list of ecosystem folders. Setting `max_slots = K` in config caps the pool at `K` slots and returns `pool_full` with exit code 5 when every slot is busy or attached; omitting `max_slots` or setting it to `0` lets the pool grow on demand.

### Submodule anchoring and hardlink seeding

When `assign` prepares a slot, it materializes every active submodule that slot 0's config activates, nested submodules included. It reattaches the slot's own module store when present, else makes a hardlink clone of slot 0's store without git `alternates` so slots stay independent, else clones from `origin`. It puts the parent and every initialized submodule on the same local branch with `--no-track`, never tracking `origin/<default>`. Each submodule branch must contain the gitlink commit the parent records. `git-slot` keeps the branch when it already contains the gitlink, fast-forwards it when behind, and refuses with `anchor_conflict` and exit code 5 when it diverged.

An active submodule with no local copy whose `origin` refuses or cannot be reached does not block the repository. `assign` skips it, exits 0, and reports `state: "uninitialized"` with `skipped: true`. Across `assign`, `park`, `ls`, and the TUI, the parent's recorded gitlink is the baseline, so clean submodules at their gitlink stay quiet and only moved or dirty ones appear.

### Zero sidecar state and flock mutual exclusion

`git-slot` keeps no slot database or JSON metadata file. On every call, `ls` derives each slot's state, `busy`, `free`, `attached`, or `broken`, directly from git and the slot locks. Every `broken` problem entry includes the `next_action` command that repairs it.

Concurrency uses non-blocking `flock` locks in `<git-common-dir>/git-slot/locks`, polled up to `--wait`, which defaults to `10s`, before returning retryable `resource_locked` with `details.retry_after_ms`. Commands acquire locks only in the order `pool.lock` then `slot-NN.lock`, and `--dry-run` opens existing lock files read-only without creating new ones. Every slot also carries git's own worktree lock, `git-slot:free` or `git-slot:attached`, so external `git worktree remove` calls cannot delete an active slot.

### No-loss checks, CAS ref deletion, and offline squash detection

No command drops uncommitted changes or unpushed commits except `park --discard --confirm <slot>`. Every git invocation passes through one allowlist and denylist guard in `internal/gitx` that bans `reset --hard`, `checkout`/`switch -f`, `branch -d`/`-D`, `worktree remove --force`, `submodule deinit`, and `stash`.

Before `park` modifies a slot, it proves every member is clean and every commit reached `origin`. A commit counts as delivered when it is reachable from an `origin` ref or release target, reporting `delivered: "reachable"`, or when its net change matches a commit in the target by offline `git patch-id` comparison, reporting `delivered: "squash"`, with no forge API call. For a submodule, that submodule's `origin` must also hold the release commit. After detaching the parent at origin's freshly fetched default tip and each submodule at that tip's gitlink, `park` deletes each member's local branch with compare-and-swap `git update-ref -d <ref> <proven-tip>`. If a branch moved after the check, `park` keeps that branch and exits 7 with `changed: true` and `details.kept`. `remove` deletes only a `free` slot, and only after proving no submodule checkout, module store, or uncloned submodule directory holds uncommitted changes, staged blobs, untracked files, local branches, or unreachable commits and tags.

### Agent-native contract and SHA-256 approved hooks

Off a terminal, or whenever `--json` is passed, every command except `shell-init` prints one v1 JSON envelope on stdout and writes nothing to stderr. Exit codes `0..7` are stable and never renumbered, errors carry closed `error.code` values, `retryable` booleans, and exact `error.next_action` commands, and `git-slot schema` describes the entire CLI offline without a repository, config, `HOME`, or network. The registry checks every argument and flag against a typed allowlist before any I/O. Destructive commands require `--confirm <target>` naming the exact slot or digest; `-y` and `--yes` are accepted and ignored.

Project hooks in `<repo>/.config/git-slot.toml` do not run until approved by `git-slot hook approve --confirm <digest>`, where the digest is a SHA-256 hash over the repository's resolved git common directory, phase, hook name, and command text. One unapproved hook stops the command before any write with exit code 6 and `hook_unapproved`. `pre-*` hooks receive the dry-run plan as JSON on stdin while no pool or slot lock is held. If the slot or origin changes before `git-slot` acquires the write lock, the command aborts with retryable `plan_changed` and exit code 5. Because `git-slot` reads no other tool's config or environment variables, downstream policy belongs in a `pre-*` hook reading that stdin JSON plan.

## How git-slot compares

| Dimension | `git-slot` | Plain `git worktree` | Worktrunk (`wt`) |
| --- | --- | --- | --- |
| Directory model | Fixed warm pool in `<repo>.slots/slot-NN` | One directory per worktree path | One directory per branch, such as `<repo>.<branch>` |
| Build cache reuse | Reuses slots across branches and keeps ignored files | Cold directory per new worktree | Per-branch worktrees; copy or setup via hooks |
| Pool size cap | Optional `max_slots` cap (`pool_full`, exit 5) | None | None |
| Submodules | Homomorphic branch anchor, hardlink seeding, gitlink baseline | Manual `git submodule update` per worktree | Standard git worktree behavior |
| State and locking | Derived state, zero sidecar file, `flock` and git worktree lock | Git worktree admin metadata only | Git metadata plus user/project config and markers |
| Delivery safety | Offline `patch-id` squash check, CAS ref delete, `--confirm` guard | Manual checks; `branch -D` and `worktree remove --force` | Built-in merge workflow and removal checks |
| Project hooks | Stdin JSON plan/result, SHA-256 digest approval, `plan_changed` check | Raw git hooks only | Lifecycle hooks and pipelines with per-project approval |
| Agent contract | Versioned JSON envelope, exit codes `0..7`, offline `schema`, embedded `SKILL.md` | Unstructured text | Human-first CLI with skill docs and `--no-cd` |
| Forge and LLM workflows | None by design, decoupled from other tools | None | Built-in `wt merge`, aliases, and LLM commit generation |

## When not to use git-slot

- Your repository is small, cold builds are fast, and you have no submodules. Plain `git worktree add` adds zero extra concepts.
- You want worktree directories named after branches, or you want built-in merge workflows, custom aliases, and LLM commit message generation. Worktrunk fits that workflow better.
- Your repository has no `origin` remote. `git-slot` always resolves `origin` for default start points and release targets, has no `remote` or `base` config key, and returns `base_unset` from `park` when both `origin` and a local `refs/remotes/origin/HEAD` are absent.

## Slot lifecycle

```text
[new] -- assign <branch> --> [attached]
                              ^      |
               assign <branch>|      | park <slot|branch>
                              |      | (or --discard --confirm <slot>)
                              |      v
                            [free] -- remove <slot> --confirm <slot> --> [deleted]

Any slot -> [busy]    while another git-slot process holds its flock
Any slot -> [broken]  when git state breaks pool rules (ls prints next_action)
```

- **Slot 0 and slots 1..N.** Slot 0 is the main worktree, located by `git-slot path 0`. Nothing assigns, parks, or removes it. Slots 1..N are linked worktrees in `<repo>.slots/slot-NN`.
- **Derived state.** `ls` inspects git and the slot locks on every call. A slot is `busy` while another `git-slot` holds its flock, `free` when detached, clean, and marked `git-slot:free`, `attached` when holding a branch or a user-detached HEAD with `detached_by_user: true`, or `broken` when git state breaks pool rules. `park --discard --confirm <slot>` can also release a `broken` slot whose only problems are `gitlink_not_in_branch` or `upstream_default`.
- **Slot selection on `assign`.** `assign <branch>` returns the slot already holding `<branch>` with `changed: false`, else picks the lowest `free` slot, else creates a new slot up to `max_slots`. New branches start from the existing local branch, else `origin/<branch>`, else `--from <rev>`, else origin's freshly fetched default branch, falling back offline to local `origin/HEAD` with warning `stale_base_source`.
- **Submodule rules.** Active submodules follow the parent's branch `--no-track` and anchor to the parent's gitlink commit. Unreachable uncloned submodules are skipped with `state: "uninitialized"` and `skipped: true`. A submodule dropped by origin's default tip keeps its directory on a `free` slot and appears in `ls` as `orphan_dir`.
- **Worktree lock protection.** Every slot carries a git worktree lock so `git worktree remove` refuses to delete it. Use `git-slot remove <slot> --confirm <slot>` to delete a `free` slot, its submodules, and its orphan directories once proven clean.

## Install

```sh
go install github.com/loaful/git-slot/cmd/git-slot@latest
```

Or build from a local checkout:

```sh
make install                 # builds ~/.local/bin/git-slot
make install PREFIX=/usr/local
make build                   # builds ./bin/git-slot for development
```

Requires Go 1.27 and git. The binary and its state directory, `~/.git-slot` or `$GIT_SLOT_STATE_DIR`, are the entire footprint.

## Commands

`git-slot schema` publishes every command, flag, input kind, and guardrail. Run `git-slot <command> --help` for usage and examples.

| Command | Summary | Example |
| --- | --- | --- |
| `assign <branch> [--from <rev>] [--slot <slot>] [--dry-run] [--wait <duration>] [--timeout <duration>] [--no-cd] [--no-hooks]` | Give a branch a slot, returning the existing holder (`changed: false`), the lowest free slot, or a new slot | `git-slot assign feat/login` |
| `park <slot\|branch> [--discard] [--confirm <slot>] [--dry-run] [--wait <duration>] [--timeout <duration>] [--no-hooks]` | Release a slot to `free` by delivering clean pushed or merged work, or abandon with `--discard --confirm <slot>` | `git-slot park feat/login` |
| `ls [--changes] [--fields <fields>] [--limit <n>]` | List slots with derived state, branch, head, path, and problems | `git-slot ls --fields id,state,branch --json` |
| `path <slot\|branch\|0>` | Print the directory of slot `0`, a slot (`3`, `slot-03`), or a branch | `cd "$(git-slot path 3 --pretty)"` |
| `remove <slot> [--confirm <slot>] [--dry-run] [--no-hooks]` | Delete a `free` slot, its submodules, and its orphan dirs after proving nothing unique exists there; `--confirm <slot>` is required except with `--dry-run` | `git-slot remove 3 --confirm 3` |
| `hook ls` | List configured hooks with phase, source, command, digest, and approval state | `git-slot hook ls` |
| `hook run <phase> <slot>` | Run one phase's hooks against a slot using that phase's dry-run plan | `git-slot hook run post-create 3` |
| `hook approve --confirm <digest>` | Approve one project hook by its 64-hex SHA-256 digest from `hook ls` | `git-slot hook approve --confirm <digest>` |
| `tui` (or bare `git-slot` at a terminal) | Browse the pool and cd into, assign, park, abandon, or remove a slot | `git-slot` |
| `shell-init <bash\|zsh\|fish>` | Print the `slot` shell function | `eval "$(git-slot shell-init zsh)"` |
| `schema [target]` | Describe every command, flag, input kind, and exit code offline (`schema errors`, `schema skill.install`) | `git-slot schema errors` |
| `skill show` (default for `skill`) | Print the embedded `SKILL.md` | `git-slot skill show --pretty` |
| `skill install [--dir <path>] [--dry-run]` | Install `SKILL.md` to `<dir>/git-slot`, skills-switch's catalog `~/.agents/resources/skills/local/shared/git-slot` when present, or `~/.agents/skills/git-slot` plus `~/.claude/skills/git-slot` when `~/.claude/skills` exists | `git-slot skill install --dry-run` |
| `version` | Print the build version | `git-slot version --json` |

Global flags work anywhere before `--`:

- `-C <path>`: run as if started in `<path>`, like `git -C`
- `--json`: print one JSON envelope on stdout even at a terminal
- `--pretty`: print human text on stdout and diagnostics on stderr even off a terminal
- `--no-input`: never prompt or open the TUI; fail with exit code 2 (`tty_required`) instead
- `-h`, `--help`: show help for the command
- `-y`, `--yes`: accepted and ignored; never confirms a destructive action

## Exit codes

| Exit | Class | Meaning |
| --- | --- | --- |
| 0 | `ok` | Success, a `--dry-run` preview, or an idempotent no-op (`changed: false`) |
| 1 | `runtime` | Runtime failure (`git_failed`, `internal`, `cancelled`), or an incomplete rollback (`rollback_incomplete`) |
| 2 | `usage` | Bad arguments, invalid config, malformed or hostile input (`invalid_input`), interactive command without a terminal (`tty_required`), or missing/mismatched `--confirm` |
| 3 | `auth` | Origin refused authentication (`remote_auth`) |
| 4 | `not_found` | The named slot, branch, directory, or digest does not exist |
| 5 | `conflict` | Refusal or failed precondition (`dirty`, `unpushed_commits`, `pool_full`, `slot_not_free`, `branch_checked_out`, `main_worktree`, `base_unset`, `start_point_conflict`, `anchor_conflict`, `precondition_failed`, `hook_rejected`, retryable `resource_locked`, retryable `plan_changed`) |
| 6 | `hook_unapproved` | A project hook the command could run has not been approved; nothing changed |
| 7 | `incomplete` | Target state was reached, but an attachment did not complete (`hook_failed`, `submodules_incomplete`, or `git_failed` when `park` kept a branch that moved); `meta.complete` is `false` and `data` holds the result |

Run `git-slot schema errors` for the complete list of error codes, exit classes, and `retryable` flags. Exit codes are never renumbered.

## JSON envelope

Off a terminal, or with `--json`, every command prints one JSON object on stdout and nothing on stderr:

```json
{"ok":true,"v":1,"data":{"slot":1,"slot_id":"slot-01","branch":"feat/login","changed":true,"dry_run":false,"...":"..."},"meta":{"command":"assign","as_of":"2026-11-17T12:55:04Z","complete":true},"warnings":[]}
{"ok":false,"v":1,"error":{"code":"hook_unapproved","message":"...","retryable":false,"hint":"...","next_action":"git-slot hook approve --confirm 5825fab8...","details":{"unapproved":[...]}},"changed":false,"exit":6,"meta":{...},"warnings":[]}
```

- Branch on `error.code` and the exit status, never on `error.message`.
- Run `error.next_action` as printed to move forward.
- List outputs include `total` and `truncated`.
- `meta.trace_id` echoes `GIT_SLOT_TRACE_ID`, else `AGENT_TRACE_ID`.
- Commands whose schema sets `"output": "text"`, namely `shell-init`, print raw text for `eval` and write errors to stderr with empty stdout unless `--json` is passed.
- Envelope fields are additive only and are never renamed or removed.

## Hooks and approval

Hooks run around four events: `pre-create` and `post-create` when `assign` creates a new slot, `pre-assign` and `post-assign`, `pre-park` and `post-park`, and `pre-remove` and `post-remove`. Configuration comes from two TOML files that accept only `max_slots` and those eight phase tables:

```toml
# <repo>/.config/git-slot.toml (project) or $GIT_SLOT_STATE_DIR/config.toml (user)
max_slots = 4
pre-park = "./scripts/check-release.sh"        # single hook named after the phase

[post-create]
deps = "make deps"                             # named hooks run in lexical name order
```

- **Approval.** User hooks need no approval and run before project hooks. A project hook runs only after `git-slot hook approve --confirm <digest>`, where the digest is SHA-256 over the resolved git common directory, phase, name, and command text. Editing a command changes its digest and requires a new approval. Approvals live in `<state-dir>/approvals.json`.
- **Pre-flight check.** Before its first write, a command checks every project hook across every phase it could run. Any unapproved hook stops execution with exit code 6, `hook_unapproved`, and `details.unapproved[]`.
- **Execution contract.** Each hook runs as `/bin/sh -c <command>` in its own process session, receiving the `pre-*` plan or `post-*` result as JSON on stdin and eight environment variables: `GIT_SLOT_EVENT`, `GIT_SLOT_PHASE`, `GIT_SLOT_ID`, `GIT_SLOT_PATH`, `GIT_SLOT_MAIN`, `GIT_SLOT_BRANCH`, `GIT_SLOT_SUBMODULES_INITIALIZED`, and `GIT_SLOT_SUBMODULES_UNINITIALIZED`. Execution shares the command's `--timeout` on `assign` and `park`, defaulting to `2m`, and uses a fixed 2-minute bound on `remove` and `hook run`.
- **Plan consistency.** `pre-*` hooks approve the exact plan on stdin, including origin commits. If anything in that plan changes before `git-slot` acquires the write lock, the command aborts before writing with retryable `plan_changed` and exit code 5.
- **Failures and logs.** A failing `pre-*` hook stops the command before any write with `hook_rejected` and exit code 5. A failing `post-*` hook after target state is reached exits 7 with `hook_failed`, except a failing `post-create` inside `assign` leaves the new slot `free` and exits 5. Hook stdout and stderr go to `<state-dir>/logs/<command>-<UTC time>-*.log`, reported in `meta.log_path`. `git-slot` never prunes old hook logs; clean them with `find ~/.git-slot/logs -name '*.log' -mtime +30 -delete`.
- **Skipping hooks.** `--no-hooks` skips all hooks and approval checks. `--dry-run` runs no hooks.

## Shell integration

Because a child process cannot change its parent shell's working directory, `shell-init` prints a `slot` wrapper function for bash, zsh, or fish:

```sh
eval "$(git-slot shell-init zsh)"      # add to ~/.zshrc; git-slot never edits rc files
eval "$(git-slot shell-init bash)"     # add to ~/.bashrc
git-slot shell-init fish | source      # add to ~/.config/fish/config.fish
```

`slot cd <slot|branch|0>` changes directly into that slot. Any other `slot ...` command sets `GIT_SLOT_CD_FILE` for that invocation, runs `git-slot ...`, changes into the directory written there, such as after `slot assign feat/x` or a TUI selection, and returns `git-slot`'s exit code. Pass `--no-cd` to keep the current directory.

## TUI keys

Run `git-slot` or `git-slot tui` at a terminal to manage the pool interactively:

| Key | Action |
| --- | --- |
| `up`/`k`, `down`/`j` | Move selection |
| `enter`/`c` | Change into the selected slot through `slot` and quit |
| `a` | Assign a branch by typing its name, then press `enter` to run or `esc` to cancel |
| `p` | Park the selected slot to deliver its work |
| `D` | Abandon the selected slot after typing its slot id (`3` or `slot-03`) to confirm |
| `x` | Remove the selected slot after typing its slot id (`3` or `slot-03`) to confirm |
| `r` | Refresh slot state |
| `q`/`esc` | Quit; refused while an action runs, where `ctrl+c` aborts |

The TUI calls the same `ls`, `assign`, `park`, and `remove` verbs as the CLI. It requires a terminal and rejects `--json` and `--no-input` with `tty_required` and exit code 2.

## Development

```sh
test -z "$(gofmt -l .)" && go vet ./... && go test -race ./...
bash scripts/check-families.sh
make gate
bash ~/.agents/skills/agent-cli-design/scripts/verify-cli-contract.sh --profile tests/git-slot.env bin/git-slot
```

`tests/git-slot.env` defines the black-box contract profile using local bare origins and throwaway state directories. `docs/invariants.md` maps invariants I1-I7 and exit codes `0..7` to the Go tests that prove them. `docs/agent-cli-audit.md` records the R1-R8 agent CLI self-check. `CLAUDE.md` documents the repository layout, forbidden concepts, and contribution rules.

## License

MIT. See [LICENSE](LICENSE).

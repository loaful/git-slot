# git-slot

`git-slot` manages a pool of reusable git worktrees, called slots, beside a repository and assigns one slot to each branch. Because `git-slot` reuses slots instead of recreating them, gitignored build outputs and local caches survive branch switches. People and coding agents run the same verbs, backed by typed input checks before I/O, explicit `--confirm <target>` gates on destructive commands, and a versioned JSON envelope off a terminal.

## Quick start

Prerequisites: Go 1.27, your Go bin directory, such as `$(go env GOPATH)/bin` or `$GOBIN`, on `PATH`, and a repository clone with a reachable `origin` remote. Use `--from <rev>` for a branch with no local or cached matching branch and no default start point.

```sh
go install github.com/loaful/git-slot/cmd/git-slot@latest
eval "$(git-slot shell-init zsh)"   # bash also works; fish: git-slot shell-init fish | source

# Create or reuse a slot, branch feat/login --no-track, and cd into it.
slot assign feat/login

# View the pool's derived state (default limit 20; pass --limit for more).
slot ls

# Verify clean, already-pushed or merged work, delete the local branch, and free the slot.
slot park feat/login
```

For coding agents, run off a terminal or pass `--json`, and install the embedded skill file that matches the binary:

```sh
git-slot assign feat/login --no-cd --json
git-slot skill install
```

## Why git-slot

### Warm build caches and a pool cap

Slots live in `<repo>.slots/slot-NN` and stay on disk across branches. Every switch passes `--no-overwrite-ignore`, and `park --discard` runs `git clean -fd` without `-x`. Gitignored build caches, local config files, and dependency directories survive switches with no hardcoded list of ecosystem folders.

Setting `max_slots = K` caps the pool at `K` slots. When `max_slots` is reached, counting existing busy, attached, and broken slots plus slots being created, and no `free` slot can be reused, the default allocator returns `pool_full` with exit code 5. Omitting `max_slots` or setting it to `0` lets the pool grow on demand.

### Same branch in parent and submodules, seeded by hardlinks

On `assign`, `git-slot` materializes every active submodule that slot 0's config enables, nested submodules included. It reattaches the slot's existing module store if present, else hardlink-clones slot 0's store without git `alternates` so slots stay independent, else clones from `origin`.

`git-slot` puts the parent and every initialized submodule on the same local branch with `--no-track`, never tracking `origin/<default>`. Each submodule branch must contain its gitlink, the submodule commit recorded by the parent. `git-slot` keeps a branch that already contains the gitlink, fast-forwards one that is behind, and refuses with `anchor_conflict` when it diverged.

An active submodule with no usable local store and an absent or empty checkout directory does not block the repository when the clone command itself fails before post-clone checkout, unless the command was cancelled. `assign` skips that submodule, and exits 0 when no other incomplete outcome occurs. Any other clone or checkout-heal failure leaves the slot attached and exits 7 so rerunning `assign` can retry.

Healthy submodules at their gitlink stay quiet in human output. `assign` still reports clone or heal failures, and `ls` and the TUI report submodule problems separately from moved or dirty drift. JSON output from `assign` lists every declared submodule, and `park --json` lists the parent and initialized active submodules for an attached slot's plan, or an empty `members` list for a `free`-slot no-op.

### Zero sidecar state and flock mutual exclusion

`git-slot` keeps no slot database or JSON metadata file. On every call, `ls` derives each slot's state directly from git and the slot locks: `busy`, `free`, `attached`, or `broken`. Every `broken` problem entry includes a `next_action` command that repairs it.

Concurrency uses non-blocking `flock` locks in `<git-common-dir>/git-slot/locks`, polled up to `--wait`, which defaults to `10s`, before returning retryable `resource_locked`. Commands acquire locks only in the order `pool.lock` then `slot-NN.lock`, and `--dry-run` opens existing lock files read-only without creating new ones. Every slot also holds git's own worktree lock, `git-slot:free` or `git-slot:attached`, blocking external `git worktree remove` calls.

### No-loss checks, CAS ref deletion, and offline squash detection

No command drops uncommitted changes or unpushed commits except `park --discard --confirm <slot>`. Every git invocation passes through one allowlist and denylist guard in `internal/gitx` that bans `reset --hard`, `checkout`/`switch -f`, `branch -d`/`-D`, `worktree remove --force`, `submodule deinit`, and `stash`.

Ordinary `park` does not push or merge. Before changing the slot's checkout, local branch, or worktree mark, it resolves and fetches `origin`'s default tip when reachable, which updates remote-tracking refs. It then checks that every initialized member is clean and verifies that the branch's work is already delivered, either reachable from an `origin` ref or release target, or matching a commit in the target by offline stable `git patch-id` comparison. For submodules, that submodule's `origin` must also hold the release commit.

`park` detaches the parent at origin's freshly fetched default tip, or falls back offline to local `refs/remotes/origin/HEAD` with `start_point.source = "local"` and warning `stale_base_source`. It detaches each submodule at that tip's gitlink, then deletes each local branch with compare-and-swap `git update-ref -d <ref> <proven-tip>` so a branch that moved concurrently stays intact and `park` exits 7 with `changed` set to `true`. `--discard --confirm <slot>` takes the separate abandon path that drops working changes and unpushed commits while keeping ignored files.

### Agent-native contract and SHA-256 approved hooks

Off a terminal, commands print one v1 JSON envelope on stdout and nothing on stderr by default. Passing `--json` requests the envelope at a terminal, passing `--pretty` alone selects human text even off a terminal, and combining `--json` with `--pretty` exits 2. `shell-init` prints raw shell code on stdout and diagnostics on stderr unless `--json` is passed.

Exit codes `0..7` are fixed, `git-slot schema` describes every command offline with no repository, config, `HOME`, or network, and the registry validates every argument against a typed allowlist before I/O. Destructive commands require `--confirm <target>` naming the exact slot or digest; `-y` and `--yes` are accepted and ignored.

Project hooks in `<repo>/.config/git-slot.toml` do not run until approved with `git-slot hook approve --confirm <digest>`, where the digest is a SHA-256 hash over the repository's resolved git common directory, phase, hook name, and command text. Any unapproved project hook stops a mutating command before its first write with exit code 6 and error code `hook_unapproved`. Because `git-slot` reads no other tool's config or environment variables, downstream policy belongs in a `pre-*` hook reading the stdin JSON plan.

## How git-slot compares

| Dimension | `git-slot` | Plain `git worktree` | Worktrunk (`wt`) |
| --- | --- | --- | --- |
| Directory model | Fixed warm pool in `<repo>.slots/slot-NN` | One directory per worktree path | One directory per branch, such as `<repo>.<branch>` |
| Build cache reuse | Reuses slots in place across branches and keeps ignored files | Cold directory per new worktree | Per-branch worktrees; `wt step copy-ignored` (reflinks where supported) and lifecycle hooks |
| Pool size cap | Optional `max_slots` cap (`pool_full`, exit 5) | None | None |
| Submodules | Same branch in parent and submodules, hardlink seeding, gitlink baseline | Manual `git submodule update` per worktree | Standard git worktree behavior |
| State and locking | Derived state, zero sidecar file, `flock` and git worktree lock | Git worktree admin metadata only | Git metadata plus user/project config and markers |
| Delivery safety | Offline `patch-id` squash check, CAS ref delete, `--confirm` guard | Manual checks; `branch -D` and `worktree remove --force` | Built-in merge workflow and removal checks |
| Project hooks | Stdin JSON plan/result, SHA-256 digest approval, `plan_changed` check | Raw git hooks only | Lifecycle hooks and pipelines with per-project approval |
| Agent contract | Shared v1 JSON envelope across commands, exit codes `0..7`, offline `schema`, embedded `SKILL.md` | `git worktree list --porcelain -z`; other verbs print text | `wt list --format=json`, JSON on selected commands (such as `wt remove`), skill docs, `--no-cd` |
| Forge and LLM workflows | None by design, decoupled from other tools | None | Built-in `wt merge`, aliases, and LLM commit generation |

## When not to use git-slot

- Your repository is small, cold builds are fast, and you have no submodules. Plain `git worktree add` adds zero extra concepts.
- You want worktree directories named after branches, or you want built-in merge workflows, custom aliases, and LLM commit message generation. Worktrunk fits that workflow better.
- Your repository has neither an `origin` remote nor a local `refs/remotes/origin/HEAD`. `git-slot` has no `remote` or `base` config key; without either, use `--from <rev>` for a branch with no local or cached matching branch (`refs/remotes/origin/<branch>`) and no default start point, and `park` returns `base_unset`.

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
- **Submodule rules.** Active submodules follow the parent's branch `--no-track` and anchor to the parent's gitlink commit. Unreachable uncloned submodules with an absent or empty checkout directory whose clone command fails before post-clone checkout are skipped with `state: "uninitialized"` and `skipped: true`. A submodule dropped by origin's default tip keeps its directory on a `free` slot and appears in `ls` as `orphan_dir`.
- **Worktree lock protection and removal.** Every slot carries a git worktree lock so `git worktree remove` refuses to delete it. `git-slot remove <slot> --confirm <slot>` deletes a `free` slot, its submodules, its orphan directories, and its ignored files, including build caches, once it proves nothing unique lives in any submodule checkout, module store, or uncloned submodule directory.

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

Requires Go 1.27 and git. User-level state lives in `~/.git-slot`, or `$GIT_SLOT_STATE_DIR`, holding user config, hook approvals, hook logs, and crash dumps. Per-repository state lives in `<repo>.slots/slot-NN` for worktrees and `<git-common-dir>/git-slot/locks` for flock files.

## Commands

`git-slot schema` publishes every command, flag, input kind, and guardrail. Run `git-slot <command> --help` for usage and examples.

| Command | Summary | Example |
| --- | --- | --- |
| `assign <branch> [--from <rev>] [--slot <slot>] [--dry-run] [--wait <duration>] [--timeout <duration>] [--no-cd] [--no-hooks]` | Give a branch a slot, returning the existing holder (`changed: false`), the lowest free slot, or a new slot | `git-slot assign feat/login` |
| `park <slot\|branch> [--discard] [--confirm <slot>] [--dry-run] [--wait <duration>] [--timeout <duration>] [--no-hooks]` | Release a slot to `free` after verifying clean, already-pushed or merged work (does not push or merge), or abandon with `--discard --confirm <slot>` | `git-slot park feat/login` |
| `ls [--changes] [--fields <fields>] [--limit <n>]` | List slots (default limit 20) with derived state, branch, head, path, and problems | `git-slot ls --fields id,state,branch --json` |
| `path <slot\|branch\|0>` | Print the directory of slot `0`, a slot (`3`, `slot-03`), or a branch | `cd "$(git-slot path 3 --pretty)"` |
| `remove <slot> [--confirm <slot>] [--dry-run] [--no-hooks]` | Delete a `free` slot, its submodules, its orphan dirs, and its ignored files after proving nothing unique exists there; `--confirm <slot>` is required except with `--dry-run` | `git-slot remove 3 --confirm 3` |
| `hook ls` | List configured hooks with phase, source, command, digest, and approval state | `git-slot hook ls` |
| `hook run <phase> <slot>` | Prepare input (current slot data for `create` phases, or dry-run plan/result for `assign`, `park`, and `remove`) and run one phase's hooks against a slot; `git-slot` itself changes nothing, though the hook may write | `git-slot hook run post-create 3` |
| `hook approve --confirm <digest>` | Approve one project hook by its 64-hex SHA-256 digest from `hook ls` | `git-slot hook approve --confirm <digest>` |
| `tui` (or bare `git-slot` at an interactive terminal) | Browse the pool and cd into, assign, park, abandon, or remove a slot | `git-slot` |
| `shell-init <bash\|zsh\|fish>` | Print the `slot` shell function | `eval "$(git-slot shell-init zsh)"` |
| `schema [target]` | Describe every command, flag, input kind, and exit code offline (`schema errors`, `schema skill.install`) | `git-slot schema errors` |
| `skill show` (default for `skill`) | Print the embedded `SKILL.md` | `git-slot skill show --pretty` |
| `skill install [--dir <path>] [--dry-run]` | Install `SKILL.md` to `<dir>/git-slot`, skills-switch's catalog `~/.agents/resources/skills/local/shared/git-slot` when present, or `~/.agents/skills/git-slot` plus `~/.claude/skills/git-slot` when `~/.claude/skills` exists | `git-slot skill install --dry-run` |
| `version` | Print the build version | `git-slot version --json` |

Global flags work anywhere before `--`:

- `-C <path>`: run as if started in `<path>`, like `git -C`
- `--json`: print one JSON envelope on stdout even at a terminal; overrides `shell-init` raw text mode; mutually exclusive with `--pretty` (combining both exits 2)
- `--pretty`: print human text on stdout and diagnostics on stderr even off a terminal; mutually exclusive with `--json` (combining both exits 2)
- `--no-input`: prohibit interactive UI; explicit `tui` fails with exit code 2 (`tty_required`), bare `git-slot` fails with exit code 2 (`usage`), and non-interactive verbs run normally
- `-h`, `--help`: show help for the command
- `-y`, `--yes`: accepted and ignored; never confirms a destructive action

## Exit codes

| Exit | Class | Meaning |
| --- | --- | --- |
| 0 | `ok` | Success, a `--dry-run` preview, or an idempotent no-op (`changed: false`) |
| 1 | `runtime` | Runtime failure (`git_failed`, `internal`, `cancelled`), or an incomplete rollback (`rollback_incomplete`) |
| 2 | `usage` | Bad arguments or missing command (`usage`), invalid config, malformed or hostile input (`invalid_input`), explicit `tui` disallowed (`tty_required`), or missing/mismatched `--confirm` |
| 3 | `auth` | Origin refused authentication (`remote_auth`) |
| 4 | `not_found` | The named slot, branch, directory, or digest does not exist |
| 5 | `conflict` | Refusal or failed precondition (`dirty`, `unpushed_commits`, `pool_full`, `slot_not_free`, `branch_checked_out`, `main_worktree`, `base_unset`, `start_point_conflict`, `anchor_conflict`, `precondition_failed`, `hook_rejected`, `hook_failed` for `post-create` inside `assign` or standalone `hook run`, retryable `resource_locked`, retryable `plan_changed`) |
| 6 | `hook_unapproved` | A project hook the command could run has not been approved; nothing changed |
| 7 | `incomplete` | Target state was reached, but an attachment did not complete (`hook_failed` on mutating `post-*` hooks other than `assign` `post-create`, `submodules_incomplete`, or `git_failed` when `park` kept a branch that moved); `meta.complete` is `false` and `data` holds the result |

Run `git-slot schema errors` for the complete list of error codes, exit classes, and `retryable` flags. Exit codes are never renumbered.

## JSON envelope

Off a terminal, commands print one JSON object on stdout and nothing on stderr by default. Passing `--json` requests the same envelope at a terminal, passing `--pretty` alone selects human text even off a terminal, and combining `--json` with `--pretty` fails with exit code 2 (`usage`). Commands whose schema sets `"output": "text"`, namely `shell-init`, print raw text for `eval` on stdout and write errors to stderr with empty stdout unless `--json` is passed.

Success envelope example:

```json
{
  "ok": true,
  "v": 1,
  "data": {
    "slot": 1,
    "slot_id": "slot-01",
    "path": "/path/to/repo.slots/slot-01",
    "branch": "feat/login",
    "head": "60e2232e09d6dcffbcae6a129f73864fc376bfe7",
    "created_slot": false,
    "created_branch": true,
    "start_point": {
      "ref": "refs/remotes/origin/main",
      "sha": "60e2232e09d6dcffbcae6a129f73864fc376bfe7",
      "source": "remote"
    },
    "submodules": [],
    "submodules_initialized": [],
    "submodules_uninitialized": [],
    "changed": true,
    "dry_run": false
  },
  "meta": {
    "command": "assign",
    "as_of": "2026-11-17T12:55:04Z",
    "complete": true
  },
  "warnings": []
}
```

Error envelope example:

```json
{
  "ok": false,
  "v": 1,
  "error": {
    "code": "hook_unapproved",
    "message": "1 project hook(s) this command can run are not approved; read each command, then approve its digest",
    "retryable": false,
    "hint": "`git-slot hook ls` shows every hook with its command; --no-hooks runs the command without any hook",
    "next_action": "git-slot hook approve --confirm 5825fab8a91c0d2e3f4a5b6c7d8e9f0123456789abcdef0123456789abcdef01",
    "details": {
      "unapproved": [
        {
          "phase": "post-create",
          "name": "deps",
          "command": "make deps",
          "digest": "5825fab8a91c0d2e3f4a5b6c7d8e9f0123456789abcdef0123456789abcdef01"
        }
      ],
      "approvals_file": "/Users/you/.git-slot/approvals.json"
    }
  },
  "changed": false,
  "exit": 6,
  "meta": {
    "command": "assign",
    "as_of": "2026-11-17T12:55:04Z",
    "complete": true
  },
  "warnings": []
}
```

- Branch on `error.code` and the exit status, never on `error.message`.
- `error.hint`, `error.next_action`, and `error.details` are optional and appear when applicable. Inspect any suggested `error.next_action` command before running it, especially approval or destructive commands.
- `ls` includes `total` and `truncated` alongside `items`; `hook ls` returns `items` and `total`.
- `meta.trace_id` echoes `GIT_SLOT_TRACE_ID`, else `AGENT_TRACE_ID`.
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
- **Pre-flight check.** Before running hooks or making its first write, a command checks every project hook across every phase it could run. Any unapproved hook stops execution with exit code 6, `hook_unapproved`, and `details.unapproved[]`.
- **Execution contract.** Each hook runs as `/bin/sh -c <command>` in its own process session with eight environment variables: `GIT_SLOT_EVENT`, `GIT_SLOT_PHASE`, `GIT_SLOT_ID`, `GIT_SLOT_PATH`, `GIT_SLOT_MAIN`, `GIT_SLOT_BRANCH`, `GIT_SLOT_SUBMODULES_INITIALIZED`, and `GIT_SLOT_SUBMODULES_UNINITIALIZED`. Execution shares `--timeout` on `assign` and `park`, defaulting to `2m`, and uses a fixed 2-minute bound on `remove` and `hook run`.
- **Mutating commands versus `hook run`.** During `assign`, `park`, and `remove`, `pre-*` hooks receive the dry-run plan as JSON on stdin while no lock is held. If the slot or origin changes before `git-slot` acquires the write lock, the command aborts with retryable `plan_changed` and exit code 5. `post-*` hooks receive the applied result, or the newly created slot's data for `post-create`. Standalone `git-slot hook run <phase> <slot>` does not apply the planned slot operation or run a write-lock check: `git-slot` prepares the stdin payload (current slot data for `pre-create` and `post-create`, or the dry-run plan for `pre-*` and dry-run result for `post-*` on `assign`, `park`, and `remove`) and runs the configured hooks, which may themselves modify git or the filesystem.
- **Failures and logs.** A failing `pre-*` hook exits 5 with `hook_rejected` before `git-slot` runs the planned slot mutation, though the hook itself may have side effects. A failing `post-*` hook after a mutating command reached its target exits 7 with `hook_failed`, with two exit-5 `hook_failed` exceptions: a failing `post-create` hook inside `assign`, which leaves the new slot `free`, and any failing `post-*` hook under standalone `hook run`. Hook stdout and stderr go to `<state-dir>/logs/<command>-<UTC time>-*.log`, reported in `meta.log_path`. `git-slot` never prunes old hook logs; clean them with `find ~/.git-slot/logs -name '*.log' -mtime +30 -delete`.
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

Run `git-slot tui`, or bare `git-slot` at an interactive terminal without `--json` or `--no-input`, to manage the pool interactively:

| Key | Action |
| --- | --- |
| `up`/`k`, `down`/`j` | Move selection |
| `enter`/`c` | Change into the selected slot through `slot` and quit |
| `a` | Assign a branch by typing its name, then press `enter` to run or `esc` to cancel |
| `p` | Park the selected slot after verifying clean, delivered work |
| `D` | Abandon the selected slot after typing its slot id (`3` or `slot-03`) to confirm |
| `x` | Remove the selected slot after typing its slot id (`3` or `slot-03`) to confirm |
| `r` | Refresh slot state |
| `q`/`esc` | Quit; refused while an action runs, where `ctrl+c` aborts |

The TUI calls the same `ls`, `assign`, `park`, and `remove` verbs as the CLI. Explicit `git-slot tui` requires a terminal and rejects `--json` and `--no-input` with `tty_required` and exit code 2. Bare `git-slot` falls back to missing-command `usage` with exit code 2 whenever stdout is not a terminal or `--json` or `--no-input` is set.

## Development

Core Go checks require Go 1.27 and git, plus a C toolchain when running with Go's `-race` detector:

```sh
test -z "$(gofmt -l .)" && go vet ./... && go test ./...
go test -race ./...
```

Running the contract test-family runner also requires Bash and `-race`:

```sh
bash scripts/check-families.sh
```

The full release gate builds `./bin/git-slot` and runs the black-box CLI contract verifier, which requires the local `agent-cli-design` skill script at `~/.agents/skills/agent-cli-design/scripts/verify-cli-contract.sh`, `perl`, `python3`, and Bash 4.4+ on `PATH` (for empty-array expansion under `set -u`; verified on Bash 5.3, macOS default Bash 3.2 fails):

```sh
make gate
# Or run the black-box verifier directly after building bin/git-slot:
make build && bash ~/.agents/skills/agent-cli-design/scripts/verify-cli-contract.sh --profile tests/git-slot.env bin/git-slot
```

`tests/git-slot.env` defines the black-box contract profile using local bare origins and throwaway state directories. `docs/invariants.md` maps invariants I1-I7 and exit codes `0..7` to the Go tests that prove them. `docs/agent-cli-audit.md` records the R1-R8 agent CLI self-check. `CLAUDE.md` documents the repository layout, forbidden concepts, and contribution rules.

## License

MIT. See [LICENSE](LICENSE).

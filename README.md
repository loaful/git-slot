# git-slot

`git-slot` manages a pool of reusable git worktrees (slots) beside a repository in `<repo>.slots/slot-NN` and assigns one slot per branch. Reusing existing directories keeps gitignored build outputs and dependency caches warm across branch switches without maintaining a list of ecosystem folders. Humans and coding agents call the same commands, backed by pre-I/O input checks, explicit `--confirm <target>` gates on destructive verbs, and a versioned JSON envelope off a terminal.

## Quick start

Requires Go 1.27 (with `$(go env GOPATH)/bin` or `$GOBIN` on `PATH`) and git.

```sh
go install github.com/loaful/git-slot/cmd/git-slot@latest
eval "$(git-slot shell-init zsh)"   # bash also works; fish: git-slot shell-init fish | source

# Create or reuse a slot, branch feat/login --no-track, and cd into it.
slot assign feat/login

# Inspect derived pool state.
slot ls

# Verify clean, delivered work, delete the local branch, and free the slot.
slot park feat/login
```

For coding agents, run off a terminal or pass `--json`, and install the binary's matching skill file:

```sh
git-slot assign feat/login --no-cd --json
git-slot skill install
```

### Build from source and state locations

```sh
make install                 # builds ~/.local/bin/git-slot
make install PREFIX=/usr/local
make build                   # builds ./bin/git-slot
```

- User state lives in `~/.git-slot` (or `$GIT_SLOT_STATE_DIR`): `config.toml`, `approvals.json`, `logs/`, and crash dumps.
- Repository state lives in `<repo>.slots/slot-NN` (worktrees) and `<git-common-dir>/git-slot/locks` (flock files).

## Slot lifecycle and design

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

### Warm pool and size cap

Slot `0` is the main worktree (`git-slot path 0`). `git-slot` never assigns, parks, or removes slot `0`. Linked slots `1..N` stay on disk across branches. Every switch passes `--no-overwrite-ignore`, and `park --discard` cleans with `git clean -fd` (never `-x`), so gitignored caches survive every transition.

Setting `max_slots = K` caps pool creation at `K` slots. Once `K` slots exist and none is `free`, `assign` returns `pool_full` (exit 5). Omitting `max_slots` or setting it to `0` lets the pool grow on demand.

### Derived state and mutual exclusion

`git-slot` stores no slot database or JSON metadata file. On every call, `ls` derives each slot's state directly from git and slot locks: `busy`, `free`, `attached` (including a user-detached HEAD marked `detached_by_user: true`), or `broken` (with a `next_action` repair command per problem). A submodule clone a cancelled `assign` stopped before its fetch ended (HEAD still git clone's `refs/heads/.invalid` placeholder, no ref, nothing staged) is reported as `interrupted_clone`: it keeps a free slot `free`, and the next `assign` that takes the slot finishes the clone (in an attached slot, `assign <branch>` does). Any other submodule whose HEAD names no commit (an orphan branch, or a store that keeps refs or staged files) is `unborn_head`, and `git-slot` leaves it alone: `assign` refuses to move it (`precondition_failed`), and `park` and `remove` refuse the broken slot (`slot_not_free`).

Concurrency uses non-blocking `flock` locks in `<git-common-dir>/git-slot/locks`, acquired strictly in order `pool.lock` then `slot-NN.lock` and polled up to `--wait` (default `10s`) before returning retryable `resource_locked`. Dry runs open existing lock files read-only and create none. Each slot also holds git's worktree lock (`git-slot:free` or `git-slot:attached lease=<32 hex>`), blocking external `git worktree remove` calls.

### Leases: release exactly what you acquired

Each time `assign` attaches a free or new slot it mints a 128-bit `lease` for that occupancy and writes it into the attached mark. `assign` returns it in `data.lease` (with `data.attached: true`), every rerun for the same occupancy returns the same lease, and `ls` shows it (`--fields slot,state,lease`). The lease survives branch switches and a user-detached HEAD inside the slot, and ends when the slot is released; a reassignment, or a `remove` and recreate, always mints a new one. A dry run never mints one.

`park <slot> --lease <lease>` compares the lease with the slot's mark under the slot lock before any fetch, hook, or write, and again after the `pre-park` hooks. A slot that was released, reassigned, recreated, or is free returns `lease_mismatch` (exit 5) with nothing changed and no `post-park` hook; a slot under the lease that is too broken to release returns `slot_broken` (exit 5). Neither a slot id nor a branch name proves an occupancy: the same slot, path, and branch can be handed to a successor. A mark written before leases existed carries none and can only be parked without `--lease`.

`assign <branch> --new-branch` creates the branch or refuses `branch_exists` (exit 5, nothing changed) when a local branch, origin's namesake, or a worktree holding it exists. It checks before any slot, checkout, mark, or hook, and again under the locks. Because the branch is new, it does not ask any submodule's origin for it (no `ls-remote` per submodule): each submodule's branch starts at the commit its parent records, unless that submodule already has a local branch of that name.

`assign` reports `data.attached` and `park` reports `data.released`, each true only once the slot's mark is committed. Any error after the slot changed (exit 1, 5, or 7) still returns `data`, so a caller can tell whether the slot is held. `version --json` lists `capabilities` (`lease_fence`, `exclusive_assign`, `committed_phase`, `exact_delivery`, `local_release`); gate on those, not on the version string.

### Branch selection and submodules

`assign <branch>` returns the slot already holding `<branch>` with `changed: false`, else picks the lowest `free` slot, else creates a new slot. A new branch starts from the existing local branch, else `origin/<branch>`, else `--from <rev>`, else origin's freshly fetched default tip (falling back offline to local `origin/HEAD` with warning `stale_base_source`).

On `assign`, `git-slot` materializes every active submodule enabled by slot 0's config (nested submodules included). It reattaches the slot's existing module store if present, else hardlink-clones slot 0's store without git `alternates` so slots stay independent, else clones from `origin`.

`git-slot` puts the parent and every initialized submodule on the same local branch (`--no-track`, never tracking `origin/<default>`). Each submodule branch must contain the parent's gitlink commit: kept if it already contains it, fast-forwarded if behind, or refused with `anchor_conflict` if diverged. If an active submodule has no local store and an absent or empty checkout directory and its clone command fails, `assign` skips it (`state: "uninitialized"`, `skipped: true`, exit 0). Any other clone or heal failure leaves the slot attached and exits 7 so rerunning `assign` retries.

Human text output stays quiet about clean submodules sitting at their gitlink. JSON output lists every declared submodule on `assign`, and `ls` reports moved or dirty submodules separately from pool problems.

### Delivery safety, abandon, and removal

Every git invocation passes an allowlist and hard denylist in `internal/gitx` that bans `reset --hard`, `checkout`/`switch -f`, `branch -d`/`-D`, `worktree remove --force`, `submodule deinit`, and `stash`.

- **Deliver (`park <slot|branch>`).** `park` does not push or merge. It fetches origin's default tip when reachable (or falls back offline to local `origin/HEAD` with `stale_base_source`), then verifies every initialized member is clean and delivered (reachable from `origin`, inside the release commit, or squash-merged byte for byte: exactly one merge base with the release commit, a non-empty net change since it, and the identical entry (mode and content, or absence) at every path that change touched; whitespace counts, a directory is not a file's absence, and no attribute, merge driver, replace ref, or graft is read, nor a partial clone's missing object fetched, with each submodule's release commit also proven on its `origin`). It detaches parent and submodules at the release tip and deletes local branches with compare-and-swap `git update-ref -d <ref> <proven-tip>` so a branch that moved concurrently stays intact (exiting 7 with `changed: true`). A submodule dropped by origin's default tip keeps its directory and appears in `ls` as `orphan_dir`. In a repository with no `origin` remote configured, the release commit is the tip of the branch slot 0 has checked out (`start_point.source: slot0`; a detached or unborn slot 0 is `base_unset`): only that commit counts as delivery (contained, or by the exact rule; a leftover tracking ref proves nothing), every branch ref is kept, and a slot 0 branch that moves back while park runs switches the slot back with `plan_changed`. A configured origin that does not answer keeps the offline rule above. A slot whose branch was changed with plain git (which leaves the submodules on the old branch, so `ls` shows it `broken` until `assign <branch>` runs) is released by the same rules, provided each submodule is at the commit the parent records and keeps no commit on a branch it left that no origin has. A refusal is one line naming what is in the way; `error.details` lists the members.
- **Abandon (`park <slot|branch> --discard --confirm <slot>`).** Drops tracked and untracked changes plus unpushed commits while preserving ignored files. It can also release a slot that is `broken` by `gitlink_not_in_branch`.
- **Remove (`remove <slot> --confirm <slot>`).** Deletes a `free` slot, its submodules, its orphan directories, and its ignored files (including build caches) only after proving nothing unique exists in any submodule checkout, module store, or uncloned submodule directory.

## How git-slot compares

| Dimension | `git-slot` | Plain `git worktree` | Worktrunk (`wt`) |
| --- | --- | --- | --- |
| Directory layout | Warm pool in `<repo>.slots/slot-NN` | One path per worktree | One directory per branch (`<repo>.<branch>`) |
| Build cache reuse | Reuses slots in place; keeps ignored files | Cold directory per worktree | `wt step copy-ignored` (reflinks) and lifecycle hooks |
| Pool cap | Optional `max_slots` (`pool_full`, exit 5) | None | None |
| Submodules | Same branch across members, hardlink seeding, gitlink baseline | Manual `git submodule update` | Standard git worktree behavior |
| State and locking | Derived state, zero sidecar file, `flock` and worktree lock | Git worktree admin metadata | Git metadata plus config and markers |
| Delivery safety | Exact-entry squash check, CAS ref delete, `--confirm` | Manual checks | Built-in merge workflow and removal checks |
| Project hooks | Stdin JSON plan/result, SHA-256 approval, `plan_changed` guard | Raw git hooks | Lifecycle hooks with per-project approval |
| Agent contract | Shared v1 JSON envelope, exit codes `0..7`, offline `schema`, embedded `SKILL.md` | `worktree list --porcelain -z` | JSON on selected commands, skill docs, `--no-cd` |
| Forge and LLM workflows | None by design (decoupled via hooks) | None | Built-in `wt merge`, aliases, LLM commits |

### When not to use git-slot

- Your repository is small, cold builds are fast, and you have no submodules. Plain `git worktree add` has fewer concepts.
- You want directories named after branches, or built-in merge workflows, aliases, and LLM commit generation. Worktrunk fits that workflow better.
- Your repository has neither an `origin` remote nor local `refs/remotes/origin/HEAD`. `git-slot` has no `remote` or `base` config key; without either, `assign` requires `--from <rev>` when no local or cached branch exists, and `park` returns `base_unset`.

## Commands

Run `git-slot schema` for the full offline command specification, or `git-slot <command> --help` for guardrails and examples.

| Command | Summary | Example |
| --- | --- | --- |
| `assign <branch> [--from <rev>] [--slot <slot>] [--new-branch] [--dry-run] [--wait <duration>] [--timeout <duration>] [--no-cd] [--no-hooks]` | Assign a branch to its existing slot (`changed: false`), the lowest `free` slot, or a new slot; returns the occupancy's `lease` | `git-slot assign feat/login --new-branch` |
| `park <slot\|branch> [--discard] [--confirm <slot>] [--lease <lease>] [--dry-run] [--wait <duration>] [--timeout <duration>] [--no-hooks]` | Release a slot to `free` after delivery verification, or abandon it with `--discard --confirm <slot>`; `--lease` releases only that occupancy | `git-slot park 3 --lease <lease>` |
| `ls [--changes] [--fields <fields>] [--limit <n>]` | List slots (default limit 20) with derived state, branch, head, path, and problems | `git-slot ls --fields id,state,branch --json` |
| `path <slot\|branch\|0>` | Print the directory of slot `0`, a slot (`3`, `slot-03`), or a branch | `cd "$(git-slot path 3 --pretty)"` |
| `remove <slot> [--confirm <slot>] [--dry-run] [--no-hooks]` | Delete a `free` slot and its build caches after safety proofs (`--confirm <slot>` required unless `--dry-run`) | `git-slot remove 3 --confirm 3` |
| `hook ls` | List configured hooks with phase, source, command, digest, and approval status | `git-slot hook ls` |
| `hook run <phase> <slot>` | Run one phase's hooks against a slot using dry-run/current payload; `git-slot` changes nothing itself | `git-slot hook run post-create 3` |
| `hook approve --confirm <digest>` | Approve one project hook by its 64-hex SHA-256 digest from `hook ls` | `git-slot hook approve --confirm <digest>` |
| `tui` (or bare `git-slot` at a TTY) | Interactively browse, cd, assign, park, abandon, or remove slots | `git-slot` |
| `shell-init <bash\|zsh\|fish>` | Print the `slot` shell wrapper function | `eval "$(git-slot shell-init zsh)"` |
| `schema [target]` | Print offline JSON schema for commands, flags, input kinds, and exit codes (`schema errors`, `schema skill.install`) | `git-slot schema errors` |
| `skill show` (default for `skill`) | Print the embedded `SKILL.md` | `git-slot skill show --pretty` |
| `skill install [--dir <path>] [--dry-run]` | Install `SKILL.md` to `<dir>/git-slot`, skills-switch catalog (`~/.agents/resources/skills/local/shared/git-slot`) if present, else `~/.agents/skills/git-slot` (plus `~/.claude/skills/git-slot` when present) | `git-slot skill install --dry-run` |
| `version` | Print the build version and, in JSON, the `capabilities` this build keeps | `git-slot version --json` |

### Global flags

Global flags work anywhere before `--`:

- `-C <path>`: run as if started in `<path>` (like `git -C`).
- `--json`: print one JSON envelope on stdout even at a terminal (overrides `shell-init` raw text; mutually exclusive with `--pretty`).
- `--pretty`: print human text on stdout and diagnostics on stderr even off a terminal (mutually exclusive with `--json`).
- `--no-input`: forbid interactive UI; explicit `tui` exits 2 (`tty_required`) and bare `git-slot` exits 2 (`usage`).
- `-h`, `--help`: show command help.
- `-y`, `--yes`: accepted and ignored; never confirms a destructive action.

## Shell integration

A child process cannot change its parent shell's working directory. `shell-init` prints a `slot` wrapper function without editing your rc files:

```sh
eval "$(git-slot shell-init zsh)"      # ~/.zshrc
eval "$(git-slot shell-init bash)"     # ~/.bashrc
git-slot shell-init fish | source      # ~/.config/fish/config.fish
```

`slot cd <slot|branch|0>` changes directly into that slot. Any other `slot ...` sets `GIT_SLOT_CD_FILE` for that invocation, runs `git-slot ...`, changes into the directory written there (after `assign` or a TUI pick), and returns `git-slot`'s exit code. Pass `--no-cd` to stay in the current directory.

## TUI

Run `git-slot` (or `git-slot tui`) at an interactive terminal to manage the pool. Every action runs the same CLI verbs underneath (`ls`, `assign`, `park`, `remove`). Off a terminal, or with `--json` or `--no-input`, explicit `tui` fails with `tty_required` (exit 2) and bare `git-slot` fails with `usage` (exit 2).

| Key | Action |
| --- | --- |
| `up`/`k`, `down`/`j` | Move selection |
| `enter`/`c` | Change into the selected slot (via `slot`) and quit |
| `a` | Assign a branch (`enter` to run, `esc` to cancel) |
| `p` | Deliver and park the selected slot |
| `D` | Abandon the selected slot (type its slot id, e.g. `3` or `slot-03`, to confirm) |
| `x` | Remove the selected `free` slot (type its slot id to confirm) |
| `r` | Refresh slot state |
| `q`/`esc` | Quit (blocked while an action runs; use `ctrl+c` to abort) |

## Configuration and hooks

`git-slot` reads `<repo>/.config/git-slot.toml` (project) and `$GIT_SLOT_STATE_DIR/config.toml` (user). Both files accept only `max_slots` (project overrides user) and the 8 hook phases (`pre-create`, `post-create`, `pre-assign`, `post-assign`, `pre-park`, `post-park`, `pre-remove`, `post-remove`). Unknown top-level keys exit 2 (`unknown_config_key`).

```toml
max_slots = 4
pre-park = "./scripts/check-release.sh"   # single hook named after the phase

[post-create]
deps = "make deps"                        # named hooks run in lexical order
```

- **Approval.** User hooks need no approval and run before project hooks. Every project hook requires `git-slot hook approve --confirm <digest>`, where the digest is SHA-256 over the resolved git common directory, phase, hook name, and command text. Editing a command creates a new digest. Any unapproved project hook stops a mutating command pre-flight with exit 6 (`hook_unapproved`) before the first write.
- **Execution.** Hooks run as `/bin/sh -c <command>` in their own process session with eight env vars: `GIT_SLOT_EVENT`, `GIT_SLOT_PHASE`, `GIT_SLOT_ID`, `GIT_SLOT_PATH`, `GIT_SLOT_MAIN`, `GIT_SLOT_BRANCH`, `GIT_SLOT_SUBMODULES_INITIALIZED`, and `GIT_SLOT_SUBMODULES_UNINITIALIZED`. Execution shares `--timeout` (default `2m`) on `assign` and `park`, and uses a fixed `2m` bound on `remove` and `hook run`.
- **Stdin plan and race guard.** During `assign`, `park`, and `remove`, `pre-*` hooks read the JSON dry-run plan on stdin while no lock is held. If the slot or origin changes before `git-slot` acquires the write lock, the command aborts with retryable `plan_changed` (exit 5). `post-*` hooks read the applied result (or the created slot's data for `post-create`). Standalone `hook run <phase> <slot>` feeds the dry-run payload (or current slot data for `create` phases) without running the slot mutation.
- **Failure codes and logs.** A failing `pre-*` hook exits 5 (`hook_rejected`). A failing `post-*` hook after mutation exits 7 (`hook_failed`), except `post-create` inside `assign` (leaves the new slot `free`, exits 5) and standalone `hook run` (exits 5). `git-slot` writes hook output to `<state-dir>/logs/<command>-<UTC time>-*.log` (`meta.log_path`), never stdout or stderr. `git-slot` does not prune old logs; clean them with `find ~/.git-slot/logs -name '*.log' -mtime +30 -delete`.
- **Bypassing hooks.** `--no-hooks` skips all hooks and approval checks. `--dry-run` runs no hooks.

## Agent contract

### Streams and JSON envelope

Off a terminal, or with `--json`, commands print one v1 JSON object on stdout and nothing on stderr. Commands whose schema sets `"output": "text"` (`shell-init`) print raw text on stdout and write errors to stderr unless `--json` is passed. Combining `--json` and `--pretty` exits 2 (`usage`).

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

Error envelope:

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

- Branch on `error.code` and exit status, never on `error.message`.
- Inspect any suggested `error.next_action` before running it, especially approval or destructive commands.
- `meta.trace_id` echoes `GIT_SLOT_TRACE_ID`, else `AGENT_TRACE_ID`.
- Envelope fields are additive only. `git-slot schema` runs offline with no repository, config, `HOME`, or network.

### Exit codes

Exit codes are fixed and never renumbered. Run `git-slot schema errors` for every error code and its `retryable` flag.

| Exit | Class | Meaning |
| --- | --- | --- |
| 0 | `ok` | Success, `--dry-run` preview, or idempotent no-op (`changed: false`) |
| 1 | `runtime` | Runtime failure (`git_failed`, `internal`, `cancelled`) or incomplete rollback (`rollback_incomplete`) |
| 2 | `usage` | Bad arguments, invalid config, malformed or hostile input, missing TTY for `tui`, or missing or mismatched `--confirm` |
| 3 | `auth` | `origin` refused authentication (`remote_auth`) |
| 4 | `not_found` | Named slot, branch, directory, or digest does not exist |
| 5 | `conflict` | Refusal or failed precondition (dirty, unpushed, pool full, locked, anchor conflict, `pre-*` rejection, `plan_changed`, `lease_mismatch`, `slot_broken`, `branch_exists`) |
| 6 | `hook_unapproved` | Unapproved project hook blocked the command before any write |
| 7 | `incomplete` | Target state reached, but a post-hook, submodule clone or heal, or CAS branch delete did not finish (`meta.complete: false`, `data` populated) |

## Development

Core checks require Go 1.27, git, and a C toolchain for `-race`:

```sh
test -z "$(gofmt -l .)" && go vet ./... && go test -race ./...
bash scripts/check-families.sh
```

The full release gate builds `./bin/git-slot` and runs the black-box CLI contract verifier (`~/.agents/skills/agent-cli-design/scripts/verify-cli-contract.sh`), which also requires `perl`, `python3`, and Bash 4.4+ on `PATH` (macOS default Bash 3.2 fails):

```sh
make gate
```

Repository documentation:

- [AGENTS.md](AGENTS.md) (symlinked at [CLAUDE.md](CLAUDE.md)): contributor and agent architecture rules, invariants, and verb checklist.
- [docs/invariants.md](docs/invariants.md): mapping from invariants I1-I7 and exit codes `0..7` to Go tests and known coverage gaps.
- [docs/agent-cli-audit.md](docs/agent-cli-audit.md): R1-R8 agent CLI self-check.
- [tests/git-slot.env](tests/git-slot.env): black-box contract profile.

## License

MIT. See [LICENSE](LICENSE).

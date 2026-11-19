# git-slot

`git-slot` keeps a pool of warm git worktrees (slots) beside a repository and hands one to each branch. A slot is reused rather than recreated, so gitignored build caches (`build/`, `local.properties`, a dependency cache) survive from one branch to the next. It is built for coding agents as much as for people: off a terminal every command prints one JSON envelope, inputs are validated before any I/O, and destructive commands need `--confirm <target>`.

## Install

```sh
make install                 # go build -o ~/.local/bin/git-slot ./cmd/git-slot
make install PREFIX=/usr/local
make build                   # bin/git-slot, for development
```

Requires Go 1.27 and git. The binary plus its state directory (`~/.git-slot`, or `$GIT_SLOT_STATE_DIR`) is its whole footprint.

## The slot model

Slot 0 is the repository's main worktree; slots 1..N are linked worktrees in `<repo>.slots/slot-NN`. git-slot keeps no state file: `ls` derives each slot's state on every call from git and the slot locks. A slot is `busy` (another git-slot process holds its lock), `free` (detached, clean, marked `git-slot:free` in git's own worktree lock), `attached` (holds a branch, or its user detached HEAD inside it), or `broken` (each problem names the command that fixes it). `assign` puts a branch in the slot that already holds it, else the lowest free slot, else a new one (up to `max_slots`). The parent and every submodule that slot 0's config activates are put on the same local branch, never tracking an upstream. A submodule that has no copy in the slot or slot 0 and whose origin refuses or cannot be reached is skipped: `assign` still exits 0 and lists it as `uninitialized` with `skipped: true`, and `ls` and `park` ignore it. The commit the parent records for each submodule (its gitlink) is the baseline everywhere: `assign`, `park`, `ls`, and the TUI say nothing about a submodule at its gitlink and clean, and name one whose HEAD moved away from it or that has changes (`ls` puts those in `submodules[]`). `park` releases the slot again: every member detaches at origin's freshly fetched default tip, the branch is deleted, and the slot is free. Because every slot carries a git worktree lock, `git worktree remove` and other tools refuse to delete one; `git-slot remove` deletes only a free slot.

## Commands

Every command and flag is described by `git-slot schema`; `git-slot <command> --help` shows usage, guardrails, and examples.

| Command | What it does | Example |
| --- | --- | --- |
| `assign <branch> [--from <rev>] [--slot <slot>] [--dry-run] [--wait <d>] [--timeout <d>] [--no-cd] [--no-hooks]` | give a branch a slot (idempotent: the slot already holding it returns `changed: false`) | `git-slot assign feat/login` |
| `park <slot\|branch> [--discard --confirm <slot>] [--dry-run] [--wait <d>] [--timeout <d>] [--no-hooks]` | release a slot: deliver (refuses unless every member is clean and its commits reached origin, merged or squash-merged) or abandon with `--discard` | `git-slot park feat/login` |
| `ls [--changes] [--fields f1,f2] [--limit N]` | list slots with derived state, branch, head, path, and problems | `git-slot ls --fields id,state,branch --json` |
| `path <slot\|branch\|0>` | print a slot's directory | `cd "$(git-slot path 3 --pretty)"` |
| `remove <slot> --confirm <slot> [--dry-run] [--no-hooks]` | delete a free slot, its submodules, and its orphan dirs, once it has proven that nothing in them exists only there | `git-slot remove 3 --confirm 3` |
| `hook ls` | list configured hooks with source, digest, and approval | `git-slot hook ls` |
| `hook run <phase> <slot>` | run one phase's hooks against a slot, fed that phase's dry-run plan | `git-slot hook run post-create 3` |
| `hook approve --confirm <digest>` | approve one project hook | `git-slot hook approve --confirm <digest>` |
| `tui` (or bare `git-slot` at a terminal) | browse the pool; cd into, assign, park, or remove a slot | `git-slot` |
| `shell-init <bash\|zsh\|fish>` | print the `slot` shell function | `eval "$(git-slot shell-init zsh)"` |
| `schema [verb\|group\|errors]` | describe every command, flag, input kind, and exit code; needs no repo, config, HOME, or network | `git-slot schema errors` |
| `skill [show\|install [--dir <path>] [--dry-run]]` | print or install the embedded SKILL.md: into `<dir>/git-slot` with `--dir`; else into skills-switch's catalog `~/.agents/resources/skills/local/shared/git-slot` when that exists (`next_action` is the `skills-switch ... skills enable` command, which install never runs); else `~/.agents/skills/git-slot`, plus `~/.claude/skills/git-slot` when `~/.claude/skills` exists | `git-slot skill install --dry-run` |
| `version` | print the build version | `git-slot version --json` |

Global flags go anywhere before `--`: `-C <dir>` (run as if started there), `--json`, `--pretty` (human text even off a terminal), `--no-input` (never prompt or open the TUI), `-h/--help`, and `-y/--yes`, which is accepted and ignored: it never confirms anything.

## Exit codes

| Exit | Name | Meaning |
| --- | --- | --- |
| 0 | ok | success, a preview (`--dry-run`), or an idempotent no-op (`changed: false`) |
| 1 | runtime | runtime failure (`git_failed`, `internal`, `cancelled`), or a rollback that did not complete (`rollback_incomplete`) |
| 2 | usage | bad arguments, a hostile or malformed id, or a destructive verb without `--confirm` |
| 3 | auth | origin refused authentication (`remote_auth`) |
| 4 | not_found | the slot, branch, directory, or digest does not exist |
| 5 | conflict | a refusal or failed precondition: `dirty`, `unpushed_commits`, `pool_full`, `slot_not_free`, `resource_locked` (retryable), `hook_rejected`, `plan_changed` (retryable), ... |
| 6 | hook_unapproved | a project hook the command could run has not been approved; nothing changed |
| 7 | incomplete | the target state was reached, but an attachment did not complete (`hook_failed`, `submodules_incomplete` for a clone or heal that failed other than an inaccessible submodule, or `git_failed` when park released the slot but kept a branch that moved); `meta.complete` is `false` and `data` holds the result |

`git-slot schema errors` is the full table of error codes, their exit codes, and whether each is retryable. Codes are never renumbered.

## JSON envelope

Off a terminal, or with `--json`, every command prints exactly one JSON value on stdout and nothing on stderr:

```json
{"ok":true,"v":1,"data":{"slot":1,"slot_id":"slot-01","branch":"feat-a","changed":true,"dry_run":false,"...":"..."},"meta":{"command":"assign","as_of":"2026-11-17T12:55:04Z","complete":true},"warnings":[]}
{"ok":false,"v":1,"error":{"code":"hook_unapproved","message":"...","retryable":false,"hint":"...","next_action":"git-slot hook approve --confirm 5825fab8...","details":{"unapproved":[...]}},"changed":false,"exit":6,"meta":{...},"warnings":[]}
```

Branch on `error.code` and the exit status, never on `message`; `error.next_action` is the exact command that moves forward. Lists carry `total` and `truncated`. `meta.trace_id` echoes `GIT_SLOT_TRACE_ID` (else `AGENT_TRACE_ID`). The one exception is a command whose schema says `"output": "text"` (`shell-init`, whose output is meant for `eval`): it prints raw text, and on failure leaves stdout empty and writes the diagnostic to stderr, unless `--json` is given. Fields are only ever added, never renamed or removed.

## Hooks and approval

Hooks run around four events: `pre-create`/`post-create` (assign makes a new slot), `pre-assign`/`post-assign`, `pre-park`/`post-park`, and `pre-remove`/`post-remove`. They come from two TOML files, which accept only `max_slots` and the eight phase tables:

```toml
# <repo>/.config/git-slot.toml (project) or $GIT_SLOT_STATE_DIR/config.toml (user)
max_slots = 4
pre-park = "./scripts/check-release.sh"        # one hook named after the phase
[post-create]
deps = "make deps"                             # named hooks, run in name order
```

- User hooks need no approval and run first. A project hook runs only after `git-slot hook approve --confirm <digest>`, where the digest is SHA-256 over the repository, phase, name, and command text, so editing a command needs a new approval. Approvals live in `<state-dir>/approvals.json`.
- Before its first write, a command checks every project hook of every phase it could run; one unapproved hook stops it with `hook_unapproved` (exit 6) and `details.unapproved[]`.
- Each hook runs as `/bin/sh -c <command>` in its own session, with the plan (`pre-*`, what `--dry-run` reports) or the result (`post-*`) as JSON on stdin and `GIT_SLOT_EVENT`, `GIT_SLOT_PHASE`, `GIT_SLOT_ID`, `GIT_SLOT_PATH`, `GIT_SLOT_MAIN`, `GIT_SLOT_BRANCH`, `GIT_SLOT_SUBMODULES_INITIALIZED`, and `GIT_SLOT_SUBMODULES_UNINITIALIZED` in its environment. It runs within the command's time bound: `--timeout` for `assign` and `park` (default 2m), a fixed 2 minutes for `remove` and `hook run`.
- A `pre-*` hook approves the whole plan it reads on stdin, origin's commits included: when anything in it differs under the command's lock (another process moved the slot, or origin's default branch moved), the command stops with `plan_changed` (exit 5, retryable) before its first write.
- A failing `pre-*` hook stops the command before its first write (`hook_rejected`, exit 5). A failing `post-*` hook after the command reached its target is `hook_failed` (exit 7); a failing `post-create` inside assign leaves the new slot free and exits 5.
- Hook output never reaches git-slot's stdout or stderr: it goes to `<state-dir>/logs/<command>-<UTC time>-*.log`, named in `meta.log_path`. git-slot never prunes these logs; delete old ones yourself (`find ~/.git-slot/logs -name '*.log' -mtime +30 -delete`).
- `--no-hooks` runs no hook and skips approval; `--dry-run` runs no hook. git-slot reads no other tool's configuration or environment: downstream policy (refusing `remove` in an unattended run, say) belongs in a `pre-*` hook that reads the stdin plan.

## Shell integration

A program cannot change its parent shell's directory, so `shell-init` prints a `slot` function for bash, zsh, or fish:

```sh
eval "$(git-slot shell-init zsh)"      # in ~/.zshrc; git-slot never edits rc files
git-slot shell-init fish | source      # in config.fish
```

`slot cd <slot|branch|0>` changes into that slot. Any other `slot ...` runs `git-slot ...` with `GIT_SLOT_CD_FILE` set for that one command, then changes into the directory the command left there (`slot assign feat/x` lands in the slot; the TUI hands over the slot you chose) and returns git-slot's exit code. `--no-cd` keeps the shell where it is.

## TUI keys

| Key | Action |
| --- | --- |
| `up`/`k`, `down`/`j` | move |
| `enter`/`c` | cd into the selected slot (through the `slot` function) and quit |
| `a` | assign: type a branch, `enter` to run, `esc` to cancel |
| `p` | park the selected slot (deliver) |
| `D` | abandon the selected slot: type its slot id to confirm |
| `x` | remove the selected slot: type its slot id to confirm |
| `r` | refresh |
| `q`/`esc` | quit (refused while an action runs; `ctrl+c` aborts it) |

The TUI runs the same `ls`, `assign`, `park`, and `remove` verbs an agent would. It needs a terminal and refuses `--json` and `--no-input` with `tty_required` (exit 2).

## Development

```sh
test -z "$(gofmt -l .)" && go vet ./... && go test -race ./...     # the gate
bash scripts/check-families.sh        # every contract test family names tests, and each one passes
make gate                             # all of the above plus the black-box contract gate on bin/git-slot
bash ~/.agents/skills/agent-cli-design/scripts/verify-cli-contract.sh --profile tests/git-slot.env bin/git-slot
```

`tests/git-slot.env` is the profile for that black-box gate: it builds throwaway fixtures (a repo with a local bare origin and two slots, and a repo with an unapproved project hook) and checks missing arguments, JSON purity, hostile ids, `-y` on destructive verbs, the exit-6 hook guard, offline `schema`, and that read-only and dry-run commands leave the state dir empty. `docs/invariants.md` maps each invariant and exit code to the tests that prove it; `docs/agent-cli-audit.md` is the agent-cli-design R1-R8 self-check. `CLAUDE.md` holds the rules for agents working on this code.

# git-slot

Go 1.27 CLI. `cmd/git-slot/main.go` is thin; everything lives under `internal/`. The design spec (invariants I1-I7, the state model, the exit-code map) is `spec.md` of the git-slot epic; `docs/invariants.md` maps each invariant and exit code to the tests that prove it.

## Layout

| Package | Owns |
| --- | --- |
| `internal/cli` | the command table (`commands.go`, plus the verb tables in `slots.go`, `hooks.go`, `tui.go`, `shellinit.go`) and the dispatcher; the only place that reads the process environment (`Process.Getenv`) |
| `internal/registry` | the declaration type every command uses; parsing, validation, confirmation and terminal gates, help, `schema`, and the generated SKILL.md sections derive from it |
| `internal/envelope` | the closed set of error codes, their exit codes, and the one writer of stdout and stderr |
| `internal/sanitize` | input kinds (`branch`, `slot`, `target`, `rev`, `path`, `digest`, `name`, `fields`): allowlists that run before any I/O |
| `internal/gitx` | the only builder and runner of git argv; every `Cmd` passes `check` (allowlist under the I2 denylist) |
| `internal/slot` | the pool: slot discovery, derived `SlotState`, assign, park, remove, submodules, anchoring, rollback |
| `internal/lock` | flock-based mutual exclusion (I6) |
| `internal/config` | the project and user TOML files (`max_slots` and the 8 hook tables only) |
| `internal/hook` | hook digests, approvals, and the `/bin/sh` runner |
| `internal/skill` | the embedded `SKILL.md` and `skill install` |
| `internal/tui` | the BubbleTea interface; a client of the verbs through a `Backend` |
| `internal/archtest` | AST rules over all non-test source |

`tests/git-slot.env` is the black-box contract profile; `scripts/check-families.sh` proves the contract's test families run; `docs/agent-cli-audit.md` is the R1-R8 self-check.

## Gates

- Gate: `test -z "$(gofmt -l .)" && go vet ./... && go test -race ./...` (the cli package alone takes about two minutes; iterate with `-run 'Test.*Family'`).
- `bash scripts/check-families.sh`: every family token (`Plain|Submodule|Anchor|Rollback|Park|Squash|Discard|Lock|Detached|Hook|Stdout|ForbiddenArgv`) names tests, and each one passes. Name a new end-to-end test so it lands in a family.
- `make install && bash ~/.agents/skills/agent-cli-design/scripts/verify-cli-contract.sh --profile tests/git-slot.env ~/.local/bin/git-slot`: the black-box contract gate. `make gate` runs all of the above on `bin/git-slot`.
- After adding or changing a verb, flag, or summary: `go test ./internal/cli -run TestSkillDoesNotDrift -update`, then review the regenerated section of `internal/skill/SKILL.md`, and update `README.md` to match `git-slot schema`.

## Invariants (rules for every change)

- **I1 Anchor.** In an attached slot the parent and every initialized submodule are on the same local branch; each submodule's branch contains the gitlink the parent recorded; no member's branch tracks `origin/<default>`. New branches are created `--no-track`. An active submodule with no local store whose origin clone fails is skipped (exit 0, `skipped: true`), never `submodules_incomplete`; the parent's gitlink is the only baseline text output and `ls` compare a submodule with.
- **I2 No loss.** No command drops uncommitted changes or commits that reached no remote, except `park --discard --confirm <slot>`. Never build `reset --hard`, `checkout/switch -f`, `branch -D/-d`, `worktree remove --force`, `submodule deinit`, or `stash`. Prove a destructive step safe before the first write, and refuse with nothing changed otherwise.
- **I3 Warm.** Ignored files survive every switch and release: every switch passes `--no-overwrite-ignore`, `clean` never gets `-x`, and there is no list of ecosystem directories.
- **I4 Release.** `park` leaves the parent detached at origin's freshly fetched default tip, each submodule at the gitlink that tip records, and deletes the branch in every member with a CAS `update-ref -d <ref> <proven-tip>`.
- **I5 Cap.** `max_slots = K` caps the pool at K (`pool_full`); unset or 0 grows on demand.
- **I6 Exclusive.** Locks live in `<git-common-dir>/git-slot/locks`, are non-blocking flocks polled up to `--wait`, and are taken only in the order `pool.lock -> slot-NN.lock`. A lock outside the pool (the state dir, for approvals) is taken holding no pool or slot lock.
- **I7 Decoupled.** git-slot reads only `GIT_SLOT_STATE_DIR`, `GIT_SLOT_CD_FILE`, `GIT_SLOT_TRACE_ID`, and `AGENT_TRACE_ID`, and only through `Process.Getenv`. Never read another tool's environment variable or config file; downstream policy belongs in a `pre-*` hook reading the stdin plan. `TestDecoupledReadsNoForeignConfig` enforces this.

## Foundation seams

- Only `internal/envelope` touches stdout/stderr; only `internal/gitx` (git) and `internal/hook` (`/bin/sh` hooks) run processes (AST tests in `internal/archtest`).
- Every git argv passes `gitx.check`; add new argv forms to its allowlist (and a sample to `safeNeighbours` in `guard_test.go`), never to the I2 denylist. A module store (a git dir with no usable worktree) is read through `Runner.InGitDir`, so a stale `core.worktree` cannot break the read.
- Errors are `envelope` errors with a code from the closed set; a new code needs its exit class in `envelope`, a row in `schema errors`, and `TestExitCodeMap`. Exit codes are never renumbered and JSON fields only ever get added.

### Adding a verb

1. Declare it once as a `registry.Verb` in the table it belongs to (`Path`, `Summary`, `Args` and `Flags` with an input kind each, `Mutating`, `Idempotent`, `Confirm` for an unrecoverable action, `Guardrails`, `Examples`, `Run`, and `Text` for human output). Parsing, validation, help, and `schema` follow from the declaration.
2. Put the behavior in the package that owns it (`internal/slot` for pool operations), with git calls added to `gitx` and its allowlist.
3. Give a mutating verb `--dry-run` that runs the whole resolution and skips only the writes, and make a repeat whose outcome already holds return `changed: false`.
4. Regenerate the skill (`go test ./internal/cli -run TestSkillDoesNotDrift -update`), add the verb to `tests/git-slot.env` (missing args, JSON, hostile ids, `-y` if it is destructive), and update `README.md`.

## Forbidden concepts

Non-test Go source never mentions `.superset`, `git-slot.json`, `ME_UNATTENDED`, `git-command.toml`, `wt.toml`, `node_modules`, or `.gradle`, and there is no `base`, `remote`, or `pool_dir` config key, no sidecar state file, and no `--overflow`. The archtest and the goal contract's grep both check this.

## Test isolation

- Every test runs with a throwaway `GIT_SLOT_STATE_DIR`, `GIT_CONFIG_GLOBAL=/dev/null`, and `GIT_CONFIG_NOSYSTEM=1` (`TestMain` in each package that needs them); never touch the real `~/.git-slot`, a shell rc file, or any repository outside `t.TempDir()`.
- Fixtures use local bare origins; no test reaches the network.
- An end-to-end test drives the registry (`w.do(...)`) or the built binary, and asserts the envelope, the exit code, and the resulting git state, not log text.

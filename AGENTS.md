# git-slot

Go 1.27 CLI (`github.com/loaful/git-slot`). `cmd/git-slot/main.go` is a thin entry point; all implementation lives under `internal/`.

## Context pointers

- `docs/invariants.md`: read when changing pool semantics, invariants I1-I7, exit codes 0..7, or closing test-coverage gaps.
- `docs/agent-cli-audit.md`: read when changing output streams, confirmation gates, `--dry-run`, idempotency, or CLI contract rules R1-R8.
- `tests/git-slot.env` and `scripts/check-families.sh`: read when adding a verb or naming end-to-end tests.

## Ownership boundaries (AST-enforced choke points)

`internal/archtest` enforces the process, output, and environment boundaries across all non-test Go files:

- `internal/cli`: sole reader of process env (`os.Getenv` / `Process.Getenv`) and owner of the command registry (`commands.go`, `slots.go`, `hooks.go`, `tui.go`, `shellinit.go`).
- `internal/registry`: single declaration source for every verb; flag parsing, typed input validation (`internal/sanitize`), `--confirm` and TTY gates, help, `schema`, and generated `SKILL.md` sections all derive from it.
- `internal/envelope`: sole stdout/stderr writer and closed error/exit-code map (`0..7`). Exit codes are never renumbered; JSON fields are additive only.
- `internal/gitx`: sole git argv builder and runner. Every `Cmd` passes `check` (deny-by-default allowlist under the I2 denylist; discard forms require `AllowDiscard`). Read module stores (git dirs without a usable worktree) via `Runner.InGitDir` so stale `core.worktree` cannot break reads.
- `internal/hook`: only other process runner (`/bin/sh -c`), restricted to verified hooks; owns SHA-256 digests and `approvals.json`.
- `internal/slot`: pool semantics (discovery, derived `SlotState`, assign, park, remove, submodules, anchoring, rollback). Build every submodule handle through `subOf`, the single choke point that rejects symlinked stores.
- `internal/tui`: BubbleTea v2 client that invokes CLI verbs in-process via `Backend` (`--json`), adding no pool logic of its own.

## Invariants

- **I1 Anchor.** In an attached slot, the parent and every initialized active submodule share one local branch created `--no-track` (never tracking `origin/<default>`), and each submodule branch contains the parent's recorded gitlink. An active submodule with no local store and an absent or empty checkout directory whose clone command fails is skipped (exit 0, `skipped: true`), not `submodules_incomplete`. Text output and `ls` compare submodules solely against the parent's gitlink.
- **I2 No loss.** Only `park --discard --confirm <slot>` may drop uncommitted changes or unpushed commits. Prove every destructive step safe before the first write (`remove` also proves uncloned submodule directories are empty and module stores hold no stranded refs or commits). The `gitx` denylist permanently bans `reset --hard/--merge/--keep`, `checkout/switch -f/--force/--discard-changes/-C`, `branch -d/-D/-f/-M/-C`, `worktree -f/--force`, `clean -x/-X`, `clone -s/--shared/--reference`, `stash`, and `submodule deinit/foreach`.
- **I3 Warm.** Ignored files survive every switch and release: switches pass `--no-overwrite-ignore`, `clean` runs `-fd` (never `-x`), and source carries no hardcoded list of ecosystem directories.
- **I4 Release.** `park` detaches the parent at origin's freshly fetched default tip (or local `origin/HEAD` offline with `stale_base_source`), detaches each submodule at that tip's gitlink, and deletes each local branch via CAS `update-ref -d <ref> <proven-tip>`. Only in a repository with no `origin` remote configured does it release onto slot 0's attached, committed branch (`start_point.source: slot0`) and keep every branch ref; a configured but unreachable origin keeps the offline rule. Only in a repository with no `origin` remote configured does it release onto slot 0's attached, committed branch (`start_point.source: slot0`) and keep every branch ref; a configured but unreachable origin keeps the offline rule.
- **I5 Cap.** `max_slots = K` caps the pool at `K` (`pool_full`, exit 5); unset or `0` grows on demand. Project config overrides user config.
- **I6 Exclusive.** Non-blocking `flock` locks live in `<git-common-dir>/git-slot/locks`, poll up to `--wait`, and acquire strictly in order `pool.lock -> slot-NN.lock`. Dry runs open existing lock files read-only and create none. State-dir locks (`approvals.json`) are taken while holding no pool or slot lock.
- **I7 Decoupled.** `git-slot` reads only `GIT_SLOT_STATE_DIR`, `GIT_SLOT_CD_FILE`, `GIT_SLOT_TRACE_ID`, and `AGENT_TRACE_ID` via `Process.Getenv`, and accepts only `max_slots` plus the 8 hook phase keys in TOML (no `base`, `remote`, or `pool_dir` keys; no sidecar state file; no `--overflow`). Downstream policy belongs in `pre-*` hooks reading stdin JSON. Non-test Go source must never mention `.superset`, `git-slot.json`, `ME_UNATTENDED`, `git-command.toml`, `wt.toml`, `node_modules`, or `.gradle`.

## Adding or changing a verb

Complete every step before marking the change done:

1. Declare or update the `registry.Verb` once (`Path`, `Summary`, typed `Args`/`Flags`, `Mutating`, `Idempotent`, `Confirm` for unrecoverable actions, `Guardrails`, `Examples`, `Run`, `Text`).
2. Put behavior in the owning package (`internal/slot` for pool operations). Add any new git argv form to `internal/gitx`'s allowlist plus a sample in `safeNeighbours` (`internal/gitx/guard_test.go`). Add any new error code to `internal/envelope`'s `codeTable` (`schema errors`) and `TestExitCodeMap`.
3. For mutating verbs, support `--dry-run` (full resolution, zero writes, zero lock-file creation) and return `changed: false` when the outcome already holds.
4. Sync derived docs and contract gates: run `go test ./internal/cli -run TestSkillDoesNotDrift -update`, review `internal/skill/SKILL.md`, update `tests/git-slot.env` (missing args, JSON, hostile IDs, `-y` if destructive), and sync `README.md` to `git-slot schema`.

## Testing and gates

- **Isolation.** Keep every test inside `t.TempDir()` with throwaway `GIT_SLOT_STATE_DIR`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_CONFIG_NOSYSTEM=1`, and local bare origins (zero network; never touch `~/.git-slot` or shell rc files). Drive end-to-end tests through the registry (`w.do(...)`) or built binary and assert envelope, exit code, and resulting git state rather than log prose.
- **Family naming.** Include a family token (`Plain|Submodule|Anchor|Rollback|Park|Squash|Discard|Lock|Detached|Hook|Stdout|ForbiddenArgv`) in new end-to-end test names so `scripts/check-families.sh` covers them.
- **Fast iteration.** Full `internal/cli` under `-race` takes ~2 minutes; iterate with `go test -race ./internal/cli -run 'Test.*<Family>'`.
- **Full gate.** Run `make gate` (builds `bin/git-slot`, checks `gofmt`, `go vet`, `go test -race -count=1 ./...`, `scripts/check-families.sh`, and `verify-cli-contract.sh`). `verify-cli-contract.sh` requires Bash 4.4+ on `PATH` (macOS default `/bin/bash` 3.2 fails).

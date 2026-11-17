# git-slot

Go 1.27 CLI. `cmd/git-slot/main.go` is thin; everything lives under `internal/`.

- Commands are declared once in `internal/cli/commands.go` (registry table); help, schema, and SKILL.md sections derive from it.
- Only `internal/envelope` touches stdout/stderr; only `internal/gitx` (git) and `internal/hook` (`/bin/sh` hooks) run processes (AST tests in `internal/archtest`).
- Every git argv passes `gitx.check`; add new argv forms to its allowlist, never to the I2 denylist.
- After adding a verb: `go test ./internal/cli -run TestSkillDoesNotDrift -update`.
- Gate: `test -z "$(gofmt -l .)" && go vet ./... && go test -race ./...`

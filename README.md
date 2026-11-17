# git-slot

`git-slot` keeps a pool of warm git worktrees (slots) beside a repository and hands one to each branch.

Status: `assign` and `park` (submodules included), `ls`, `path`, `remove`, `hook`, `tui`, `shell-init`, `schema`, `skill`, and `version` work.

Hooks: `pre-`/`post-` `create`, `assign`, `park`, and `remove` commands come from `<repo>/.config/git-slot.toml` (project, approved once per command text with `git-slot hook approve --confirm <digest>`) and `$GIT_SLOT_STATE_DIR/config.toml` (user, default `~/.git-slot`, run first, no approval). Each runs as `/bin/sh -c <command>` in its own session, reads the plan (`pre-*`) or result (`post-*`) as JSON on stdin, gets `GIT_SLOT_*` variables, and writes to a log under the state dir (`meta.log_path`).

```sh
make build           # bin/git-slot
bin/git-slot schema  # every command as JSON
```

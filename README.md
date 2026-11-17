# git-slot

`git-slot` keeps a pool of warm git worktrees (slots) beside a repository and hands one to each branch.

Status: `assign` (submodules included), `ls`, `path`, `remove`, `tui`, `shell-init`, `schema`, `skill`, and `version` work; `park` and hooks arrive in later slices.

```sh
make build           # bin/git-slot
bin/git-slot schema  # every command as JSON
```

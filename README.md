# git-slot

`git-slot` keeps a pool of warm git worktrees (slots) beside a repository and hands one to each branch.

Status: `assign` and `park` (submodules included), `ls`, `path`, `remove`, `tui`, `shell-init`, `schema`, `skill`, and `version` work; hooks arrive in a later slice.

```sh
make build           # bin/git-slot
bin/git-slot schema  # every command as JSON
```

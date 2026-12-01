// Command git-slot keeps a pool of warm git worktrees and hands one to each
// branch. Everything lives under internal/; see internal/cli.
package main

import (
	"os"

	"github.com/loaful/git-slot/internal/cli"
)

func main() { os.Exit(cli.Main()) }

//go:build !unix

package gitx

import (
	"context"
	"os/exec"
)

func configureProcessGroup(*exec.Cmd) {}

func watchGroup(context.Context, int) func(error) bool {
	return func(error) bool { return false }
}

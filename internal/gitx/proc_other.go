//go:build !unix

package gitx

import "os/exec"

func configureProcessGroup(*exec.Cmd) {}

func watchGroup(int) func() { return func() {} }

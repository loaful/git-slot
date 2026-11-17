package envelope

import "os"

// Process returns the process's stdout and stderr. It is the only place in
// git-slot that names them.
func Process() Streams {
	return Streams{Out: os.Stdout, Err: os.Stderr, OutTTY: isTerminal(os.Stdout.Fd())}
}

//go:build !linux

package components

import (
	"os"
	"os/exec"
)

// giveOutputPipe leaves the pipe as it is. macOS opens /dev/fd/N as a copy of
// the descriptor, without a look at the pipe, and Windows has no such path.
func giveOutputPipe(_ *exec.Cmd, _ *os.File) {}

package components

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// SetOutputWaitDelay makes the executor read the output of a command for d once
// the command has exited, until the test ends. A test that sets it must not run
// in parallel with others that run commands.
func SetOutputWaitDelay(t *testing.T, d time.Duration) {
	t.Helper()

	saved := outputWaitDelay
	outputWaitDelay = d

	t.Cleanup(func() { outputWaitDelay = saved })
}

// OutputLeftBehind is the line the executor adds, with the current
// outputWaitDelay, to the output of a command that has exited while a process
// it started still holds its output.
func OutputLeftBehind() string {
	return strings.TrimSpace(fmt.Sprintf(outputLeftBehind, outputWaitDelay))
}

package components

import "testing"

// SetEUID makes the executor take euid for the effective user id of the
// daemon until the test ends.
func SetEUID(t *testing.T, euid int) {
	t.Helper()

	saved := geteuid
	geteuid = func() int { return euid }

	t.Cleanup(func() { geteuid = saved })
}

//go:build windows

package fsutil

func rootOnlyWritable(string) error {
	return nil
}

func rootOnlyReachable(string) error {
	return nil
}

func rootOnlyCreatable(string) error {
	return nil
}

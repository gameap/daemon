//go:build windows

package fsutil

import (
	"context"
	"io"
	"os"

	"github.com/pkg/errors"
)

func removeAll(_ context.Context, root *os.Root, name string) error {
	return root.RemoveAll(name)
}

// removeEntries removes everything the directory root is opened at holds.
//
// The tenant can put as many entries into the directory as its disk holds:
// they are read and removed listBatch at a time, each batch from a listing of
// its own. A listing that goes on past names removed from the directory may
// skip others on some file systems, see Go issue 20841. The directory is
// empty once a listing holds fewer names than a batch, as os.RemoveAll takes
// it to be. Once ctx is done, no entry is removed any more: the removal of an
// entry that has begun goes on to its end.
func removeEntries(ctx context.Context, root *os.Root) error {
	for {
		names, err := firstNames(root, listBatch)
		if err != nil {
			return err
		}

		for _, name := range names {
			if err := ctx.Err(); err != nil {
				return errors.Wrapf(err, "the removal stopped at %q", name)
			}

			if err := root.RemoveAll(name); err != nil {
				return errors.Wrapf(err, "failed to remove %q", name)
			}
		}

		if len(names) < listBatch {
			return nil
		}
	}
}

// firstNames lists the directory root is opened at anew and returns the first
// n names it holds, or all of them where it holds fewer.
func firstNames(root *os.Root, n int) ([]string, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, errors.Wrap(err, "failed to open the directory")
	}
	defer dir.Close()

	names, err := dir.Readdirnames(n)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, errors.Wrap(err, "failed to read the directory")
	}

	return names, nil
}

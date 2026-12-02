//go:build linux || darwin || windows

package processmanager

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The uid field of an entry is read as the container engines read it:
// moby/sys/user, which Docker and Podman share, trims each line, skips an
// empty one, splits the fields at colons and takes the first entry of the
// name.
func TestPasswdUIDField(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		passwd    string
		wantUID   string
		wantFound bool
	}{
		{
			name:      "entry_of_the_name",
			passwd:    "root:x:0:0:root:/root:/bin/sh\nsteam:x:1000:1000::/home/steam:/bin/sh\n",
			wantUID:   "1000",
			wantFound: true,
		},
		{
			name:      "first_of_two_entries",
			passwd:    "steam:x:0:0::/:/bin/sh\nsteam:x:1000:1000::/:/bin/sh\n",
			wantUID:   "0",
			wantFound: true,
		},
		{
			name:      "blank_lines_and_blanks_around",
			passwd:    "\n\n \t steam:x:1000:1000::/:/bin/sh \r\n",
			wantUID:   "1000",
			wantFound: true,
		},
		{
			name:      "last_line_without_a_newline",
			passwd:    "root:x:0:0::/:/bin/sh\nsteam:x:1000:1000::/:/bin/sh",
			wantUID:   "1000",
			wantFound: true,
		},
		{
			name:      "entry_without_a_uid",
			passwd:    "steam:x\n",
			wantFound: true,
		},
		{
			name:      "name_alone",
			passwd:    "steam\n",
			wantFound: true,
		},
		{
			name:      "uid_field_kept_as_it_is",
			passwd:    "steam:x:\t1000:1000\n",
			wantUID:   "\t1000",
			wantFound: true,
		},
		{
			name:   "names_that_only_begin_alike",
			passwd: "steamcmd:x:0:0::/:/bin/sh\nsteam2:x:0:0::/:/bin/sh\n",
		},
		{
			name:   "name_with_a_blank_in_its_field",
			passwd: "steam :x:0:0::/:/bin/sh\n",
		},
		{
			name:   "commented_out",
			passwd: "#steam:x:0:0::/:/bin/sh\n",
		},
		{
			name: "empty",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			uid, found, err := passwdUIDField(strings.NewReader(tt.passwd), "steam")

			require.NoError(t, err)
			assert.Equal(t, tt.wantFound, found)
			assert.Equal(t, tt.wantUID, uid)
		})
	}
}

// A line longer than the engines read fails the lookup, as it fails theirs.
func TestPasswdUIDField_LineTooLong(t *testing.T) {
	t.Parallel()

	passwd := "x:" + strings.Repeat("x", 64<<10) + "\nsteam:x:1000:1000::/:/bin/sh\n"

	_, found, err := passwdUIDField(strings.NewReader(passwd), "steam")

	require.Error(t, err)
	assert.False(t, found)
	assert.Contains(t, err.Error(), "token too long")
}

// The engines read a uid field as a decimal int, one that is not a number as
// 0 and one out of range as the nearest int, and run the user as the low 32
// bits of it. Every field that is not an int counts as root.
func TestUIDFieldIsRoot(t *testing.T) {
	t.Parallel()

	roots := []string{
		"0", "00", "+0", "-0", "", "steam", "\t1000", "1000 ", "1_000", "0x3e8",
		"99999999999999999999", "-9999999999999999999", "4294967296", "-4294967296",
	}
	others := []string{"1000", "+1000", "-1", "2147483647"}

	for _, field := range roots {
		assert.True(t, uidFieldIsRoot(field), "%q", field)
	}

	for _, field := range others {
		assert.False(t, uidFieldIsRoot(field), "%q", field)
	}

	// A uid of 32 bits that an int of 32 bits does not hold is taken as root.
	assert.Equal(t, strconv.IntSize == 32, uidFieldIsRoot("4294967295"))
}

func TestImageUser(t *testing.T) {
	t.Parallel()

	passwd := "root:x:0:0:root:/root:/bin/sh\nsteam:x:1000:1000::/:/bin/sh\nsteam0:x:0:0::/:/bin/sh\n"

	tests := []struct {
		name     string
		user     string
		archive  containerArchive
		wantUID  string
		wantRoot bool
		wantErr  string
	}{
		{
			name:    "user_other_than_root",
			user:    "steam",
			archive: archiveOf(regularFile(passwd)),
			wantUID: "1000",
		},
		{
			name:     "user_of_uid_0",
			user:     "steam0",
			archive:  archiveOf(regularFile(passwd)),
			wantUID:  "0",
			wantRoot: true,
		},
		{
			name:     "no_name",
			archive:  failingArchive(errors.New("the image is not read without a name")),
			wantUID:  "0",
			wantRoot: true,
		},
		{
			name:    "no_entry",
			user:    "steamcmd",
			archive: archiveOf(regularFile(passwd)),
			wantErr: "/etc/passwd of the image has no entry for \"steamcmd\": the image gives the user no uid, " +
				"and the container engine would not start it",
		},
		{
			name:    "no_passwd",
			user:    "steam",
			archive: failingArchive(errors.Wrap(os.ErrNotExist, "/etc/passwd in the installation container")),
			wantErr: "the image has no /etc/passwd: the image gives the user no uid",
		},
		{
			name:    "the_engine_fails",
			user:    "steam",
			archive: failingArchive(errors.New("Error response from daemon: busy")),
			wantErr: "Error response from daemon: busy",
		},
		{
			name: "symlink",
			user: "steam",
			archive: archiveOf(archiveEntry{header: tar.Header{
				Name: "passwd", Typeflag: tar.TypeSymlink, Linkname: "/usr/share/passwd", Mode: 0o777,
			}}),
			wantErr: "/etc/passwd of the image: a symlink to \"/usr/share/passwd\": not a regular file, and the " +
				"daemon does not follow it",
		},
		{
			name:    "directory",
			user:    "steam",
			archive: archiveOf(archiveEntry{header: tar.Header{Name: "passwd/", Typeflag: tar.TypeDir, Mode: 0o755}}),
			wantErr: "/etc/passwd of the image: of type '5': not a regular file",
		},
		{
			name: "too_large",
			user: "steam",
			archive: archiveOf(archiveEntry{
				header: tar.Header{Name: "passwd", Typeflag: tar.TypeReg, Mode: 0o644, Size: 32 << 20},
			}),
			wantErr: "/etc/passwd of the image: 33554432 bytes: too large to read",
		},
		{
			name:    "empty_archive",
			user:    "steam",
			archive: archiveOf(),
			wantErr: "/etc/passwd of the image: the container engine sent an empty archive",
		},
		{
			name: "no_archive",
			user: "steam",
			archive: func(context.Context, string) (io.ReadCloser, error) {
				return io.NopCloser(strings.NewReader("steam:x:0:0::/:/bin/sh\n")), nil
			},
			wantErr: "/etc/passwd of the image: failed to read the archive the container engine sent",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			uid, root, err := imageUser(context.Background(), tt.archive, tt.user)

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.False(t, root)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.wantUID, uid)
			assert.Equal(t, tt.wantRoot, root)
		})
	}
}

// The daemon asks for /etc/passwd of the container alone.
func TestImageUser_ReadsTheFileTheEnginesRead(t *testing.T) {
	t.Parallel()

	var asked []string

	archive := func(_ context.Context, path string) (io.ReadCloser, error) {
		asked = append(asked, path)

		return archiveOf(regularFile("steam:x:1000:1000::/:/bin/sh\n"))(context.Background(), path)
	}

	_, _, err := imageUser(context.Background(), archive, "steam")

	require.NoError(t, err)
	assert.Equal(t, []string{"/etc/passwd"}, asked)
}

// archiveEntry is an entry of a tar stream the archive endpoint answers with,
// and what it holds. One whose header promises more than it holds ends the
// stream.
type archiveEntry struct {
	header  tar.Header
	content string
}

// regularFile is /etc/passwd as the archive endpoint sends it: a regular file
// named passwd.
func regularFile(content string) archiveEntry {
	return archiveEntry{
		header:  tar.Header{Name: "passwd", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(content))},
		content: content,
	}
}

// archiveOf answers with a tar stream of entries.
func archiveOf(entries ...archiveEntry) containerArchive {
	return func(context.Context, string) (io.ReadCloser, error) {
		buf := &bytes.Buffer{}
		archive := tar.NewWriter(buf)

		for _, entry := range entries {
			if err := archive.WriteHeader(&entry.header); err != nil {
				return nil, err
			}

			if int64(len(entry.content)) < entry.header.Size {
				return io.NopCloser(bytes.NewReader(buf.Bytes())), nil
			}

			if _, err := io.WriteString(archive, entry.content); err != nil {
				return nil, err
			}
		}

		if err := archive.Close(); err != nil {
			return nil, err
		}

		return io.NopCloser(buf), nil
	}
}

func failingArchive(err error) containerArchive {
	return func(context.Context, string) (io.ReadCloser, error) {
		return nil, err
	}
}

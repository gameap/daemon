//go:build linux || darwin

package archive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/gameap/gameap/pkg/proto"
)

// timedEntry is one entry for buildTimedTarGz.
type timedEntry struct {
	name     string
	typeflag byte
	body     string
	linkname string
	modified time.Time
}

// buildTimedTarGz writes a tar.gz whose entries record the times given.
func buildTimedTarGz(t *testing.T, entries []timedEntry) string {
	t.Helper()

	var buf bytes.Buffer

	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)

	for _, e := range entries {
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: e.typeflag,
			Mode:     0o644,
			Linkname: e.linkname,
			Size:     int64(len(e.body)),
			ModTime:  e.modified,
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			hdr.Mode = 0o755
		case tar.TypeSymlink, tar.TypeLink:
			hdr.Size = 0
		}

		require.NoError(t, tw.WriteHeader(hdr))

		if hdr.Size > 0 {
			_, err := tw.Write([]byte(e.body))
			require.NoError(t, err)
		}
	}

	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())

	archivePath := filepath.Join(t.TempDir(), "game.tar.gz")
	require.NoError(t, os.WriteFile(archivePath, buf.Bytes(), 0o644))

	return archivePath
}

func modTime(t *testing.T, path string) time.Time {
	t.Helper()

	info, err := os.Lstat(path)
	require.NoError(t, err)

	return info.ModTime()
}

// A tar keeps the times of its files and directories, and the installation
// gives them to what it unpacks, as go-getter did. A directory takes its time
// once everything is unpacked into it, and a symlink is never touched: neither
// one the archive stores nor one of the tree a directory entry goes through.
func TestExtractTree_KeepsTheTimesOfATar(t *testing.T) {
	t.Parallel()

	at := func(year int) time.Time {
		return time.Date(year, time.March, 4, 5, 6, 7, 0, time.UTC)
	}

	root, dir := treeDestination(t)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "shared", "addons"), 0o755))
	require.NoError(t, os.Symlink("shared/addons", filepath.Join(dir, "addons")))

	linkTimeBefore := modTime(t, filepath.Join(dir, "addons"))

	archive := buildTimedTarGz(t, []timedEntry{
		{name: "./", typeflag: tar.TypeDir, modified: at(2001)},
		{name: "cstrike/", typeflag: tar.TypeDir, modified: at(2002)},
		{name: "cstrike/maps/", typeflag: tar.TypeDir, modified: at(2003)},
		{name: "cstrike/maps/de_dust2.bsp", typeflag: tar.TypeReg, body: "bsp", modified: at(2004)},
		{name: "cstrike/maps/de_dust2.link", typeflag: tar.TypeSymlink, linkname: "de_dust2.bsp", modified: at(2005)},
		{name: "cstrike/copy.bsp", typeflag: tar.TypeLink, linkname: "cstrike/maps/de_dust2.bsp", modified: at(2006)},
		{name: "addons/", typeflag: tar.TypeDir, modified: at(2007)},
		{name: "addons/metamod.so", typeflag: tar.TypeReg, body: "ELF", modified: at(2008)},
		{name: "unrecorded.txt", typeflag: tar.TypeReg, body: "no time", modified: time.Unix(0, 0)},
	})

	started := time.Now().Add(-time.Minute)

	_, err := ExtractTree(context.Background(), openArchive(t, archive), "game.tar.gz", root, TreeOptions{})
	require.NoError(t, err)

	for name, want := range map[string]time.Time{
		".":                         at(2001),
		"cstrike":                   at(2002),
		"cstrike/maps":              at(2003),
		"cstrike/maps/de_dust2.bsp": at(2004),
		"cstrike/copy.bsp":          at(2006),
		"shared/addons":             at(2007),
		"shared/addons/metamod.so":  at(2008),
	} {
		assert.True(t, want.Equal(modTime(t, filepath.Join(dir, filepath.FromSlash(name)))), name)
	}

	assert.True(t, modTime(t, filepath.Join(dir, "cstrike", "maps", "de_dust2.link")).After(started),
		"a symlink of the archive is not given its time")
	assert.True(t, linkTimeBefore.Equal(modTime(t, filepath.Join(dir, "addons"))),
		"a symlink of the tree keeps its time")
	assert.True(t, modTime(t, filepath.Join(dir, "unrecorded.txt")).After(started),
		"a file without a time of its own gets the time it is unpacked at")
}

// Only a tar records times the installation keeps: a zip does not unpack with
// them.
func TestExtractTree_ZipIsUnpackedWithTheTimeOfTheRun(t *testing.T) {
	t.Parallel()

	root, dir := treeDestination(t)

	archivePath := filepath.Join(t.TempDir(), "game.zip")
	buildZip(t, archivePath, map[string]string{"maps/de_dust2.bsp": "bsp"})

	started := time.Now().Add(-time.Minute)

	_, err := ExtractTree(context.Background(), openArchive(t, archivePath), "game.zip", root, TreeOptions{})
	require.NoError(t, err)

	assert.True(t, modTime(t, filepath.Join(dir, "maps", "de_dust2.bsp")).After(started))
}

// v7Tar writes a tar of one file in the format before POSIX, which has no
// "ustar" marker.
func v7Tar(t *testing.T, name, body string) []byte {
	t.Helper()

	var header [512]byte

	copy(header[0:100], name)
	copy(header[100:108], "0000644\x00")
	copy(header[108:116], "0001750\x00")
	copy(header[116:124], "0001750\x00")
	copy(header[124:136], fmt.Sprintf("%011o\x00", len(body)))
	copy(header[136:148], fmt.Sprintf("%011o\x00", 1700000000))
	header[156] = '0'

	copy(header[148:156], "        ")

	sum := 0
	for _, b := range header {
		sum += int(b)
	}

	copy(header[148:156], fmt.Sprintf("%06o\x00 ", sum))

	padded := make([]byte, (len(body)+511)/512*512)
	copy(padded, body)

	out := append(header[:], padded...)

	return append(out, make([]byte, 1024)...)
}

func gzipped(t *testing.T, data []byte) []byte {
	t.Helper()

	var buf bytes.Buffer

	zw := gzip.NewWriter(&buf)
	_, err := zw.Write(data)
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	return buf.Bytes()
}

// A compressed tar in the format before POSIX carries no "ustar" marker. It is
// unpacked as a tar when its name says it is one and it starts with a header
// the tar reader accepts.
func TestDetectFormat_TarWithoutTheUstarMarker(t *testing.T) {
	t.Parallel()

	v7 := gzipped(t, v7Tar(t, "hlds_run", "#!/bin/sh"))

	tests := []struct {
		name    string
		content []byte
		want    pb.ArchiveFormat
	}{
		{name: "game.tar.gz", content: v7, want: pb.ArchiveFormat_ARCHIVE_FORMAT_TAR_GZ},
		{name: "game.tgz", content: v7, want: pb.ArchiveFormat_ARCHIVE_FORMAT_TAR_GZ},
		{name: "game.tar", content: v7, want: pb.ArchiveFormat_ARCHIVE_FORMAT_TAR_GZ},
		{name: "game.gz", content: v7, want: pb.ArchiveFormat_ARCHIVE_FORMAT_GZ},
		{name: "game.zip", content: v7, want: pb.ArchiveFormat_ARCHIVE_FORMAT_GZ},
		{
			name:    "notes.tar.gz",
			content: gzipped(t, bytes.Repeat([]byte("not a tar header, only text "), 64)),
			want:    pb.ArchiveFormat_ARCHIVE_FORMAT_GZ,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "archive")
			require.NoError(t, os.WriteFile(path, tt.content, 0o644))

			got, err := detectFormat(openArchive(t, path), tt.name)

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestExtractTree_TarWithoutTheUstarMarker(t *testing.T) {
	t.Parallel()

	root, dir := treeDestination(t)

	archivePath := filepath.Join(t.TempDir(), "hlds.tar.gz")
	require.NoError(t, os.WriteFile(archivePath, gzipped(t, v7Tar(t, "hlds_run", "#!/bin/sh")), 0o644))

	res, err := ExtractTree(context.Background(), openArchive(t, archivePath), "hlds.tar.gz", root, TreeOptions{})

	require.NoError(t, err)
	assert.Equal(t, pb.ArchiveFormat_ARCHIVE_FORMAT_TAR_GZ, res.Format)
	assertRegularFile(t, filepath.Join(dir, "hlds_run"), "#!/bin/sh", 0o644)
	assert.Equal(t, []string{"hlds_run"}, entryNames(t, dir))
}

// The installation tries another source when an archive fails, but not when
// the tree it is unpacked into does: the next archive meets the same tree.
func TestExtractTree_TellsTheArchiveFromTheDestination(t *testing.T) {
	t.Parallel()

	truncated := func(t *testing.T) string {
		t.Helper()

		whole, err := os.ReadFile(buildTarGz(t, []tarEntry{{name: "big.bin", body: string(bytes.Repeat([]byte("x"), 1<<16))}}))
		require.NoError(t, err)

		path := filepath.Join(t.TempDir(), "game.tar.gz")
		require.NoError(t, os.WriteFile(path, whole[:len(whole)/2], 0o644))

		return path
	}

	tests := []struct {
		name       string
		archive    func(t *testing.T) string
		plant      func(t *testing.T, dir string)
		wantSource bool
	}{
		{
			name: "page_served_in_place_of_the_archive",
			archive: func(t *testing.T) string {
				t.Helper()

				path := filepath.Join(t.TempDir(), "game.zip")
				require.NoError(t, os.WriteFile(path, []byte("<html>not found</html>"), 0o644))

				return path
			},
			wantSource: true,
		},
		{
			name: "file_of_no_format_known",
			archive: func(t *testing.T) string {
				t.Helper()

				path := filepath.Join(t.TempDir(), "game.bin")
				require.NoError(t, os.WriteFile(path, []byte("data"), 0o644))

				return path
			},
			wantSource: true,
		},
		{
			name:       "archive_cut_short",
			archive:    truncated,
			wantSource: true,
		},
		{
			name: "entry_leaving_the_destination",
			archive: func(t *testing.T) string {
				t.Helper()

				return buildTarGz(t, []tarEntry{{name: "../passwd", body: "root::0:0"}})
			},
			wantSource: true,
		},
		{
			name: "directory_in_the_place_of_a_file",
			archive: func(t *testing.T) string {
				t.Helper()

				return buildTarGz(t, []tarEntry{{name: "maps", body: "not a directory"}})
			},
			plant: func(t *testing.T, dir string) {
				t.Helper()

				require.NoError(t, os.MkdirAll(filepath.Join(dir, "maps", "de_dust2"), 0o755))
			},
		},
		{
			name: "link_to_a_file_in_the_place_of_a_directory",
			archive: func(t *testing.T) string {
				t.Helper()

				return buildTarGz(t, []tarEntry{{name: "maps/de_dust2.bsp", body: "bsp"}})
			},
			plant: func(t *testing.T, dir string) {
				t.Helper()

				require.NoError(t, os.WriteFile(filepath.Join(dir, "file"), nil, 0o644))
				require.NoError(t, os.Symlink("file", filepath.Join(dir, "maps")))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			root, dir := treeDestination(t)
			if tt.plant != nil {
				tt.plant(t, dir)
			}

			archivePath := tt.archive(t)

			res, err := ExtractTree(
				context.Background(), openArchive(t, archivePath), filepath.Base(archivePath), root, TreeOptions{},
			)

			require.Error(t, err)
			assert.Nil(t, res)
			assert.Equal(t, tt.wantSource, IsSourceError(err), err.Error())
		})
	}
}

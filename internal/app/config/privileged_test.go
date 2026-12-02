package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gameap/daemon/internal/app/fsutil"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

// givenRootDaemon makes the package see a daemon that runs as root, for which
// every existing path is root's alone except what lies in one of the tenant
// directories.
func givenRootDaemon(t *testing.T, tenantDirs ...string) {
	t.Helper()

	savedGeteuid, savedRootOnlyWritable, savedRootOnlyCreatable := geteuid, rootOnlyWritable, rootOnlyCreatable

	geteuid = func() int { return 0 }
	rootOnlyWritable = func(path string) error {
		if _, err := os.Lstat(path); err != nil {
			return err
		}

		for _, dir := range tenantDirs {
			if isWithin(path, dir) {
				return &fsutil.NonRootWritableError{Path: dir, Reason: "owned by uid 1002"}
			}
		}

		return nil
	}
	rootOnlyCreatable = rootOnlyWritable

	t.Cleanup(func() {
		geteuid, rootOnlyWritable, rootOnlyCreatable = savedGeteuid, savedRootOnlyWritable, savedRootOnlyCreatable
	})
}

// givenNonRootDaemon makes the package see a daemon that does not run as
// root, whatever user runs the tests.
func givenNonRootDaemon(t *testing.T) {
	t.Helper()

	saved := geteuid
	geteuid = func() int { return 1000 }

	t.Cleanup(func() { geteuid = saved })
}

// givenLog captures what the package logs until the test ends.
func givenLog(t *testing.T) *logtest.Hook {
	t.Helper()

	hook := logtest.NewGlobal()

	t.Cleanup(func() {
		log.StandardLogger().ReplaceHooks(make(log.LevelHooks))
	})

	return hook
}

func givenDir(t *testing.T, path ...string) string {
	t.Helper()

	dir := filepath.Join(path...)
	require.NoError(t, os.MkdirAll(dir, 0o755))

	return dir
}

func givenFile(t *testing.T, path ...string) string {
	t.Helper()

	file := filepath.Join(path...)
	require.NoError(t, os.WriteFile(file, []byte("#!/bin/sh\n"), 0o755))

	return file
}

func pathList(dirs ...string) string {
	return strings.Join(dirs, string(os.PathListSeparator))
}

func warnings(hook *logtest.Hook) []string {
	var lines []string

	for _, entry := range hook.AllEntries() {
		if entry.Level != log.WarnLevel {
			continue
		}

		line := entry.Message
		if err, ok := entry.Data[log.ErrorKey].(error); ok {
			line += ": " + err.Error()
		}

		lines = append(lines, line)
	}

	return lines
}

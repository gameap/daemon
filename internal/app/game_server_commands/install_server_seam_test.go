package gameservercommands

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/osowner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests give the installation their own word on whether the node protects
// hard links. The installation of the daemon asks the node.
func TestInstallator_AsksTheNodeWhetherItProtectsHardLinks(t *testing.T) {
	for kind, newKind := range map[string]func(*config.Config) *installator{
		"installer": func(cfg *config.Config) *installator { return newInstallator(cfg, &testExecutor{}, &bytes.Buffer{}) },
		"updater":   func(cfg *config.Config) *installator { return newUpdater(cfg, &testExecutor{}, &bytes.Buffer{}) },
	} {
		t.Run(kind, func(t *testing.T) {
			in := newKind(&config.Config{WorkPath: t.TempDir()})

			require.NotNil(t, in.hardLinksProtected)
			assert.Equal(t,
				reflect.ValueOf(osowner.HardLinksProtected).Pointer(), reflect.ValueOf(in.hardLinksProtected).Pointer(),
			)
		})
	}
}

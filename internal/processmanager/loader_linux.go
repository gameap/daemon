//go:build linux

package processmanager

import (
	"context"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/gameap/daemon/pkg/logger"
	log "github.com/sirupsen/logrus"
)

// Load creates the process manager the config names. confineOpts name the
// directories a manager that writes into a server directory is confined by
// besides that directory, see fsutil.OpenDir.
func Load(
	name string, cfg *config.Config, executor, detailedExecutor contracts.Executor,
	confineOpts ...fsutil.ConfineOption,
) (contracts.ProcessManager, error) {
	switch name {
	case "tmux":
		return NewTmux(cfg, executor, detailedExecutor), nil
	case "systemd":
		pm := NewSystemD(cfg, executor, detailedExecutor)

		// Units an older daemon wrote have systemd write the console log of
		// their server as root into the work directory on every start, see
		// moveConsoleLogs. A failure leaves systemd with them as they were
		// until the next start of their server, or the next daemon-reload that
		// succeeds, so it is not a reason to refuse to run. What the move did
		// is logged where the other checks at startup log, see
		// services.Runner.Init.
		ctx := logger.WithLogger(context.Background(), log.StandardLogger())
		if err := pm.moveConsoleLogs(ctx); err != nil {
			logger.WithError(ctx, err).Error("failed to move the console logs of systemd units out of the work directory")
		}

		return pm, nil
	case "simple":
		return NewSimple(cfg, executor, detailedExecutor), nil
	case "docker":
		return NewDocker(cfg, executor, detailedExecutor, confineOpts...), nil
	case "podman":
		return NewPodman(cfg, executor, detailedExecutor, confineOpts...), nil
	default:
		return nil, ErrUnknownProcessManager
	}
}

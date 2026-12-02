package gameservercommands

import (
	"context"
	"os"
	"path/filepath"

	"github.com/gameap/daemon/internal/app/components"
	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/pkg/errors"
)

var errForbiddenWorkDirectoryPath = errors.New("forbidden game server work directory path")

type defaultDeleteServer struct {
	bufCommand
	baseCommand

	// confineOpts name the boundaries the server directory is opened within,
	// as for its installation.
	confineOpts []fsutil.ConfineOption
	// checkBeforeScript has the server directory opened and checked before a
	// delete script runs as well. A reinstallation sets it when the files are
	// installed by the daemon afterwards: a directory the installation refuses
	// is not to be emptied by the script first.
	checkBeforeScript bool
}

func newDefaultDeleteServer(
	cfg *config.Config,
	executor contracts.Executor,
	processManager contracts.ProcessManager,
	confineOpts ...fsutil.ConfineOption,
) *defaultDeleteServer {
	return &defaultDeleteServer{
		baseCommand: newBaseCommand(cfg, executor, processManager),
		bufCommand:  bufCommand{output: components.NewSafeBuffer()},
		confineOpts: confineOpts,
	}
}

func (cmd *defaultDeleteServer) Execute(ctx context.Context, server *domain.Server) error {
	defer func() {
		cmd.SetComplete()
	}()

	deleteCommand, err := cmd.buildDeleteCommand(server)
	if err != nil {
		cmd.SetResult(ErrorResult)
		_, _ = cmd.output.Write([]byte(err.Error()))

		return errors.WithMessage(err, "failed to build delete script command")
	}

	byScript := cmd.cfg.Scripts.Delete != ""

	if !byScript {
		if target, linked := cmd.serverDirLink(server); linked {
			return cmd.removeLink(ctx, server, target)
		}
	}

	// The directory is opened, and checked, before anything is taken away: a
	// directory that is not to be removed is reported while the server is
	// still registered and its files are all there.
	var dir *os.Root

	if !byScript || cmd.checkBeforeScript {
		dir, err = cmd.openServerDir(server)
		if err != nil {
			cmd.SetResult(ErrorResult)
			_, _ = cmd.output.Write([]byte(err.Error() + "\n"))

			return err
		}
	}

	_, err = cmd.processManager.Uninstall(ctx, server, cmd.output)
	if err != nil {
		closeDir(dir)
		cmd.SetResult(ErrorResult)
		_, _ = cmd.output.Write([]byte(err.Error()))
		return errors.WithMessage(err, "failed to execute process manager uninstall")
	}

	if byScript {
		closeDir(dir)
		_, _ = cmd.output.Write([]byte("Removing server by script...\n"))

		return cmd.removeByScript(ctx, deleteCommand)
	}

	_, _ = cmd.output.Write([]byte("Removing server by filesystem...\n"))

	return cmd.removeByFilesystem(ctx, server, dir)
}

// openServerDir opens the directory of server the way its installation does,
// see fsutil.OpenOwnDir, and returns nil for a directory that is not there.
//
// The directory is removed with the privileges of the daemon, and its path is
// the tenant's to lead elsewhere where the work directory belongs to the user
// the game servers run as: a symlink in place of servers/ used to have the
// files at the other end removed. A directory that is not reached inside the
// work directory is refused, and so is one that is no directory of a game
// server, the steamcmd directory among them.
func (cmd *defaultDeleteServer) openServerDir(server *domain.Server) (*os.Root, error) {
	if cmd.isWorkDirForbiddenToRemove(server.WorkDir(cmd.cfg)) {
		_, _ = cmd.output.Write([]byte("Forbidden work directory path, aborting removal.\n"))

		return nil, errForbiddenWorkDirectoryPath
	}

	dir, err := fsutil.OpenOwnDir(cmd.cfg.WorkDir(), server.Dir(), cmd.serverDirOpts(server)...)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, errors.WithMessagef(
			err,
			"[game_server_commands.deleteServer] refused to remove server directory %q, nothing was removed",
			server.Dir(),
		)
	}

	return dir, nil
}

// serverDirLink reports a symlink in place of the directory of server that
// leads to a directory inside the work directory, see fsutil.OwnDirLink, and
// what it leads to.
func (cmd *defaultDeleteServer) serverDirLink(server *domain.Server) (string, bool) {
	if cmd.isWorkDirForbiddenToRemove(server.WorkDir(cmd.cfg)) {
		return "", false
	}

	return fsutil.OwnDirLink(cmd.cfg.WorkDir(), server.Dir(), cmd.serverDirOpts(server)...)
}

// removeLink removes server with the symlink that stands in place of its
// directory, and keeps the files the link leads to: they are where the
// operator put them, and may be another's.
func (cmd *defaultDeleteServer) removeLink(ctx context.Context, server *domain.Server, target string) error {
	_, err := cmd.processManager.Uninstall(ctx, server, cmd.output)
	if err != nil {
		cmd.SetResult(ErrorResult)
		_, _ = cmd.output.Write([]byte(err.Error()))

		return errors.WithMessage(err, "failed to execute process manager uninstall")
	}

	_, _ = cmd.output.Write([]byte(
		"Directory " + server.WorkDir(cmd.cfg) + " is a symlink to " + target +
			": the symlink is removed, the files it leads to are kept\n",
	))

	err = fsutil.RemoveOwnDirLink(cmd.cfg.WorkDir(), server.Dir(), cmd.serverDirOpts(server)...)
	if err != nil {
		cmd.SetResult(ErrorResult)
		_, _ = cmd.output.Write([]byte(err.Error()))

		return err
	}

	cmd.SetResult(SuccessResult)

	return nil
}

// serverDirOpts returns the boundaries the directory of server is opened
// within, as for its installation, see serverDirConfinement.
func (cmd *defaultDeleteServer) serverDirOpts(server *domain.Server) []fsutil.ConfineOption {
	return serverDirConfinement(cmd.cfg, server, cmd.confineOpts)
}

func closeDir(dir *os.Root) {
	if dir != nil {
		_ = dir.Close()
	}
}

// buildDeleteCommand runs before the process manager uninstall, so a server
// whose configuration cannot be expanded is reported while its service is
// still registered instead of being left half removed.
func (cmd *defaultDeleteServer) buildDeleteCommand(server *domain.Server) ([]string, error) {
	if cmd.cfg.Scripts.Delete == "" {
		return nil, nil
	}

	return makeFullCommand(cmd.cfg, server, cmd.cfg.Scripts.Delete, "")
}

func (cmd *defaultDeleteServer) removeByScript(ctx context.Context, args []string) error {
	result, err := cmd.executor.ExecWithWriterArgs(ctx, args, cmd.output, contracts.ExecutorOptions{
		WorkDir: cmd.cfg.WorkDir(),
	})
	if err != nil {
		cmd.SetComplete()
		cmd.SetResult(ErrorResult)
		_, _ = cmd.output.Write([]byte(err.Error()))
		return err
	}

	cmd.SetComplete()
	cmd.SetResult(result)

	return err
}

func (cmd *defaultDeleteServer) removeByFilesystem(ctx context.Context, server *domain.Server, dir *os.Root) error {
	path := server.WorkDir(cmd.cfg)

	if dir == nil {
		_, _ = cmd.output.Write([]byte("Directory " + path + " is not there, nothing to remove\n"))

		cmd.SetComplete()
		cmd.SetResult(SuccessResult)

		return nil
	}

	_, _ = cmd.output.Write([]byte("Removing directory: " + path + "\n"))

	err := fsutil.RemoveOwnDir(ctx, cmd.cfg.WorkDir(), server.Dir(), dir, cmd.serverDirOpts(server)...)
	if err != nil {
		cmd.SetComplete()
		cmd.SetResult(ErrorResult)
		_, _ = cmd.output.Write([]byte(err.Error()))

		return err
	}

	cmd.SetComplete()
	cmd.SetResult(SuccessResult)

	return nil
}

func (cmd *defaultDeleteServer) isWorkDirForbiddenToRemove(path string) bool {
	path = filepath.Clean(path)
	if path == cmd.cfg.WorkPath || path == cmd.cfg.SteamCMDPath || path == "/" {
		return true
	}

	return false
}

//go:build linux || darwin

package processmanager

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/user"
	"sort"
	"strconv"
	"time"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/pkg/logger"
	"github.com/gameap/daemon/pkg/shellquote"
	"github.com/pkg/errors"
	"golang.org/x/sync/errgroup"
)

const (
	defaultWidth        = 200
	defaultHistoryLimit = 30000
)

type Tmux struct {
	cfg              *config.Config
	executor         contracts.Executor
	detailedExecutor contracts.Executor
}

func NewTmux(cfg *config.Config, executor, detailedExecutor contracts.Executor) *Tmux {
	return &Tmux{
		cfg:              cfg,
		executor:         executor,
		detailedExecutor: detailedExecutor,
	}
}

func (pm *Tmux) Install(_ context.Context, _ *domain.Server, _ io.Writer) (domain.Result, error) {
	// Nothing to do here
	return domain.SuccessResult, nil
}

func (pm *Tmux) Uninstall(_ context.Context, _ *domain.Server, _ io.Writer) (domain.Result, error) {
	// Nothing to do here
	return domain.SuccessResult, nil
}

func (pm *Tmux) Start(
	ctx context.Context, server *domain.Server, out io.Writer,
) (domain.Result, error) {
	args, err := domain.BuildCommandArgs(pm.cfg, server, pm.cfg.Scripts.Start, server.StartCommand())
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to build command")
	}

	env, err := server.EnvironmentVars(pm.cfg)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to build server environment")
	}

	// The environment cannot be handed over through ExecutorOptions: the session
	// is created inside the shared "gameap" tmux server started once by su, so a
	// new window inherits that server's environment and not the environment of
	// the tmux new-session client. Prefixing the session command with env is the
	// only way that works on every tmux version.
	//
	// tmux runs the session command through a shell, so serialize the argument
	// vector with POSIX quoting: the shell parses it back into exactly these
	// arguments, keeping every value a single argument.
	startCmd := shellquote.Join(withEnvPrefix(env, args)...)

	options, err := pm.executeOptions(server)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "invalid server configuration")
	}

	err = pm.makeTmuxInitialSession(ctx, server, out)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to create initial tmux session")
	}

	// Kill legacy UUID-based session if it exists and differs from new XID-based name
	sessionName := pm.sessionName(server)
	legacyName := pm.legacySessionName(server)
	if legacyName != sessionName {
		_, _ = pm.detailedExecutor.ExecWithWriter(
			ctx, fmt.Sprintf(`tmux kill-session -t %s`, legacyName), io.Discard, options,
		)
	}

	result, err := pm.detailedExecutor.ExecWithWriterArgs(
		ctx,
		[]string{
			"tmux", "new-session", "-d",
			"-s", sessionName,
			"-x", strconv.Itoa(defaultWidth),
			startCmd,
		},
		out,
		options,
	)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to exec command")
	}

	// Ignore result because it is not important for us
	_, err = pm.detailedExecutor.ExecWithWriter(
		ctx,
		fmt.Sprintf(`tmux set-option -g history-limit %d`, defaultHistoryLimit),
		out,
		options,
	)
	if err != nil {
		logger.Logger(ctx).WithError(err).Warn("Failed to set history limit")
	}

	return domain.Result(result), nil
}

func (pm *Tmux) Stop(
	ctx context.Context, server *domain.Server, out io.Writer,
) (domain.Result, error) {
	options, err := pm.executeOptions(server)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "invalid server configuration")
	}

	sessionName := pm.resolveSessionName(ctx, server, options)

	result, err := pm.detailedExecutor.ExecWithWriter(
		ctx,
		fmt.Sprintf(`tmux kill-session -t %s`, sessionName),
		out,
		options,
	)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to exec command")
	}

	return domain.Result(result), nil
}

func (pm *Tmux) Restart(
	ctx context.Context, server *domain.Server, out io.Writer,
) (domain.Result, error) {
	statusResult, err := pm.Status(ctx, server, out)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to get server status")
	}

	if statusResult == domain.SuccessResult {
		_, err = pm.Stop(ctx, server, out)
		if err != nil {
			return domain.ErrorResult, errors.WithMessage(err, "failed to stop server")
		}
	}

	return pm.Start(ctx, server, out)
}

func (pm *Tmux) Status(
	ctx context.Context, server *domain.Server, out io.Writer,
) (domain.Result, error) {
	options, err := pm.executeOptions(server)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "invalid server configuration")
	}

	sessionName := pm.resolveSessionName(ctx, server, options)

	result, err := pm.detailedExecutor.ExecWithWriter(
		ctx,
		fmt.Sprintf(`tmux has-session -t %s`, sessionName),
		out,
		options,
	)
	if err != nil {
		return domain.UnknownResult, errors.WithMessage(err, "failed to exec command")
	}

	return statusFromExitCode(result)
}

// GetOutput writes the visible part of the pane of the game server to out, or
// its end. The tmux server that prints it runs as the user of the game server,
// so how much of it is read, and for how long, is bounded, see
// runConsoleCommand.
func (pm *Tmux) GetOutput(
	ctx context.Context, server *domain.Server, out io.Writer,
) (domain.Result, error) {
	return readConsoleCommand(ctx, server, out, pm.capturePane)
}

func (pm *Tmux) capturePane(
	ctx context.Context, server *domain.Server, out io.Writer,
) (domain.Result, error) {
	options, err := pm.executeOptions(server)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "invalid server configuration")
	}

	sessionName := pm.resolveSessionName(ctx, server, options)

	result, err := pm.executor.ExecWithWriter(
		ctx,
		fmt.Sprintf(`tmux capture-pane -t %s -p`, sessionName),
		out,
		options,
	)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to exec command")
	}

	return domain.Result(result), nil
}

func (pm *Tmux) SendInput(
	ctx context.Context, input string, server *domain.Server, out io.Writer,
) (domain.Result, error) {
	options, err := pm.executeOptions(server)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "invalid server configuration")
	}

	sessionName := pm.resolveSessionName(ctx, server, options)

	result, err := pm.detailedExecutor.ExecWithWriterArgs(
		ctx,
		[]string{"tmux", "send-keys", "-t", sessionName, input, "ENTER"},
		out,
		options,
	)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to exec command")
	}

	return domain.Result(result), nil
}

func (pm *Tmux) makeTmuxInitialSession(ctx context.Context, server *domain.Server, out io.Writer) error {
	defaultOptions, err := pm.executeOptions(server)
	if err != nil {
		return errors.WithMessage(err, "invalid server configuration")
	}

	_, result, err := pm.detailedExecutor.Exec(
		ctx,
		"tmux has-session -t gameap",
		defaultOptions,
	)
	if err != nil {
		return errors.WithMessage(err, "failed to exec command")
	}

	if domain.Result(result) == domain.SuccessResult {
		return nil
	}

	runAsUser := server.User()
	if runAsUser == "" {
		currentUser, err := user.Current()
		if err != nil {
			return errors.WithMessage(err, "failed to get current user")
		}

		runAsUser = currentUser.Username
	}

	// su runs as root, so it is looked up in PATH alone and must be root's
	// own (see components.ExecWithWriterArgs), and it starts in / rather than
	// in the temporary directory, which every user of the host writes to.
	result, err = pm.detailedExecutor.ExecWithWriterArgs(
		ctx,
		[]string{"su", runAsUser, "-c", "tmux new -d -s gameap"},
		out,
		contracts.ExecutorOptions{
			WorkDir: "/",
		},
	)

	if err != nil {
		return errors.WithMessage(err, "failed to exec init tmux session command")
	}

	if domain.Result(result) != domain.SuccessResult {
		return errors.New("failed to create initial tmux session")
	}

	return nil
}

func (pm *Tmux) executeOptions(server *domain.Server) (contracts.ExecutorOptions, error) {
	systemUser, err := serverUser(server)
	if err != nil {
		return contracts.ExecutorOptions{}, err
	}

	workDir, err := server.ProcessWorkDir(pm.cfg)
	if err != nil {
		return contracts.ExecutorOptions{}, errors.WithMessage(err, "failed to resolve server process work directory")
	}

	return contracts.ExecutorOptions{
		WorkDir:         workDir,
		FallbackWorkDir: systemUser.HomeDir,
		UID:             systemUser.Uid,
		GID:             systemUser.Gid,
	}, nil
}

// withEnvPrefix prepends an env invocation that sets the given variables for the
// command. Keys are sorted so the resulting command line is deterministic.
func withEnvPrefix(env map[string]string, args []string) []string {
	if len(env) == 0 {
		return args
	}

	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	prefixed := make([]string, 0, len(keys)+len(args)+2)
	prefixed = append(prefixed, "env", "--")
	for _, k := range keys {
		prefixed = append(prefixed, k+"="+env[k])
	}

	return append(prefixed, args...)
}

func (pm *Tmux) sessionName(server *domain.Server) string {
	return server.XID()
}

func (pm *Tmux) legacySessionName(server *domain.Server) string {
	return server.UUID()
}

func (pm *Tmux) resolveSessionName(
	ctx context.Context, server *domain.Server, options contracts.ExecutorOptions,
) string {
	name := pm.sessionName(server)
	legacyName := pm.legacySessionName(server)
	if name == legacyName {
		return name
	}

	// Only the exit code of a probe counts. What it prints comes from the tmux
	// server, which runs as the user of the game server, and is not kept.
	exitCode, err := pm.detailedExecutor.ExecWithWriter(
		ctx, fmt.Sprintf(`tmux has-session -t %s`, name), io.Discard, options,
	)
	if err == nil && exitCode == 0 {
		return name
	}

	exitCode, err = pm.detailedExecutor.ExecWithWriter(
		ctx, fmt.Sprintf(`tmux has-session -t %s`, legacyName), io.Discard, options,
	)
	if err == nil && exitCode == 0 {
		return legacyName
	}

	return name
}

func (pm *Tmux) Attach(
	ctx context.Context, server *domain.Server, in io.Reader, out io.Writer,
) error {
	options, err := pm.executeOptions(server)
	if err != nil {
		return errors.WithMessage(err, "invalid server configuration")
	}

	sessionName := pm.resolveSessionName(ctx, server, options)

	result, err := pm.detailedExecutor.ExecWithWriter(
		ctx, fmt.Sprintf("tmux has-session -t %s", sessionName), io.Discard, options,
	)
	if err != nil {
		return errors.WithMessage(err, "failed to check session status")
	}
	if domain.Result(result) != domain.SuccessResult {
		return ErrServiceNotRunning
	}

	pipeFile, err := os.CreateTemp("", "gameap-tmux-attach-*")
	if err != nil {
		return errors.WithMessage(err, "failed to create pipe file")
	}
	pipePath := pipeFile.Name()

	// The tmux server runs `cat >> pipePath` as the user the commands here run
	// as. The file keeps the permissions 0600 CreateTemp gives it, and goes to
	// that user through its descriptor. It used to be made 0666 by its name:
	// every user of the host could read the console from it and put lines of
	// their own in front of the panel, and in a temporary directory that
	// others can write to, the chmod would follow a link put in its place.
	if err := giveToUser(pipeFile, options.UID, options.GID); err != nil {
		_ = pipeFile.Close()
		_ = os.Remove(pipePath)

		return errors.WithMessage(err, "failed to give the pipe file to the user of the server")
	}

	_, err = pm.detailedExecutor.ExecWithWriter(
		ctx,
		fmt.Sprintf("tmux pipe-pane -t %s 'cat >> %s'", sessionName, pipePath),
		io.Discard,
		options,
	)
	if err != nil {
		_ = pipeFile.Close()
		_ = os.Remove(pipePath)
		return errors.WithMessage(err, "failed to start pipe-pane")
	}

	lines := make(chan string, 1)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(in)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
	}()

	g, gctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		<-gctx.Done()
		_ = pipeFile.Close()
		return nil
	})

	g.Go(func() error {
		for {
			select {
			case <-gctx.Done():
				return nil
			case line, ok := <-lines:
				if !ok {
					return nil
				}
				_, sendErr := pm.detailedExecutor.ExecWithWriterArgs(
					gctx,
					[]string{"tmux", "send-keys", "-t", sessionName, line, "ENTER"},
					io.Discard,
					options,
				)
				if sendErr != nil {
					if errors.Is(sendErr, context.Canceled) {
						return nil
					}
					return errors.WithMessage(sendErr, "failed to send input")
				}
			}
		}
	})

	g.Go(func() error {
		buf := make([]byte, 4096)
		for {
			n, readErr := pipeFile.Read(buf)
			if n > 0 {
				if _, writeErr := out.Write(buf[:n]); writeErr != nil {
					return errors.WithMessage(writeErr, "failed to write output")
				}
			}
			if readErr != nil {
				if errors.Is(readErr, os.ErrClosed) {
					return nil
				}
				if readErr == io.EOF {
					select {
					case <-gctx.Done():
						return nil
					case <-time.After(200 * time.Millisecond):
						continue
					}
				}
				return errors.WithMessage(readErr, "failed to read pipe file")
			}
		}
	})

	g.Go(func() error {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-gctx.Done():
				return nil
			case <-ticker.C:
				s, _ := pm.detailedExecutor.ExecWithWriter(
					gctx, fmt.Sprintf("tmux has-session -t %s", sessionName), io.Discard, options,
				)
				if domain.Result(s) != domain.SuccessResult {
					return nil
				}
			}
		}
	})

	waitErr := g.Wait()

	_, _ = pm.detailedExecutor.ExecWithWriter(
		context.Background(),
		fmt.Sprintf("tmux pipe-pane -t %s", sessionName),
		io.Discard,
		options,
	)
	_ = os.Remove(pipePath)

	if waitErr != nil && !errors.Is(waitErr, context.Canceled) {
		return waitErr
	}

	return nil
}

func (pm *Tmux) HasOwnInstallation(_ *domain.Server) bool {
	return false
}

// Metrics returns only the cached process-active gauge for now. Tmux sessions
// hold child PIDs needed for resource stats; richer metrics are tracked as a
// follow-up.
func (pm *Tmux) Metrics(_ context.Context, server *domain.Server) ([]domain.Metric, error) {
	return []domain.Metric{livenessMetric(server, time.Now())}, nil
}

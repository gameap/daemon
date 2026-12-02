//go:build linux

package processmanager

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/pkg/logger"
	"github.com/pkg/errors"
	"golang.org/x/sync/errgroup"
)

// systemdServicesDir is the directory the units of the system scope are
// written to, a variable so that tests can load the process manager with units
// of their own.
var systemdServicesDir = "/etc/systemd/system"

const (
	systemdFilesDir        = ".systemd-services"
	systemdUserUnitSubpath = ".config/systemd/user"
	servicePrefix          = "gameap-server-"

	scopeSystem = "system"
	scopeUser   = "user"

	systemTarget = "multi-user.target"
	userTarget   = "default.target"

	outputSizeLimit = 30000

	stopTickerInterval = 500 * time.Millisecond
	stopTimeout        = 1 * time.Minute

	// logLookInterval is how often an attach that has read all of the console
	// log looks whether a new log has taken its place.
	logLookInterval = time.Second

	// Restart pacing written into generated units. Seconds, because that is the
	// unit systemd assumes for a bare number.
	unitRestartSec         = 5
	unitStartLimitInterval = 300
	unitStartLimitBurst    = 20
)

type SystemD struct {
	cfg      *config.Config
	executor contracts.Executor

	scope          string
	servicesDir    string
	runtimeEnv     map[string]string
	daemonUsername string

	lingerOnce sync.Once

	cpuSamplesMu sync.Mutex
	cpuSamples   map[string]systemdCPUSample
}

func NewSystemD(cfg *config.Config, _, detailedExecutor contracts.Executor) *SystemD {
	pm := &SystemD{
		cfg:         cfg,
		executor:    detailedExecutor,
		scope:       scopeSystem,
		servicesDir: systemdServicesDir,
		cpuSamples:  make(map[string]systemdCPUSample),
	}

	if cfg != nil && cfg.ProcessManager.Config["scope"] == scopeUser {
		pm.scope = scopeUser
		pm.initUserScope()
	}

	return pm
}

func (pm *SystemD) initUserScope() {
	cur, err := user.Current()
	if err != nil {
		logger.Warn(context.Background(), errors.WithMessage(err, "failed to resolve current user for systemd user scope"))
		return
	}

	pm.daemonUsername = cur.Username
	pm.servicesDir = filepath.Join(cur.HomeDir, systemdUserUnitSubpath)
	if err := os.MkdirAll(pm.servicesDir, 0o755); err != nil {
		logger.Warn(
			context.Background(),
			errors.WithMessagef(err, "failed to create systemd user unit dir %s", pm.servicesDir),
		)
	}

	pm.runtimeEnv = resolveSystemdUserEnv(cur)
}

func resolveSystemdUserEnv(cur *user.User) map[string]string {
	env := map[string]string{}

	if v := os.Getenv("XDG_RUNTIME_DIR"); v != "" {
		if _, err := os.Stat(v); err == nil { //nolint:gosec // user-owned runtime dir from env
			env["XDG_RUNTIME_DIR"] = v
		}
	}

	if _, ok := env["XDG_RUNTIME_DIR"]; !ok {
		candidate := fmt.Sprintf("/run/user/%s", cur.Uid)
		if _, err := os.Stat(candidate); err == nil {
			env["XDG_RUNTIME_DIR"] = candidate
		} else {
			logger.Warn(
				context.Background(),
				errors.WithMessagef(
					err,
					"XDG_RUNTIME_DIR not resolved (tried env + %s); systemctl --user may fail",
					candidate,
				),
			)
		}
	}

	if v := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); v != "" {
		env["DBUS_SESSION_BUS_ADDRESS"] = v
	} else if runtimeDir, ok := env["XDG_RUNTIME_DIR"]; ok {
		env["DBUS_SESSION_BUS_ADDRESS"] = "unix:path=" + filepath.Join(runtimeDir, "bus")
	}

	return env
}

func (pm *SystemD) isUserScope() bool {
	return pm.scope == scopeUser
}

func (pm *SystemD) systemctl(action, target string) string {
	prefix := "systemctl"
	if pm.isUserScope() {
		prefix = "systemctl --user"
	}

	if target == "" {
		return prefix + " " + action
	}
	return prefix + " " + action + " " + target
}

func (pm *SystemD) execOpts() contracts.ExecutorOptions {
	opts := contracts.ExecutorOptions{
		WorkDir: pm.cfg.WorkDir(),
	}
	if len(pm.runtimeEnv) > 0 {
		opts.Env = pm.runtimeEnv
	}
	return opts
}

func (pm *SystemD) requireUserMatch(server *domain.Server) error {
	if !pm.isUserScope() {
		return nil
	}

	requested := server.User()
	if requested == "" || requested == pm.daemonUsername {
		return nil
	}

	return errors.WithMessagef(
		ErrUserMismatch,
		"server requests user %q but daemon runs as %q",
		requested, pm.daemonUsername,
	)
}

func (pm *SystemD) ensureLingerChecked(ctx context.Context, out io.Writer) {
	if !pm.isUserScope() {
		return
	}

	pm.lingerOnce.Do(func() {
		if pm.daemonUsername == "" {
			return
		}

		cmd := fmt.Sprintf("loginctl show-user %s --property=Linger --value", pm.daemonUsername)
		output, code, err := pm.executor.Exec(ctx, cmd, pm.execOpts())
		if err != nil {
			logger.WithError(ctx, err).Warn("failed to check linger state for systemd user scope")
			return
		}
		if code != 0 {
			return
		}

		if strings.TrimSpace(string(output)) != "yes" {
			msg := fmt.Sprintf(
				"linger is disabled for user %q; user services will be killed at logout. "+
					"Enable with: sudo loginctl enable-linger %s",
				pm.daemonUsername, pm.daemonUsername,
			)
			logger.Logger(ctx).Warn(msg)
			if out != nil {
				_, _ = out.Write([]byte(msg + "\n"))
			}
		}
	})
}

func (pm *SystemD) Install(
	_ context.Context, server *domain.Server, _ io.Writer,
) (domain.Result, error) {
	if err := pm.requireUserMatch(server); err != nil {
		return domain.ErrorResult, err
	}

	return domain.SuccessResult, nil
}

func (pm *SystemD) Uninstall(
	ctx context.Context, server *domain.Server, out io.Writer,
) (domain.Result, error) {
	if err := pm.requireUserMatch(server); err != nil {
		return domain.ErrorResult, err
	}
	pm.ensureLingerChecked(ctx, out)

	resolvedServiceName := pm.resolveServiceName(server)

	s, err := pm.status(ctx, resolvedServiceName, out)
	if err != nil {
		_, _ = out.Write([]byte("Failed to get service status: " + err.Error() + "\n"))
		logger.WithError(ctx, err).Warn("failed to get service status")
	} else if s == domain.SuccessResult {
		_, _ = out.Write([]byte("Service " + resolvedServiceName + " is running, stopping it first\n"))

		result, err := pm.Stop(ctx, server, out)
		if err != nil {
			_, _ = out.Write([]byte("Failed to stop service: " + err.Error() + "\n"))
			logger.WithError(ctx, err).Warn("failed to stop service")
		}

		if result != domain.SuccessResult {
			_, _ = out.Write([]byte("Failed to stop service, exit code: " + fmt.Sprint(result) + "\n"))
			logger.Logger(ctx).Warn("failed to stop service, exit code: " + fmt.Sprint(result))
		}
	}

	// Remove both XID-based and legacy UUID-based files
	for _, socketFile := range []string{pm.socketFile(server), pm.legacySocketFile(server)} {
		_, _ = out.Write([]byte("Removing socket file at " + socketFile + "\n"))
		if err := os.Remove(socketFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			_, _ = out.Write([]byte("Failed to remove socket file: " + err.Error() + "\n"))
			logger.WithError(ctx, err).Warn("failed to remove socket file")
		}
	}

	for _, serviceFile := range []string{pm.serviceFile(server), pm.legacyServiceFile(server)} {
		_, _ = out.Write([]byte("Removing service file at " + serviceFile + "\n"))
		if err := os.Remove(serviceFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			_, _ = out.Write([]byte("Failed to remove service file: " + err.Error() + "\n"))
			logger.WithError(ctx, err).Warn("failed to remove service file")
		}
	}

	err = pm.daemonReload(ctx)
	if err != nil {
		_, _ = out.Write([]byte("Failed to daemon-reload: " + err.Error() + "\n"))
		logger.Logger(ctx).WithError(err).Warn("Failed to daemon-reload")
	}

	return domain.SuccessResult, nil
}

func (pm *SystemD) Start(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	if err := pm.requireUserMatch(server); err != nil {
		return domain.ErrorResult, err
	}
	pm.ensureLingerChecked(ctx, out)

	// Clean up legacy UUID-based service/socket files if they differ from new XID-based names
	if pm.legacyServiceFile(server) != pm.serviceFile(server) {
		_ = os.Remove(pm.legacyServiceFile(server))
		_ = os.Remove(pm.legacySocketFile(server))
	}

	if err := pm.resetLog(ctx, server); err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to reset the console log")
	}

	if err := pm.resetStdin(ctx, server, out); err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to reset stdin FIFO")
	}

	return pm.command(ctx, server, "start", out)
}

// resetStdin drops the stdin FIFO of a previous run, so that input queued while
// the server was down is not replayed into the new process.
//
// The FIFO belongs to the socket unit: systemd keeps the descriptor open for as
// long as the socket is active and hands that same descriptor to the service as
// stdin. A server that exited on its own leaves its socket listening, so
// unlinking only the path would start the service on the orphaned inode while
// SendInput keeps opening a path that no longer exists. Stopping the socket
// first makes the start that follows recreate the FIFO. A running service is
// left alone: taking the FIFO away would cut its console input.
func (pm *SystemD) resetStdin(ctx context.Context, server *domain.Server, out io.Writer) error {
	serviceStatus, err := pm.status(ctx, pm.resolveServiceName(server), out)
	if err != nil {
		return errors.WithMessage(err, "failed to get service status")
	}
	if serviceStatus == domain.SuccessResult {
		return nil
	}

	socketName := pm.resolveSocketName(server)

	socketStatus, err := pm.status(ctx, socketName, out)
	if err != nil {
		return errors.WithMessage(err, "failed to get socket status")
	}
	if socketStatus == domain.SuccessResult {
		// A stop that did not succeed leaves the socket listening, so the FIFO
		// has to stay: unlinking it now would start the service on the orphaned
		// inode that SendInput can no longer reach.
		result, err := pm.executor.ExecWithWriter(ctx, pm.systemctl("stop", socketName), out, pm.execOpts())
		if err != nil {
			return errors.WithMessagef(err, "failed to stop socket %s", socketName)
		}
		if domain.Result(result) != domain.SuccessResult {
			return errors.WithMessagef(
				ErrSocketStopFailed, "systemctl stop %s exited with code %d", socketName, result,
			)
		}
	}

	return pm.removeStdin(ctx, server)
}

func (pm *SystemD) Stop(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	if err := pm.requireUserMatch(server); err != nil {
		return domain.ErrorResult, err
	}
	pm.ensureLingerChecked(ctx, out)

	socketName := pm.resolveSocketName(server)
	serviceName := pm.resolveServiceName(server)

	_, err := pm.executor.ExecWithWriter(
		ctx,
		pm.systemctl("stop", socketName),
		out,
		pm.execOpts(),
	)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to exec command")
	}

	result, err := pm.executor.ExecWithWriter(
		ctx,
		pm.systemctl("stop", serviceName),
		out,
		pm.execOpts(),
	)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to exec command")
	}

	if result != 0 {
		return domain.Result(result), nil
	}

	_, _ = out.Write([]byte("Waiting for service to stop...\n"))
	if err := pm.waitForServiceStopped(ctx, server, serviceName, out); err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to wait for service to stop")
	}

	_, _ = out.Write([]byte("Service stopped\n"))
	return domain.SuccessResult, nil
}

func (pm *SystemD) waitForServiceStopped(
	ctx context.Context, _ *domain.Server, serviceName string, out io.Writer,
) error {
	ticker := time.NewTicker(stopTickerInterval)
	defer ticker.Stop()

	timeout := time.After(stopTimeout)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout:
			return errors.New("timeout waiting for service to stop")
		case <-ticker.C:
			status, _ := pm.status(ctx, serviceName, out)
			if status == domain.ErrorResult {
				// Service is not running (stopped)
				return nil
			}
		}
	}
}

func (pm *SystemD) Restart(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	if err := pm.requireUserMatch(server); err != nil {
		return domain.ErrorResult, err
	}
	pm.ensureLingerChecked(ctx, out)

	return pm.command(ctx, server, "restart", out)
}

func (pm *SystemD) command(
	ctx context.Context, server *domain.Server, command string, out io.Writer,
) (domain.Result, error) {
	// Stop and remove legacy UUID-based service/socket if they differ from new XID-based names
	if pm.legacyServiceFile(server) != pm.serviceFile(server) {
		legacyServiceName := pm.legacyServiceName(server)
		legacySocketName := pm.legacySocketName(server)
		if _, err := os.Stat(pm.legacyServiceFile(server)); err == nil {
			_, _ = pm.executor.ExecWithWriter(ctx, pm.systemctl("stop", legacySocketName), out, pm.execOpts())
			_, _ = pm.executor.ExecWithWriter(ctx, pm.systemctl("stop", legacyServiceName), out, pm.execOpts())
			_ = os.Remove(pm.legacyServiceFile(server))
			_ = os.Remove(pm.legacySocketFile(server))
		}
	}

	// systemd does not create the directory of the log it appends to: the
	// service would fail to start without it.
	if !pm.isUserScope() {
		if _, err := pm.consoleDir(); err != nil {
			return domain.ErrorResult, err
		}
	}

	// Whether the unit written below runs the game server as the same user as
	// the unit it replaces, see renewLogForTheUnit.
	sameUser := true
	if command == "start" && !pm.isUserScope() {
		sameUser = pm.unitRunsAs(server)
	}

	err := pm.makeService(ctx, server, out)
	if err != nil {
		return domain.ErrorResult, errors.WithMessagef(err, "failed to make service for server %d", server.ID())
	}

	serviceName := pm.serviceName(server)
	socketName := pm.socketName(server)

	s, err := pm.status(ctx, socketName, out)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to get status")
	}

	// The socket unit is written only while it does not listen. On the
	// daemon-reload that follows, systemd drops the FIFO of a listening socket
	// whose ListenFIFO= changed, and the service would then start without its
	// standard input and fail. A socket an older daemon wrote keeps its FIFO in
	// the work directory until the next start, which stops the socket first.
	if s != domain.SuccessResult {
		err := pm.makeSocket(ctx, server)
		if err != nil {
			return domain.ErrorResult, errors.WithMessage(err, "failed to make socket")
		}
	}

	err = pm.daemonReload(ctx)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to daemon-reload")
	}

	if s != domain.SuccessResult {
		_, err = pm.executor.ExecWithWriter(
			ctx,
			pm.systemctl("start", socketName),
			out,
			pm.execOpts(),
		)
		if err != nil {
			return domain.ErrorResult, errors.WithMessage(err, "failed to exec command")
		}
	}

	// A unit that exhausted its start limit stays in failed, and systemd then
	// refuses every further start with "start request repeated too quickly"
	// until the failure is cleared. Clearing it here is what lets both the
	// operator and the servers loop start a server that crash-looped earlier.
	// reset-failed on a healthy unit is a no-op.
	_, _, err = pm.executor.Exec(ctx, pm.systemctl("reset-failed", serviceName), pm.execOpts())
	if err != nil {
		logger.WithError(ctx, err).Debug("failed to reset unit failure state")
	}

	// A restart gets a new log as a start does, see newLog: systemd opens the
	// log anew for the game server it restarts, and the log of the previous run
	// may belong to the user the game server ran as before. A start of a
	// running service gets one when its units now run the game server as
	// another user, see renewLogForTheUnit. The log is made once the units are
	// loaded, so that any start systemd makes on its own from then on runs as
	// the user the new log is given to.
	if !pm.isUserScope() {
		var logErr error

		switch command {
		case "restart":
			logErr = pm.newLog(ctx, server)
		case "start":
			logErr = pm.renewLogForTheUnit(ctx, server, sameUser)
		}

		if logErr != nil {
			return domain.ErrorResult, errors.WithMessage(logErr, "failed to make a new console log")
		}
	}

	result, err := pm.executor.ExecWithWriter(
		ctx,
		pm.systemctl(command, serviceName),
		out,
		pm.execOpts(),
	)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to exec command")
	}

	return domain.Result(result), nil
}

func (pm *SystemD) daemonReload(ctx context.Context) error {
	_, _, err := pm.executor.Exec(
		ctx,
		pm.systemctl("daemon-reload", ""),
		pm.execOpts(),
	)
	return err
}

// reloadUnits has systemd load the units anew, as daemonReload does, and fails
// unless systemctl exits with 0 as well: systemd goes on with the units it has
// loaded until a reload succeeds.
func (pm *SystemD) reloadUnits(ctx context.Context) error {
	output, code, err := pm.executor.Exec(ctx, pm.systemctl("daemon-reload", ""), pm.execOpts())
	if err != nil {
		return errors.WithMessage(err, "failed to run systemctl daemon-reload")
	}

	if code != 0 {
		what := fmt.Sprintf("systemctl daemon-reload exited with code %d", code)
		if said := strings.TrimSpace(string(output)); said != "" {
			what += ": " + said
		}

		return errors.WithMessage(ErrDaemonReloadFailed, what)
	}

	return nil
}

func (pm *SystemD) Status(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	return pm.status(ctx, pm.resolveServiceName(server), out)
}

// status reports whether the unit is up.
//
// The unit state is read with `systemctl show` rather than from the exit code of
// `systemctl status`. Units generated for autostarting servers carry
// Restart=always, and between a crash and the next start systemd holds them in
// activating/auto-restart. That state is indistinguishable from a stopped unit
// by exit code alone, so the daemon would report the server offline and race
// systemd to start it. Reading ActiveState keeps the two supervisors from
// fighting: while systemd is bringing the unit back the server counts as up,
// and the daemon steps in only once systemd has given up and left the unit
// inactive or failed.
func (pm *SystemD) status(ctx context.Context, name string, out io.Writer) (domain.Result, error) {
	cmd := pm.systemctl("show", name) + " --property=LoadState,ActiveState,SubState,Result"

	output, code, err := pm.executor.Exec(ctx, cmd, pm.execOpts())
	if err != nil {
		return domain.UnknownResult, errors.WithMessage(err, "failed to exec command")
	}
	if code != 0 {
		return domain.UnknownResult, errors.WithMessagef(
			ErrStatusUndetermined, "systemctl show exited with code %d", code,
		)
	}

	props := parseSystemctlProperties(output)

	_, _ = out.Write([]byte(fmt.Sprintf(
		"Unit %s: load=%s active=%s sub=%s result=%s\n",
		name, props["LoadState"], props["ActiveState"], props["SubState"], props["Result"],
	)))

	if props["LoadState"] == "not-found" {
		return domain.ErrorResult, nil
	}

	switch props["ActiveState"] {
	case "active", "activating", "reloading", "deactivating":
		return domain.SuccessResult, nil
	case "inactive", "failed":
		return domain.ErrorResult, nil
	case "":
		return domain.UnknownResult, errors.WithMessagef(
			ErrStatusUndetermined, "systemctl show reported no ActiveState for %s", name,
		)
	}

	return domain.UnknownResult, errors.WithMessagef(
		ErrStatusUndetermined, "unknown ActiveState %q for %s", props["ActiveState"], name,
	)
}

func parseSystemctlProperties(raw []byte) map[string]string {
	props := make(map[string]string, 4)

	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}

		props[line[:eq]] = line[eq+1:]
	}

	return props
}

func (pm *SystemD) GetOutput(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	f, err := pm.openLog(server)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to open file")
	}

	defer func() {
		err := f.Close()
		if err != nil {
			logger.Warn(ctx, errors.WithMessage(err, "failed to close file"))
		}
	}()

	// The game server can make its log grow while it is read, through the
	// descriptors systemd gave it, the moment the daemon opens the log. What
	// is read is the end of the log as it was when the read began.
	err = copyLogEnd(out, f, outputSizeLimit)
	if err != nil {
		return domain.ErrorResult, err
	}

	return domain.SuccessResult, nil
}

func (pm *SystemD) SendInput(
	ctx context.Context, input string, server *domain.Server, _ io.Writer,
) (domain.Result, error) {
	f, err := pm.openInput(server)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to open file")
	}

	defer func() {
		err := f.Close()
		if err != nil {
			logger.Warn(ctx, errors.WithMessage(err, "failed to close file"))
		}
	}()

	_, err = f.WriteString(input + "\n")
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to write to file")
	}

	return domain.SuccessResult, nil
}

// makeService writes the unit file for the server.
//
// The content is built before anything on disk is touched, and it lands through
// a temporary file in the same directory followed by a rename. Truncating the
// unit first would leave a zero-byte file behind whenever building the content
// fails — on a missing game binary, say — and because daemon-reload is global,
// the next start of any other server would load that empty unit.
func (pm *SystemD) makeService(_ context.Context, server *domain.Server, out io.Writer) error {
	c, err := pm.buildServiceConfig(server)
	if err != nil {
		return errors.WithMessage(err, "failed to build service config")
	}

	serviceFile := pm.serviceFile(server)

	_, _ = out.Write([]byte("Creating service file at " + serviceFile + "\n"))
	_, _ = out.Write([]byte("----- BEGIN SERVICE FILE -----\n"))
	_, _ = out.Write([]byte(c + "\n"))
	_, _ = out.Write([]byte("----- END SERVICE FILE -----\n\n\n"))

	if err := writeFileAtomic(serviceFile, []byte(c), 0644); err != nil {
		return errors.WithMessagef(err, "failed to write service file %s", serviceFile)
	}

	return nil
}

func writeFileAtomic(path string, content []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)

	f, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return errors.Wrapf(err, "failed to create temporary file in %s", dir)
	}
	tmpName := f.Name()

	defer func() {
		_ = f.Close()
		_ = os.Remove(tmpName)
	}()

	if _, err := f.Write(content); err != nil {
		return errors.Wrapf(err, "failed to write temporary file %s", tmpName)
	}
	if err := f.Chmod(perm); err != nil {
		return errors.Wrapf(err, "failed to set permissions on %s", tmpName)
	}
	if err := f.Sync(); err != nil {
		return errors.Wrapf(err, "failed to flush %s", tmpName)
	}
	if err := f.Close(); err != nil {
		return errors.Wrapf(err, "failed to close %s", tmpName)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return errors.Wrapf(err, "failed to move %s into place", tmpName)
	}

	return nil
}

//nolint:funlen
func (pm *SystemD) buildServiceConfig(server *domain.Server) (string, error) {
	envVars, err := server.EnvironmentVars(pm.cfg)
	if err != nil {
		return "", errors.WithMessage(err, "failed to build server environment")
	}

	// Sorted so that rewriting the unit for an unchanged server produces an
	// identical file instead of reshuffling the Environment lines every start.
	envKeys := make([]string, 0, len(envVars))
	for key := range envVars {
		envKeys = append(envKeys, key)
	}
	sort.Strings(envKeys)

	// The variables are checked before anything else is built: a variable can
	// reach ExecStart= as well, and the error then names the variable rather
	// than the argument it ended up in.
	for _, key := range envKeys {
		if err := checkUnitValue("variable "+key, key+"="+envVars[key], escapedControlChars); err != nil {
			return "", err
		}
	}

	builder := strings.Builder{}
	builder.Grow(1000)

	// [Unit]
	builder.WriteString("[Unit]\n")

	builder.WriteString("Description=GameAP Server service (UUID ")
	builder.WriteString(server.XID())
	builder.WriteString(")\n")

	builder.WriteString("After=network.target\n")

	builder.WriteString("Wants=network-online.target systemd-networkd-wait-online.service\n")

	// The start rate limit belongs to the unit, not the service: systemd ignores
	// these two keys in [Service] and only warns about them in the journal.
	//
	// It is widened well past the default of 5 starts per 10s. A game server
	// that crashes on a bad map or a bad config trips that default within
	// seconds, after which the unit sits in failed and refuses every further
	// start until something runs reset-failed.
	if server.AutoStartSetting() {
		builder.WriteString("StartLimitIntervalSec=" + strconv.Itoa(unitStartLimitInterval) + "\n")
		builder.WriteString("StartLimitBurst=" + strconv.Itoa(unitStartLimitBurst) + "\n")
	}

	builder.WriteString("\n")

	// [Service]
	builder.WriteString("[Service]\n")

	builder.WriteString("Type=simple\n")

	cmd, err := pm.makeStartCommand(server)
	if err != nil {
		return "", errors.WithMessage(err, "failed to make command")
	}
	builder.WriteString("ExecStart=")
	builder.WriteString(cmd)
	builder.WriteString("\n")

	builder.WriteString("Sockets=")
	builder.WriteString(server.XID())
	builder.WriteString(".socket\n")

	builder.WriteString("StandardInput=socket\n")

	logFile := pm.logFile(server)
	if err := checkUnitValue("the console log path", logFile, ""); err != nil {
		return "", err
	}

	builder.WriteString("StandardOutput=append:")
	builder.WriteString(escapeSpecifiers(logFile))
	builder.WriteString("\n")

	builder.WriteString("StandardError=append:")
	builder.WriteString(escapeSpecifiers(logFile))
	builder.WriteString("\n")

	processWorkDir, err := server.ProcessWorkDir(pm.cfg)
	if err != nil {
		return "", errors.WithMessage(err, "failed to resolve server process work directory")
	}

	if err := checkUnitValue("WorkingDirectory", processWorkDir, ""); err != nil {
		return "", err
	}

	builder.WriteString("WorkingDirectory=")
	builder.WriteString(escapeSpecifiers(processWorkDir))
	builder.WriteString("\n")

	// Supervision follows the server's own autostart preference: a server the
	// operator does not want brought back must stay down after a crash. The
	// persistent setting is read rather than AutoStart(), which also reflects
	// autostart_current and is 0 for the whole duration of a deliberate stop —
	// reading it here would strip supervision from the unit on every stop.
	//
	// The matching start limit is written into [Unit] above.
	if server.AutoStartSetting() {
		builder.WriteString("Restart=always\n")
		builder.WriteString("RestartSec=" + strconv.Itoa(unitRestartSec) + "\n")
	} else {
		builder.WriteString("Restart=no\n")
	}

	// Enable cgroup accounting so the daemon can read CPU/memory/IO/IP/tasks
	// counters via `systemctl show` for metrics. Without these directives
	// systemd reports `[not set]` (or UINT64_MAX) for the corresponding
	// properties.
	builder.WriteString("CPUAccounting=yes\n")
	builder.WriteString("MemoryAccounting=yes\n")
	builder.WriteString("TasksAccounting=yes\n")
	builder.WriteString("IOAccounting=yes\n")
	builder.WriteString("IPAccounting=yes\n")

	if !pm.isUserScope() {
		runAsUser, group, err := pm.userAndGroup(server)
		if err != nil {
			return "", errors.WithMessage(err, "failed to get user")
		}

		if err := checkUnitValue("User", runAsUser, ""); err != nil {
			return "", err
		}

		if err := checkUnitValue("Group", group, ""); err != nil {
			return "", err
		}

		builder.WriteString("User=")
		builder.WriteString(escapeSpecifiers(runAsUser))
		builder.WriteString("\n")

		builder.WriteString("Group=")
		builder.WriteString(escapeSpecifiers(group))
		builder.WriteString("\n")
	}

	// Resource limits
	if server.RAMLimit() > 0 {
		builder.WriteString("MemoryMax=")
		builder.WriteString(strconv.FormatInt(server.RAMLimit(), 10))
		builder.WriteString("\n")
	}

	if server.CPULimit() > 0 {
		// Convert millicores to CPUQuota percentage
		// 1000 millicores = 100% (1 core)
		cpuQuota := server.CPULimit() / 10
		builder.WriteString("CPUQuota=")
		builder.WriteString(strconv.Itoa(cpuQuota))
		builder.WriteString("%\n")
	}

	for _, key := range envKeys {
		builder.WriteString("Environment=")
		builder.WriteString(escapeSystemdEnv(key, envVars[key]))
		builder.WriteString("\n")
	}

	builder.WriteString("\n")

	// [Install]
	builder.WriteString("[Install]\n")

	builder.WriteString("WantedBy=")
	builder.WriteString(pm.installTarget())
	builder.WriteString("\n")

	return builder.String(), nil
}

func (pm *SystemD) installTarget() string {
	if pm.isUserScope() {
		return userTarget
	}
	return systemTarget
}

func (pm *SystemD) makeStartCommand(server *domain.Server) (string, error) {
	args, err := domain.BuildCommandArgs(pm.cfg, server, pm.cfg.Scripts.Start, server.StartCommand())
	if err != nil {
		return "", errors.WithMessage(err, "failed to build command")
	}

	if len(args) == 0 {
		return "", ErrEmptyCommand
	}

	for i, arg := range args {
		if err := checkUnitValue(fmt.Sprintf("argument %d of ExecStart", i), arg, escapedControlChars); err != nil {
			return "", err
		}
	}

	processWorkDir, err := server.ProcessWorkDir(pm.cfg)
	if err != nil {
		return "", errors.WithMessage(err, "failed to resolve server process work directory")
	}

	// systemd expands ExecStart= before it applies WorkingDirectory=, so the unit carries the
	// absolute path rather than the relative one the games catalogue is written with.
	foundPath, err := resolveCommandExecutable(args[0], processWorkDir)
	if err != nil {
		return "", err
	}

	if err := checkUnitValue("the program of ExecStart", foundPath, escapedControlChars); err != nil {
		return "", err
	}

	args[0] = foundPath

	return systemdQuoteArgs(args), nil
}

// escapedControlChars are the control characters a value of ExecStart= or
// Environment= may have. A newline is written as \n in both, and a tab as \t
// in Environment=, see escapeSystemdEnv, and systemd turns them back into the
// characters. A tab in an argument of ExecStart= is written as it is, inside
// the double quotes of the argument, see systemdQuoteArg. Nothing else in a
// unit is read with escapes.
const escapedControlChars = "\t\n"

// checkUnitValue refuses a value for a unit file with a control character in
// it, other than the ones in escaped.
//
// systemd reads a unit line by line, and a line ends at a carriage return or
// a NUL as well as at a newline. Whatever follows one of those in a value is
// a line of its own, so a variable of a game server with one in it could add
// any setting to the unit of its server, such as an ExecStartPre= that runs as
// root. The other control characters are refused as well: none of them
// belongs in a unit, and the unit is written with root's privileges.
func checkUnitValue(field, value, escaped string) error {
	for _, r := range value {
		if unicode.IsControl(r) && !strings.ContainsRune(escaped, r) {
			return errors.WithMessagef(ErrUnitControlCharacter, "%s contains %U", field, r)
		}
	}

	return nil
}

// escapeSpecifiers keeps systemd from expanding specifiers such as %h or %u
// in a value of a setting that has them expanded, such as a path.
func escapeSpecifiers(value string) string {
	return strings.ReplaceAll(value, "%", "%%")
}

// systemdQuoteArgs serializes an argument vector for a systemd ExecStart= line.
// systemd's parser is not a POSIX shell: it performs environment ("$", "${}")
// and specifier ("%") expansion even inside quotes, so those are escaped as "$$"
// and "%%", and each argument is double-quoted when it contains whitespace or
// quoting characters so it stays a single argument. An argument with a
// semicolon is quoted too: a lone unquoted ";" separates two commands.
func systemdQuoteArgs(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = systemdQuoteArg(arg)
	}

	return strings.Join(quoted, " ")
}

func systemdQuoteArg(arg string) string {
	arg = strings.NewReplacer("%", "%%", "$", "$$").Replace(arg)

	if arg == "" {
		return `""`
	}

	if !strings.ContainsAny(arg, " \t\n'\"\\;") {
		return arg
	}

	var b strings.Builder
	b.Grow(len(arg) + 2)
	b.WriteByte('"')

	for i := 0; i < len(arg); i++ {
		switch arg[i] {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteByte(arg[i])
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteByte(arg[i])
		}
	}

	b.WriteByte('"')

	return b.String()
}

// makeSocket writes the socket unit of the server the way makeService writes
// the service unit: the content is built first and lands through a rename.
func (pm *SystemD) makeSocket(_ context.Context, server *domain.Server) error {
	c, err := pm.buildSocketConfig(server)
	if err != nil {
		return errors.WithMessage(err, "failed to build socket config")
	}

	socketFile := pm.socketFile(server)

	if err := writeFileAtomic(socketFile, []byte(c), 0644); err != nil {
		return errors.WithMessagef(err, "failed to write socket file %s", socketFile)
	}

	return nil
}

func (pm *SystemD) buildSocketConfig(server *domain.Server) (string, error) {
	stdinFile := pm.stdinFile(server)
	if err := checkUnitValue("ListenFIFO", stdinFile, ""); err != nil {
		return "", err
	}

	builder := strings.Builder{}
	builder.Grow(1000)

	// [Unit]
	builder.WriteString("[Unit]\n")

	builder.WriteString("Description=GameAP Server socket (UUID ")
	builder.WriteString(server.XID())
	builder.WriteString(")\n\n")

	// [Socket]
	builder.WriteString("[Socket]\n")

	builder.WriteString("ListenFIFO=")
	builder.WriteString(escapeSpecifiers(stdinFile))
	builder.WriteString("\n")

	builder.WriteString("Service=")
	builder.WriteString(servicePrefix)
	builder.WriteString(server.XID())
	builder.WriteString(".service\n")

	return builder.String(), nil
}

// logFile is the console log the service unit of server appends the output
// of the game server to.
func (pm *SystemD) logFile(server *domain.Server) string {
	return pm.consoleFile(server, logFileSuffix)
}

// stdinFile is the FIFO the socket unit of server hands to the game server as
// its standard input.
func (pm *SystemD) stdinFile(server *domain.Server) string {
	return pm.consoleFile(server, stdinFileSuffix)
}

// consoleFile is the console file with suffix of server: in the state
// directory under the system scope, see systemd_files.go, and in the work
// directory under the user scope, where the daemon and the game servers are
// the same user.
func (pm *SystemD) consoleFile(server *domain.Server, suffix string) string {
	if !pm.isUserScope() {
		return filepath.Join(pm.consoleDirPath(), server.XID()+suffix)
	}

	builder := strings.Builder{}
	builder.Grow(100)

	builder.WriteString(pm.cfg.WorkDir())
	builder.WriteRune(filepath.Separator)
	builder.WriteString(systemdFilesDir)
	builder.WriteRune(filepath.Separator)
	builder.WriteString(server.XID())
	builder.WriteString(suffix)

	return builder.String()
}

func (pm *SystemD) serviceName(server *domain.Server) string {
	builder := strings.Builder{}
	builder.Grow(50)

	builder.WriteString(servicePrefix)
	builder.WriteString(server.XID())
	builder.WriteString(".service")

	return builder.String()
}

func (pm *SystemD) serviceFile(server *domain.Server) string {
	return filepath.Join(pm.servicesDir, pm.serviceName(server))
}

func (pm *SystemD) socketName(server *domain.Server) string {
	builder := strings.Builder{}
	builder.Grow(50)

	builder.WriteString(servicePrefix)
	builder.WriteString(server.XID())
	builder.WriteString(".socket")

	return builder.String()
}

func (pm *SystemD) socketFile(server *domain.Server) string {
	return filepath.Join(pm.servicesDir, pm.socketName(server))
}

func (pm *SystemD) legacyServiceName(server *domain.Server) string {
	return servicePrefix + server.UUID() + ".service"
}

func (pm *SystemD) legacySocketName(server *domain.Server) string {
	return servicePrefix + server.UUID() + ".socket"
}

func (pm *SystemD) legacyServiceFile(server *domain.Server) string {
	return filepath.Join(pm.servicesDir, pm.legacyServiceName(server))
}

func (pm *SystemD) legacySocketFile(server *domain.Server) string {
	return filepath.Join(pm.servicesDir, pm.legacySocketName(server))
}

func (pm *SystemD) legacyLogFile(server *domain.Server) string {
	return filepath.Join(pm.cfg.WorkDir(), systemdFilesDir, server.UUID()+".log")
}

func (pm *SystemD) legacyStdinFile(server *domain.Server) string {
	return filepath.Join(pm.cfg.WorkDir(), systemdFilesDir, server.UUID()+".stdin")
}

// resolveServiceName returns the name of the existing systemd service for this server.
// Checks XID-based name first, then falls back to legacy UUID-based name.
func (pm *SystemD) resolveServiceName(server *domain.Server) string {
	name := pm.serviceName(server)
	if _, err := os.Stat(pm.serviceFile(server)); err == nil {
		return name
	}

	legacyName := pm.legacyServiceName(server)
	if _, err := os.Stat(pm.legacyServiceFile(server)); err == nil {
		return legacyName
	}

	return name
}

func (pm *SystemD) resolveSocketName(server *domain.Server) string {
	name := pm.socketName(server)
	if _, err := os.Stat(pm.socketFile(server)); err == nil {
		return name
	}

	legacyName := pm.legacySocketName(server)
	if _, err := os.Stat(pm.legacySocketFile(server)); err == nil {
		return legacyName
	}

	return name
}

func (pm *SystemD) resolveLogFile(server *domain.Server) string {
	logFile := pm.logFile(server)
	if _, err := os.Stat(logFile); err == nil {
		return logFile
	}

	legacyLogFile := pm.legacyLogFile(server)
	if _, err := os.Stat(legacyLogFile); err == nil {
		return legacyLogFile
	}

	return logFile
}

func (pm *SystemD) resolveStdinFile(server *domain.Server) string {
	stdinFile := pm.stdinFile(server)
	if _, err := os.Stat(stdinFile); err == nil {
		return stdinFile
	}

	legacyStdinFile := pm.legacyStdinFile(server)
	if _, err := os.Stat(legacyStdinFile); err == nil {
		return legacyStdinFile
	}

	return stdinFile
}

func (pm *SystemD) userAndGroup(server *domain.Server) (string, string, error) {
	var systemUser *user.User
	var err error

	if server.User() != "" {
		systemUser, err = user.Lookup(server.User())
		if err != nil {
			return "", "", errors.WithMessagef(err, "failed to lookup user %s", server.User())
		}
	} else {
		systemUser, err = user.Current()
		if err != nil {
			return "", "", errors.WithMessage(err, "failed to get current user")
		}
	}

	return systemUser.Username, systemUser.Gid, nil
}

// unitRunsAs tells whether the service unit of server, as it is written now,
// runs the game server as the user server runs as, which is what its User=
// is written from. A server with no unit, or with a unit that has no User=,
// has no other user to tell from it. A unit that cannot be read counts as one
// of another user.
func (pm *SystemD) unitRunsAs(server *domain.Server) bool {
	unit, err := os.ReadFile(pm.serviceFile(server))
	if errors.Is(err, os.ErrNotExist) {
		return true
	}

	if err != nil {
		return false
	}

	runAs, _, err := pm.userAndGroup(server)
	if err != nil {
		return false
	}

	for line := range strings.Lines(string(unit)) {
		if value, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "User="); ok {
			return value == escapeSpecifiers(runAs)
		}
	}

	return true
}

func (pm *SystemD) Attach(
	ctx context.Context, server *domain.Server, in io.Reader, out io.Writer,
) error {
	serviceName := pm.resolveServiceName(server)

	status, err := pm.status(ctx, serviceName, io.Discard)
	if err != nil {
		return errors.WithMessage(err, "failed to check service status")
	}
	if status != domain.SuccessResult {
		return ErrServiceNotRunning
	}

	logFile, err := pm.openLog(server)
	if err != nil {
		return errors.WithMessage(err, "failed to open log file")
	}
	if _, err := logFile.Seek(0, io.SeekEnd); err != nil {
		_ = logFile.Close()
		return errors.WithMessage(err, "failed to seek log file")
	}

	// The input of the system scope opens without waiting, see
	// consoleOpenFlags: the socket unit keeps the FIFO open for reading for as
	// long as it listens.
	var stdinFile *os.File
	if pm.isUserScope() {
		stdinFile, err = pm.openFIFOWithTimeout(ctx, pm.resolveStdinFile(server), 5*time.Second)
	} else {
		stdinFile, err = pm.openInput(server)
	}
	if err != nil {
		_ = logFile.Close()
		return err
	}

	g, gctx := errgroup.WithContext(ctx)

	g.Go(func() error {
		<-gctx.Done()
		_ = stdinFile.Close()
		return nil
	})

	g.Go(func() error {
		buf := make([]byte, 4096)
		for {
			n, readErr := in.Read(buf)
			if n > 0 {
				if _, writeErr := stdinFile.Write(buf[:n]); writeErr != nil {
					if errors.Is(writeErr, os.ErrClosed) {
						return nil
					}
					return errors.WithMessage(writeErr, "failed to write to stdin FIFO")
				}
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrClosedPipe) {
					return nil
				}
				return errors.WithMessage(readErr, "stdin read failed")
			}
		}
	})

	g.Go(func() error {
		return pm.followLog(gctx, server, logFile, out)
	})

	g.Go(func() error {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-gctx.Done():
				return nil
			case <-ticker.C:
				s, _ := pm.status(gctx, serviceName, io.Discard)
				if s != domain.SuccessResult {
					return nil
				}
			}
		}
	})

	err = g.Wait()
	if err != nil && !errors.Is(err, context.Canceled) {
		return err
	}

	return nil
}

// newerLogOf is (*SystemD).newerLog, a variable so that tests can change the
// log of the previous run in the moment an attach finds the log of the next.
var newerLogOf = (*SystemD).newerLog

// followLog copies what is appended to the console log of server to out, from
// where f, the log opened for it, stands, until ctx ends. It closes the logs
// it holds when it returns.
//
// A start or a restart through the daemon puts a new log in place of the one f
// is, see newLog, before systemd stops the game server, which goes on writing
// to f while it stops. Once f has nothing more to read, the log of server is
// looked at about once a second. A new one is taken only once the game server
// of the next run has written to it, which systemd starts only when the one
// of the previous run has ended: f is complete by then. What f holds at that
// moment is read first, in the loop that ends with ctx as every read does, and
// then the new log from its start. Nothing added to f later is read: only
// whoever kept a name of f or a descriptor to it could add it, the tenant of
// the game server included, and it would hold the console on the previous run
// for as long as f grows.
func (pm *SystemD) followLog(ctx context.Context, server *domain.Server, f *os.File, out io.Writer) error {
	// next is the log of the next run once it is found, and left is how much
	// of f is still read before followLog goes on with it.
	var (
		next *os.File
		left int64
	)

	defer func() {
		_ = f.Close()

		if next != nil {
			_ = next.Close()
		}
	}()

	buf := make([]byte, 4096)
	lookedAt := time.Now()

	for ctx.Err() == nil {
		chunk := buf

		if next != nil {
			if left <= 0 {
				_ = f.Close()
				f, next = next, nil

				continue
			}

			chunk = buf[:min(left, int64(len(buf)))]
		}

		n, err := f.Read(chunk)
		if n > 0 {
			if _, writeErr := out.Write(chunk[:n]); writeErr != nil {
				return errors.WithMessage(writeErr, "failed to write output")
			}

			if next != nil {
				left -= int64(n)
			}
		}

		if err == nil {
			continue
		}

		if !errors.Is(err, io.EOF) {
			return errors.WithMessage(err, "failed to read log file")
		}

		// f has become shorter than it was when the next log was found.
		if next != nil {
			left = 0

			continue
		}

		if time.Since(lookedAt) >= logLookInterval {
			lookedAt = time.Now()

			if newer := newerLogOf(pm, server, f); newer != nil {
				next = newer

				left, err = unreadPart(f)
				if err != nil {
					return err
				}

				continue
			}
		}

		select {
		case <-ctx.Done():
		case <-time.After(200 * time.Millisecond):
		}
	}

	return nil
}

// unreadPart tells how much of f lies past where it is read up to.
func unreadPart(f *os.File) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, errors.Wrapf(err, "failed to check %s", f.Name())
	}

	at, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, errors.Wrapf(err, "failed to check %s", f.Name())
	}

	return info.Size() - at, nil
}

// newerLog returns the console log of server, opened for reading, when it is
// another file than f that a game server has written to, and nil when it is
// f, is still empty or cannot be opened.
func (pm *SystemD) newerLog(server *domain.Server, f *os.File) *os.File {
	current, err := f.Stat()
	if err != nil {
		return nil
	}

	next, err := pm.openLog(server)
	if err != nil {
		return nil
	}

	info, err := next.Stat()
	if err != nil || os.SameFile(current, info) || info.Size() == 0 {
		_ = next.Close()

		return nil
	}

	return next
}

func (pm *SystemD) openFIFOWithTimeout(
	ctx context.Context, path string, timeout time.Duration,
) (*os.File, error) {
	type result struct {
		file *os.File
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		ch <- result{f, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return nil, errors.WithMessage(r.err, "failed to open stdin FIFO")
		}
		return r.file, nil
	case <-time.After(timeout):
		return nil, errors.New("timeout opening stdin FIFO: service may not be running")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (pm *SystemD) HasOwnInstallation(_ *domain.Server) bool {
	return false
}

// escapeSystemdEnv formats and escapes an environment variable for systemd.
// Systemd requires proper quoting and escaping of special characters.
// Format: "KEY=value" with proper escaping of quotes, backslashes, and special chars.
func escapeSystemdEnv(key, value string) string {
	var sb strings.Builder
	sb.Grow(len(key) + len(value) + 10)

	sb.WriteByte('"')
	sb.WriteString(key)
	sb.WriteByte('=')

	// Escape special characters in value
	for _, r := range value {
		switch r {
		case '"':
			sb.WriteString("\\\"")
		case '\\':
			sb.WriteString("\\\\")
		case '\n':
			sb.WriteString("\\n")
		case '\t':
			sb.WriteString("\\t")
		case '%':
			sb.WriteString("%%")
		default:
			sb.WriteRune(r)
		}
	}

	sb.WriteByte('"')
	return sb.String()
}

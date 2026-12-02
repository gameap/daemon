//go:build linux || darwin

package processmanager

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/gameap/daemon/pkg/logger"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/pkg/errors"
)

const (
	podmanDefaultStopTimeout = 30 * time.Second
	podmanMaxLogTailLines    = 500
	podmanAPIVersion         = "v4.0.0"
)

var (
	errPodmanInstallationFailed = errors.New("installation failed")
	errPodmanPullImage          = errors.New("failed to pull image")
	errPodmanCreateExec         = errors.New("failed to create exec")
	errPodmanCreateContainer    = errors.New("failed to create container")
	errPodmanStartContainer     = errors.New("failed to start container")
	errPodmanStopContainer      = errors.New("failed to stop container")
	errPodmanRemoveContainer    = errors.New("failed to remove container")
	errPodmanWaitContainer      = errors.New("failed to wait for container")
	errPodmanPutArchive         = errors.New("failed to copy into container")
	errPodmanGetArchive         = errors.New("failed to copy from container")
	errPodmanInfo               = errors.New("failed to get the podman info")
	errPodmanInspectContainer   = errors.New("failed to inspect container")
	errPodmanInspectImage       = errors.New("failed to inspect image")
	errPodmanGetLogs            = errors.New("failed to get logs")

	errImageVolumeUnfilled = errors.New(
		"podman fills a volume the image declares only when it starts the container, and has nothing in it to send before",
	)
)

// Podman metadata configuration keys (same as Docker for compatibility)
const (
	keyPodmanImage                  = "docker_image"
	keyPodmanInstallationImage      = "docker_installation_image"
	keyPodmanInstallationScript     = "docker_installation_script"
	keyPodmanInstallationEntrypoint = "docker_installation_entrypoint"
	keyPodmanInstallationUser       = "docker_installation_user"
	keyPodmanNetworkMode            = "docker_network_mode"
	keyPodmanContainerName          = "docker_container_name"
	keyPodmanCapabilities           = "docker_capabilities"
	keyPodmanPrivileged             = "docker_privileged"
	keyPodmanVolumes                = "docker_volumes"
	keyPodmanDNS                    = "docker_dns"
	keyPodmanWorkDir                = "docker_workdir"
)

type Podman struct {
	cfg        *config.Config
	socketPath string
	httpClient *http.Client
	// streamClient serves the requests that last as long as what they wait
	// for, a container that runs or an image that is pulled. Only the context
	// of the caller bounds them.
	streamClient *http.Client
	// confineOpts name the boundaries a server directory is opened within, see
	// fsutil.OpenDir.
	confineOpts []fsutil.ConfineOption
}

func NewPodman(cfg *config.Config, _, _ contracts.Executor, confineOpts ...fsutil.ConfineOption) *Podman {
	socketPath := getDefaultPodmanSocket(cfg)

	// Create HTTP client with Unix socket transport
	transport := &http.Transport{
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			// Strip "unix://" prefix if present
			sock := strings.TrimPrefix(socketPath, "unix://")
			return net.Dial("unix", sock)
		},
	}

	return &Podman{
		cfg:        cfg,
		socketPath: socketPath,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   5 * time.Minute,
		},
		streamClient: &http.Client{Transport: transport},
		confineOpts:  confineOpts,
	}
}

func getDefaultPodmanSocket(cfg *config.Config) string {
	// Check process manager config first
	if cfg.ProcessManager.Config != nil {
		if socketPath, ok := cfg.ProcessManager.Config["socket_path"]; ok && socketPath != "" {
			return socketPath
		}
	}

	// Try rootless socket first
	if uid := os.Getuid(); uid != 0 {
		sockPath := fmt.Sprintf("/run/user/%d/podman/podman.sock", uid)
		if _, err := os.Stat(sockPath); err == nil {
			return "unix://" + sockPath
		}
	}

	// Fall back to root socket
	return "unix:///run/podman/podman.sock"
}

func (pm *Podman) apiURL(path string) string {
	return fmt.Sprintf("http://d/%s/libpod%s", podmanAPIVersion, path)
}

func (pm *Podman) doRequest(ctx context.Context, method, path string, body interface{}) (*http.Response, error) {
	return pm.do(ctx, pm.httpClient, method, path, body)
}

func (pm *Podman) doStreamRequest(ctx context.Context, method, path string) (*http.Response, error) {
	return pm.do(ctx, pm.streamClient, method, path, nil)
}

func (pm *Podman) do(
	ctx context.Context, httpClient *http.Client, method, path string, body interface{},
) (*http.Response, error) {
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, errors.Wrap(err, "failed to marshal request body")
		}
		bodyReader = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, pm.apiURL(path), bodyReader)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create request")
	}

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	return httpClient.Do(req)
}

func (pm *Podman) Install(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	installImage := pm.getConfig(server, keyPodmanInstallationImage)
	installScript := pm.getConfig(server, keyPodmanInstallationScript)

	if installImage != "" && installScript != "" {
		return pm.runInstallation(ctx, server, installImage, installScript, out)
	}

	// Default: just pull runtime image
	return pm.pullImage(ctx, server, out)
}

func (pm *Podman) runInstallation(
	ctx context.Context,
	server *domain.Server,
	installImage, installScript string,
	out io.Writer,
) (domain.Result, error) {
	_, _ = out.Write([]byte(fmt.Sprintf("Pulling installation image %s...\n", installImage)))
	if err := pm.pullImageByName(ctx, installImage, out); err != nil {
		return domain.ErrorResult, errors.Wrap(err, "failed to pull installation image")
	}

	uid, gid, err := pm.getUserIDs(server)
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to get user IDs of the game server user")
	}

	inst, err := openContainerInstall(
		ctx, pm.cfg, server, pm.confineOpts, lookupContainerConfig(pm.cfg, server, keyPodmanInstallationUser), uid, gid,
		func() (engineUsers, error) { return pm.containerUsers(ctx) }, out,
	)
	if err != nil {
		return domain.ErrorResult, err
	}
	defer inst.close()

	tempName := installContainerName(server)

	env, err := server.EnvironmentVarsWithPaths(pm.cfg, domain.CommandPaths{Dir: installationContainerWorkDir})
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to build server environment")
	}

	// A container left by an installation that did not finish may still be
	// running, and writing into the server directory.
	_ = pm.removeContainer(ctx, tempName)

	entrypoint := getInstallationEntrypoint(pm.getConfig(server, keyPodmanInstallationEntrypoint), installScript)
	spec := pm.buildInstallSpec(tempName, installImage, entrypoint, inst, env)

	specJSON, _ := json.MarshalIndent(spec, "", "  ")
	_, _ = out.Write([]byte(fmt.Sprintf("Installation container config:\n%s\n", specJSON)))

	if err = inst.checkMountSource(); err != nil {
		return domain.ErrorResult, err
	}

	_, _ = out.Write([]byte("Creating installation container...\n"))
	containerID, err := pm.createContainer(ctx, spec)
	if err != nil {
		return domain.ErrorResult, errors.Wrap(err, "failed to create installation container")
	}

	remove := func(ctx context.Context) error {
		return pm.removeContainer(ctx, containerID)
	}

	if err = pm.prepareInstallContainer(ctx, containerID, inst, installScript); err != nil {
		_ = removeInstallContainer(ctx, remove)

		return domain.ErrorResult, err
	}

	inst.containerStarts()

	runErr := pm.runInstallContainer(ctx, containerID, out)
	if err = inst.finish(runErr, removeInstallContainer(ctx, remove)); err != nil {
		return domain.ErrorResult, err
	}

	_, _ = out.Write([]byte("Installation completed successfully\n"))

	return domain.SuccessResult, nil
}

// containerUsers tells what podman runs the users of its containers as on the
// node: root of a container is another user where podman runs rootless. A user
// namespace containers.conf gives every container by default, which the
// installation container gets as it asks for none, is not looked for, and is
// taken for none.
func (pm *Podman) containerUsers(ctx context.Context) (engineUsers, error) {
	resp, err := pm.doRequest(ctx, http.MethodGet, "/info", nil)
	if err != nil {
		return nodeUsers, errors.Wrap(err, "failed to ask podman whether it runs rootless")
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nodeUsers, errors.Wrapf(errPodmanInfo, "%s", string(body))
	}

	var info struct {
		Host struct {
			Security struct {
				Rootless bool `json:"rootless"`
			} `json:"security"`
		} `json:"host"`
	}
	if err = json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return nodeUsers, errors.Wrap(err, "failed to decode the podman info")
	}

	if info.Host.Security.Rootless {
		return rootlessEngine, nil
	}

	return nodeUsers, nil
}

// prepareInstallContainer readies the server directory for the container that
// has been created, see containerInstall.containerCreated, and puts the
// installation script into the container, before anything in it runs. Podman
// gives the script to the user the container runs as.
func (pm *Podman) prepareInstallContainer(
	ctx context.Context, containerID string, inst *containerInstall, installScript string,
) error {
	if err := inst.containerCreated(ctx, pm.installArchive(containerID)); err != nil {
		return err
	}

	archive, err := inst.scriptArchive(installScript)
	if err != nil {
		return err
	}

	if err = pm.putArchive(ctx, containerID, installScriptArchiveDir, archive); err != nil {
		return errors.WithMessage(err, "failed to copy the installation script into the installation container")
	}

	return inst.checkMountSource()
}

// runInstallContainer starts the installation container, waits for it to
// exit and writes its output, the output of one the wait failed for included:
// the context of the installation may be what ended the wait. The output is
// passed on as it is read, see getLogs, and is over when this returns, so
// nothing writes to out behind the sweep that follows.
func (pm *Podman) runInstallContainer(ctx context.Context, containerID string, out io.Writer) error {
	_, _ = out.Write([]byte("Starting installation container...\n"))
	if err := pm.startContainer(ctx, containerID); err != nil {
		return errors.WithMessage(err, "failed to start installation container")
	}

	exitCode, waitErr := pm.waitContainer(ctx, containerID)

	logsCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), installLogsTimeout)
	defer cancel()

	_ = pm.getLogs(logsCtx, containerID, podmanMaxLogTailLines*10, out)

	if waitErr != nil {
		return errors.WithMessage(waitErr, "error waiting for installation container")
	}

	if exitCode != 0 {
		return errors.Wrapf(errPodmanInstallationFailed, "exit code %d", exitCode)
	}

	return nil
}

func (pm *Podman) buildInstallSpec(
	name, image, entrypoint string, inst *containerInstall, env map[string]string,
) map[string]interface{} {
	spec := map[string]interface{}{
		"name":     name,
		"image":    image,
		"work_dir": installationContainerWorkDir,
		"command":  []string{entrypoint, "-e", installScriptPath},
		"env":      env,
		"user":     inst.user.spec,
		"mounts": []map[string]interface{}{
			{
				"source":      inst.source,
				"destination": installationContainerWorkDir,
				"type":        "bind",
			},
		},
		"no_new_privileges": true,
	}

	if capDrop := inst.user.capDrop(); len(capDrop) > 0 {
		spec["cap_drop"] = capDrop
	}

	return spec
}

func (pm *Podman) pullImage(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	imageName := normalizeImageName(pm.getConfig(server, keyPodmanImage))
	_, _ = out.Write([]byte(fmt.Sprintf("Pulling image %s...\n", imageName)))

	if err := pm.pullImageByName(ctx, imageName, out); err != nil {
		return domain.ErrorResult, err
	}

	_, _ = out.Write([]byte("Image pulled successfully\n"))
	return domain.SuccessResult, nil
}

func (pm *Podman) pullImageByName(ctx context.Context, imageName string, out io.Writer) error {
	path := fmt.Sprintf("/images/pull?reference=%s", imageName)
	resp, err := pm.doStreamRequest(ctx, http.MethodPost, path)
	if err != nil {
		return errors.Wrap(err, "failed to pull image")
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return errors.Wrapf(errPodmanPullImage, "%s", string(body))
	}

	// Stream the response to output
	_, _ = io.Copy(out, resp.Body)
	return nil
}

func (pm *Podman) Uninstall(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	containerName := pm.resolveContainerName(ctx, server)
	_, _ = out.Write([]byte(fmt.Sprintf("Removing container %s...\n", containerName)))

	// Stop container if running
	_ = pm.stopContainer(ctx, containerName)

	// Remove container
	if err := pm.removeContainer(ctx, containerName); err != nil && !isPodmanNotFoundError(err) {
		return domain.ErrorResult, errors.Wrap(err, "failed to remove container")
	}

	// Also clean up container with the other name if different
	legacyName := pm.legacyContainerName(server)
	if legacyName != containerName {
		_ = pm.stopContainer(ctx, legacyName)
		_ = pm.removeContainer(ctx, legacyName)
	}

	_, _ = out.Write([]byte("Container removed successfully\n"))
	return domain.SuccessResult, nil
}

func (pm *Podman) Start(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	containerName := pm.containerName(server)
	legacyName := pm.legacyContainerName(server)

	// Remove existing container (both new XID-based and legacy UUID-based names)
	_, _ = out.Write([]byte(fmt.Sprintf("Removing existing container %s if present...\n", containerName)))
	_ = pm.removeContainer(ctx, containerName)
	if legacyName != containerName {
		_ = pm.removeContainer(ctx, legacyName)
	}

	// Pull image if missing
	imageName := normalizeImageName(pm.getConfig(server, keyPodmanImage))
	if !pm.imageExists(ctx, imageName) {
		_, _ = out.Write([]byte(fmt.Sprintf("Image %s not found locally, pulling...\n", imageName)))
		if pullErr := pm.pullImageByName(ctx, imageName, out); pullErr != nil {
			return domain.ErrorResult, errors.Wrap(pullErr, "failed to pull image")
		}
	}

	// Build container spec
	spec, err := pm.buildContainerSpec(server)
	if err != nil {
		return domain.ErrorResult, errors.Wrap(err, "failed to build container spec")
	}

	// Debug: log container configuration
	specJSON, _ := json.MarshalIndent(spec, "", "  ")
	_, _ = out.Write([]byte(fmt.Sprintf("Container config:\n%s\n", specJSON)))

	// Create container
	_, _ = out.Write([]byte(fmt.Sprintf("Creating container %s...\n", containerName)))
	containerID, err := pm.createContainer(ctx, spec)
	if err != nil {
		return domain.ErrorResult, errors.Wrap(err, "failed to create container")
	}

	// Start container
	_, _ = out.Write([]byte("Starting container...\n"))
	if err := pm.startContainer(ctx, containerID); err != nil {
		return domain.ErrorResult, errors.Wrap(err, "failed to start container")
	}

	_, _ = out.Write([]byte(fmt.Sprintf("Container %s started successfully\n", containerName)))
	return domain.SuccessResult, nil
}

func (pm *Podman) Stop(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	containerName := pm.resolveContainerName(ctx, server)
	_, _ = out.Write([]byte(fmt.Sprintf("Stopping container %s...\n", containerName)))

	if err := pm.stopContainer(ctx, containerName); err != nil && !isPodmanNotFoundError(err) {
		return domain.ErrorResult, errors.Wrap(err, "failed to stop container")
	}

	// Remove container after stop
	_, _ = out.Write([]byte("Removing container...\n"))
	if err := pm.removeContainer(ctx, containerName); err != nil && !isPodmanNotFoundError(err) {
		logger.Warn(ctx, errors.Wrap(err, "failed to remove container"))
	}

	_, _ = out.Write([]byte("Container stopped and removed successfully\n"))
	return domain.SuccessResult, nil
}

func (pm *Podman) Restart(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	_, err := pm.Stop(ctx, server, out)
	if err != nil {
		logger.Warn(ctx, errors.Wrap(err, "failed to stop container during restart"))
	}

	return pm.Start(ctx, server, out)
}

func (pm *Podman) Status(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	containerName := pm.resolveContainerName(ctx, server)
	running, status, err := pm.inspectContainer(ctx, containerName)
	if err != nil {
		if isPodmanNotFoundError(err) {
			_, _ = out.Write([]byte(fmt.Sprintf("Container %s not found\n", containerName)))
			return domain.ErrorResult, nil
		}
		return domain.ErrorResult, errors.Wrap(err, "failed to inspect container")
	}

	if running {
		_, _ = out.Write([]byte(fmt.Sprintf("Container %s is running\n", containerName)))
		return domain.SuccessResult, nil
	}

	_, _ = out.Write([]byte(fmt.Sprintf("Container %s is not running (status: %s)\n", containerName, status)))
	return domain.ErrorResult, nil
}

// GetOutput writes the last podmanMaxLogTailLines lines of the output of the
// container to out as they are read, see getLogs.
func (pm *Podman) GetOutput(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	containerName := pm.resolveContainerName(ctx, server)
	if err := pm.getLogs(ctx, containerName, podmanMaxLogTailLines, out); err != nil {
		if isPodmanNotFoundError(err) {
			return domain.ErrorResult, nil
		}
		return domain.ErrorResult, errors.Wrap(err, "failed to get container logs")
	}

	return domain.SuccessResult, nil
}

func (pm *Podman) SendInput(
	ctx context.Context, input string, server *domain.Server, _ io.Writer,
) (domain.Result, error) {
	containerName := pm.resolveContainerName(ctx, server)

	// Use exec to send input (simpler than attach for single commands)
	execSpec := map[string]interface{}{
		"AttachStdin":  true,
		"AttachStdout": false,
		"AttachStderr": false,
		"Tty":          false,
		// Pass the input as a positional parameter ($1) instead of interpolating
		// it into the script, so the shell never re-parses user-controlled text.
		"Cmd": []string{"/bin/sh", "-c", `echo "$1"`, "sh", input},
	}

	path := fmt.Sprintf("/containers/%s/exec", containerName)
	resp, err := pm.doRequest(ctx, http.MethodPost, path, execSpec)
	if err != nil {
		return domain.ErrorResult, errors.Wrap(err, "failed to create exec")
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		return domain.ErrorResult, errors.Wrapf(errPodmanCreateExec, "%s", string(body))
	}

	var execResp struct {
		ID string `json:"Id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&execResp); err != nil {
		return domain.ErrorResult, errors.Wrap(err, "failed to decode exec response")
	}

	// Start exec
	startPath := fmt.Sprintf("/exec/%s/start", execResp.ID)
	startResp, err := pm.doRequest(ctx, http.MethodPost, startPath, map[string]bool{"Detach": true})
	if err != nil {
		return domain.ErrorResult, errors.Wrap(err, "failed to start exec")
	}
	defer startResp.Body.Close()

	return domain.SuccessResult, nil
}

func (pm *Podman) buildContainerSpec(server *domain.Server) (map[string]interface{}, error) {
	imageName := normalizeImageName(pm.getConfig(server, keyPodmanImage))
	containerName := pm.containerName(server)

	// Container working directory
	containerWorkDir := pm.getConfig(server, keyPodmanWorkDir)
	if containerWorkDir == "" {
		containerWorkDir = "/server"
	}

	processWorkDirRel, err := server.ProcessWorkDirRel()
	if err != nil {
		return nil, errors.WithMessage(err, "failed to resolve server process work directory")
	}

	containerProcessDir := containerProcessWorkDir(containerWorkDir, processWorkDirRel)

	// Parse command
	cmdSlice, err := pm.parseCommand(server, containerWorkDir, containerProcessDir)
	if err != nil {
		return nil, errors.Wrap(err, "failed to parse start command")
	}

	// Get user IDs
	uid, gid, err := pm.getUserIDs(server)
	if err != nil {
		return nil, errors.Wrap(err, "failed to get user IDs")
	}

	env, err := server.EnvironmentVarsWithPaths(pm.cfg, domain.CommandPaths{Dir: containerWorkDir})
	if err != nil {
		return nil, errors.WithMessage(err, "failed to build server environment")
	}

	spec := map[string]interface{}{
		"name":     containerName,
		"image":    imageName,
		"hostname": containerName,
		// "work_dir" is the Podman spec field for the container working directory;
		// it only happens to share its name with the server-level work_dir key.
		"work_dir": containerProcessDir,
		"env":      env,
		"command":  cmdSlice,
		"user":     fmt.Sprintf("%s:%s", uid, gid),
		"stdin":    true,
		"terminal": false,
		"mounts": []map[string]interface{}{
			{
				"source":      server.WorkDir(pm.cfg),
				"destination": containerWorkDir,
				"type":        "bind",
			},
		},
		"portmappings": pm.buildPortMappings(server),
		// Restarts are the daemon's decision, not the container runtime's: the
		// servers loop honours the server's autostart setting and paces retries.
		// Stated explicitly so the behaviour does not depend on the podman default.
		"restart_policy": "no",
	}

	// Resource limits from server API
	resourceLimits := make(map[string]interface{})

	if server.RAMLimit() > 0 {
		resourceLimits["memory"] = map[string]int64{"limit": server.RAMLimit()}
	}

	if server.CPULimit() > 0 {
		// Convert millicores to period/quota
		nanoCPUs := int64(server.CPULimit()) * 1_000_000
		period := int64(100000)
		quota := int64((float64(nanoCPUs) / 1e9) * float64(period))
		resourceLimits["cpu"] = map[string]int64{
			"period": period,
			"quota":  quota,
		}
	}

	if len(resourceLimits) > 0 {
		spec["resource_limits"] = resourceLimits
	}

	// Capabilities
	if caps := pm.getConfig(server, keyPodmanCapabilities); caps != "" {
		spec["cap_add"] = strings.Split(caps, ",")
	}

	// Privileged mode
	if priv := pm.getConfig(server, keyPodmanPrivileged); priv == "true" {
		spec["privileged"] = true
	}

	// DNS
	if dns := pm.getConfig(server, keyPodmanDNS); dns != "" {
		spec["dns_server"] = strings.Split(dns, ",")
	}

	// Extra volumes
	if volumes := pm.getConfig(server, keyPodmanVolumes); volumes != "" {
		extraMounts := pm.parseExtraVolumes(volumes, server.WorkDir(pm.cfg))
		if len(extraMounts) > 0 {
			mounts := spec["mounts"].([]map[string]interface{})
			spec["mounts"] = append(mounts, extraMounts...)
		}
	}

	// Network mode
	if networkMode := pm.getConfig(server, keyPodmanNetworkMode); networkMode == "host" {
		spec["netns"] = map[string]string{"nsmode": "host"}
	}

	return spec, nil
}

func (pm *Podman) buildPortMappings(server *domain.Server) []map[string]interface{} {
	var portMappings []map[string]interface{}

	ip := server.IP()
	connectPort := server.ConnectPort()
	queryPort := server.QueryPort()
	rconPort := server.RCONPort()

	// Connect port (TCP + UDP)
	portMappings = append(portMappings,
		map[string]interface{}{"host_ip": ip, "host_port": connectPort, "container_port": connectPort, "protocol": "tcp"},
		map[string]interface{}{"host_ip": ip, "host_port": connectPort, "container_port": connectPort, "protocol": "udp"},
	)

	// Query port (UDP) if different from connect port
	if queryPort != 0 && queryPort != connectPort {
		portMappings = append(portMappings,
			map[string]interface{}{"host_ip": ip, "host_port": queryPort, "container_port": queryPort, "protocol": "udp"},
		)
	}

	// RCON port (TCP) if different from connect port
	if rconPort != 0 && rconPort != connectPort {
		portMappings = append(portMappings,
			map[string]interface{}{"host_ip": ip, "host_port": rconPort, "container_port": rconPort, "protocol": "tcp"},
		)
	}

	return portMappings
}

func (pm *Podman) createContainer(ctx context.Context, spec map[string]interface{}) (string, error) {
	resp, err := pm.doRequest(ctx, http.MethodPost, "/containers/create", spec)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		return "", errors.Wrapf(errPodmanCreateContainer, "%s", string(body))
	}

	var createResp struct {
		ID string `json:"Id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&createResp); err != nil {
		return "", errors.Wrap(err, "failed to decode create response")
	}

	return createResp.ID, nil
}

func (pm *Podman) startContainer(ctx context.Context, nameOrID string) error {
	path := fmt.Sprintf("/containers/%s/start", nameOrID)
	resp, err := pm.doRequest(ctx, http.MethodPost, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return errors.Wrapf(errPodmanStartContainer, "%s", string(body))
	}

	return nil
}

func (pm *Podman) stopContainer(ctx context.Context, nameOrID string) error {
	timeout := int(podmanDefaultStopTimeout.Seconds())
	path := fmt.Sprintf("/containers/%s/stop?timeout=%d", nameOrID, timeout)
	resp, err := pm.doRequest(ctx, http.MethodPost, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent &&
		resp.StatusCode != http.StatusOK &&
		resp.StatusCode != http.StatusNotFound {
		body, _ := io.ReadAll(resp.Body)
		return errors.Wrapf(errPodmanStopContainer, "%s", string(body))
	}

	return nil
}

// removeContainer removes the container nameOrID with the anonymous volumes
// podman created for it: the volumes its image declares where nothing is
// mounted. Every container the daemon removes is gone for good, see
// Docker.removeContainer. The libpod endpoint takes "volumes" for that, and
// ignores "v", which the API reference of podman names: only its
// Docker-compatible endpoint reads "v", in podman 3.4 to 6.2 alike.
//
// force=true has podman stop a container that still runs before it removes
// it, where Docker kills it at once: podman sends the container its stop
// signal, kills it if it still runs once its stop timeout has passed, 10
// seconds unless stop_timeout in containers.conf says otherwise, and answers
// when the container is gone.
func (pm *Podman) removeContainer(ctx context.Context, nameOrID string) error {
	path := fmt.Sprintf("/containers/%s?force=true&volumes=true", nameOrID)
	resp, err := pm.doRequest(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK &&
		resp.StatusCode != http.StatusNoContent &&
		resp.StatusCode != http.StatusNotFound {
		body, _ := io.ReadAll(resp.Body)
		return errors.Wrapf(errPodmanRemoveContainer, "%s", string(body))
	}

	return nil
}

func (pm *Podman) waitContainer(ctx context.Context, nameOrID string) (int, error) {
	path := fmt.Sprintf("/containers/%s/wait", nameOrID)
	resp, err := pm.doStreamRequest(ctx, http.MethodPost, path)
	if err != nil {
		return -1, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return -1, errors.Wrapf(errPodmanWaitContainer, "%s", string(body))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return -1, errors.Wrap(err, "failed to read wait response")
	}

	return parsePodmanExitCode(body)
}

// parsePodmanExitCode reads what the libpod wait endpoint answers: the exit
// code as a bare number. The {"StatusCode": n} object of the Docker-compatible
// endpoint is taken as well.
func parsePodmanExitCode(body []byte) (int, error) {
	var exitCode int
	if err := json.Unmarshal(body, &exitCode); err == nil {
		return exitCode, nil
	}

	var waitResp struct {
		StatusCode int `json:"StatusCode"`
	}
	if err := json.Unmarshal(body, &waitResp); err != nil {
		return -1, errors.Wrapf(err, "failed to decode wait response %q", body)
	}

	return waitResp.StatusCode, nil
}

// putArchive extracts the tar stream archive into dir of the container. For a
// libpod request podman gives what it extracts to the user the container runs
// as.
func (pm *Podman) putArchive(ctx context.Context, nameOrID, dir string, archive io.Reader) error {
	query := url.Values{}
	query.Set("path", dir)

	path := fmt.Sprintf("/containers/%s/archive?%s", nameOrID, query.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, pm.apiURL(path), archive)
	if err != nil {
		return errors.Wrap(err, "failed to create request")
	}

	req.Header.Set("Content-Type", "application/x-tar")

	resp, err := pm.httpClient.Do(req)
	if err != nil {
		return errors.Wrap(err, "failed to send the archive")
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return errors.Wrapf(errPodmanPutArchive, "%s", string(body))
	}

	return nil
}

// getArchive reads path in the container as the tar stream the archive
// endpoint answers with. A path that is not there is reported as
// os.ErrNotExist. Podman follows a symlink at path within the filesystem of
// the container, and looks the user of the container up before it answers: it
// refuses the request for a user the image has no entry for. For a container
// that has not started, Podman tells a path below the target of a mount or of
// a volume by the target as written, not through the symlinks of the image,
// and reads any other path in the filesystem of the image: /etc/passwd is the
// file it looks the user up in when it starts the container, whatever the
// image makes of /mnt/server or /etc, see containerArchive. A path in a volume
// the image declares it reads in that volume, which is empty until the
// container starts, see installArchive.
func (pm *Podman) getArchive(ctx context.Context, nameOrID, path string) (io.ReadCloser, error) {
	query := url.Values{}
	query.Set("path", path)

	resp, err := pm.doRequest(ctx, http.MethodGet,
		fmt.Sprintf("/containers/%s/archive?%s", nameOrID, query.Encode()), nil)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to read %s in the container", path)
	}

	switch resp.StatusCode {
	case http.StatusOK:
		return resp.Body, nil
	case http.StatusNotFound:
		_ = resp.Body.Close()

		return nil, errors.Wrapf(os.ErrNotExist, "%s in the container", path)
	default:
		defer resp.Body.Close()

		body, _ := io.ReadAll(resp.Body)

		return nil, errors.Wrapf(errPodmanGetArchive, "%s: %s", path, strings.TrimSpace(string(body)))
	}
}

// installArchive reads a path in the installation container that has been
// created, see getArchive. Where podman has nothing there, it tells whether
// the image declares a volume over the path: podman creates such a volume
// empty with the container and fills it from the image only when it starts
// the container, so until then the path is not there for the archive
// endpoint, whatever the image holds. That is told as errImageVolumeUnfilled,
// not as a path the image does not have.
func (pm *Podman) installArchive(containerID string) containerArchive {
	return func(ctx context.Context, file string) (io.ReadCloser, error) {
		stream, err := pm.getArchive(ctx, containerID, file)
		if !errors.Is(err, os.ErrNotExist) {
			return stream, err
		}

		volume, inspectErr := pm.imageVolumeOver(ctx, containerID, file)

		switch {
		case inspectErr != nil:
			return nil, errors.WithMessagef(inspectErr,
				"podman has no %s in the installation container, and did not tell whether the image declares a "+
					"volume over it", file)
		case volume != "":
			return nil, errors.Wrapf(errImageVolumeUnfilled, "the image declares %s a volume", volume)
		default:
			return nil, err
		}
	}
}

// imageVolumeOver returns the volume the image of the container declares that
// file is in, see volumeOver, or "" where it declares none.
func (pm *Podman) imageVolumeOver(ctx context.Context, containerID, file string) (string, error) {
	var created struct {
		Image string `json:"Image"`
	}
	if err := pm.inspect(ctx, "/containers/"+url.PathEscape(containerID)+"/json", errPodmanInspectContainer,
		&created); err != nil {
		return "", err
	}

	if created.Image == "" {
		return "", errors.Wrapf(errPodmanInspectContainer, "podman told no image of the container %s", containerID)
	}

	var image struct {
		Config struct {
			Volumes map[string]struct{} `json:"Volumes"`
		} `json:"Config"`
	}
	if err := pm.inspect(ctx, "/images/"+url.PathEscape(created.Image)+"/json", errPodmanInspectImage,
		&image); err != nil {
		return "", err
	}

	return volumeOver(image.Config.Volumes, file), nil
}

// volumeOver returns the volume of volumes, by the paths in the container
// they are declared at, that file lies below: the innermost where they nest,
// which podman reads file in. Podman goes by the paths as written, not through
// the symlinks of the image, see getArchive. A volume declared at file itself
// is not one: podman sends it as the empty directory it is.
func volumeOver(volumes map[string]struct{}, file string) string {
	file = path.Clean(file)
	over := ""

	for volume := range volumes {
		volume = path.Clean(volume)

		below := volume == "/" || strings.HasPrefix(file, volume+"/")
		if below && len(volume) > len(over) {
			over = volume
		}
	}

	return over
}

// inspect decodes into v what podman answers a request for what it knows of
// the container or the image at apiPath with. failed is what an answer other
// than 200 is told as.
func (pm *Podman) inspect(ctx context.Context, apiPath string, failed error, v any) error {
	resp, err := pm.doRequest(ctx, http.MethodGet, apiPath, nil)
	if err != nil {
		return errors.Wrapf(err, "failed to ask podman for %s", apiPath)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)

		return errors.Wrapf(failed, "%s", strings.TrimSpace(string(body)))
	}

	if err = json.NewDecoder(resp.Body).Decode(v); err != nil {
		return errors.Wrapf(err, "failed to decode what podman answered for %s", apiPath)
	}

	return nil
}

func (pm *Podman) inspectContainer(ctx context.Context, nameOrID string) (bool, string, error) {
	path := fmt.Sprintf("/containers/%s/json", nameOrID)
	resp, err := pm.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return false, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return false, "", errors.New("container not found")
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return false, "", errors.Wrapf(errPodmanInspectContainer, "%s", string(body))
	}

	var inspectResp struct {
		State struct {
			Running bool   `json:"Running"`
			Status  string `json:"Status"`
		} `json:"State"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&inspectResp); err != nil {
		return false, "", errors.Wrap(err, "failed to decode inspect response")
	}

	return inspectResp.State.Running, inspectResp.State.Status, nil
}

// getLogs writes the last tailLines lines of the output of the container to
// out as they are read, see copyPodmanLogs. Podman counts lines by their
// newlines: a line the container never ends is one line however long it
// grows, so the container decides how much the answer holds. None of it is
// gathered here, and what out keeps of it is for out to bound. A failure
// leaves out with what came before it.
func (pm *Podman) getLogs(ctx context.Context, nameOrID string, tailLines int, out io.Writer) error {
	path := fmt.Sprintf("/containers/%s/logs?stdout=true&stderr=true&tail=%d", nameOrID, tailLines)
	resp, err := pm.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return errors.New("container not found")
	}

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return errors.Wrapf(errPodmanGetLogs, "%s", string(body))
	}

	if err = copyPodmanLogs(out, resp.Body); err != nil {
		return errors.WithMessage(err, "failed to read logs")
	}

	return nil
}

// copyPodmanLogs copies the output the libpod logs endpoint answers with to out
// as plain text. The endpoint multiplexes stdout and stderr whatever the log
// driver, a container with a terminal included: every chunk follows a header
// of 8 bytes, the stream, 1 or 2, three zero bytes and the length of the
// chunk, big-endian. Both streams go to out, in the order they came, as the
// installation output and the console take them, a piece of at most
// logPieceLen at a time as they are read, see copyLogFrames. Podman decides
// how long a chunk is: 4.7 and later send each piece conmon cut a line into
// on its own, 4.6 and older join the pieces of a k8s-file line and send the
// line in one chunk, however long the container made it. Output that does
// not start with such a header is copied as it is.
func copyPodmanLogs(out io.Writer, body io.Reader) error {
	reader := bufio.NewReader(body)

	head, err := reader.Peek(logFrameHeaderLen)
	if err != nil && !errors.Is(err, io.EOF) {
		return errors.Wrap(err, "failed to read the logs")
	}

	if !isPodmanLogHeader(head) {
		if _, err = io.Copy(out, reader); err != nil {
			return errors.Wrap(err, "failed to read the logs")
		}

		return nil
	}

	if err = copyLogFrames(out, reader); err != nil {
		return errors.WithMessage(err, "failed to demultiplex the logs")
	}

	return nil
}

// isPodmanLogHeader reports whether head is the header of a chunk of stdout or
// stderr in a multiplexed log stream.
func isPodmanLogHeader(head []byte) bool {
	return len(head) == logFrameHeaderLen &&
		(head[0] == byte(stdcopy.Stdout) || head[0] == byte(stdcopy.Stderr)) &&
		head[1] == 0 && head[2] == 0 && head[3] == 0
}

func (pm *Podman) imageExists(ctx context.Context, imageName string) bool {
	path := fmt.Sprintf("/images/%s/exists", imageName)
	resp, err := pm.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	return resp.StatusCode == http.StatusNoContent
}

// parseCommand builds the command that runs inside the container, where the
// host paths behind {dir} and {work_dir} do not exist: {dir} becomes the
// container path the server directory is mounted at and {work_dir} the
// container working directory.
func (pm *Podman) parseCommand(server *domain.Server, mountDir, processDir string) ([]string, error) {
	args, err := domain.BuildCommandArgsWithPaths(
		pm.cfg, server, pm.cfg.Scripts.Start, server.StartCommand(),
		domain.CommandPaths{Dir: mountDir, WorkDir: processDir},
	)
	if err != nil {
		return nil, err
	}

	if len(args) == 0 {
		return nil, ErrEmptyCommand
	}

	return args, nil
}

func (pm *Podman) containerName(server *domain.Server) string {
	if name := pm.getConfig(server, keyPodmanContainerName); name != "" {
		return name
	}
	return server.XID()
}

func (pm *Podman) legacyContainerName(server *domain.Server) string {
	if name := pm.getConfig(server, keyPodmanContainerName); name != "" {
		return name
	}
	return server.UUID()
}

func (pm *Podman) resolveContainerName(ctx context.Context, server *domain.Server) string {
	name := pm.containerName(server)
	legacyName := pm.legacyContainerName(server)
	if name == legacyName {
		return name
	}

	_, _, err := pm.inspectContainer(ctx, name)
	if err == nil {
		return name
	}

	_, _, err = pm.inspectContainer(ctx, legacyName)
	if err == nil {
		return legacyName
	}

	return name
}

func (pm *Podman) getUserIDs(server *domain.Server) (string, string, error) {
	var systemUser *user.User
	var err error

	if server.User() != "" {
		systemUser, err = user.Lookup(server.User())
		if err != nil {
			return "", "", errors.Wrapf(err, "failed to lookup user %s", server.User())
		}
	} else {
		systemUser, err = user.Current()
		if err != nil {
			return "", "", errors.Wrap(err, "failed to get current user")
		}
	}

	return systemUser.Uid, systemUser.Gid, nil
}

func (pm *Podman) getConfig(server *domain.Server, key string) string {
	return getContainerConfig(pm.cfg, server, key)
}

func (pm *Podman) Attach(
	_ context.Context, _ *domain.Server, _ io.Reader, _ io.Writer,
) error {
	return ErrNotImplemented
}

func (pm *Podman) HasOwnInstallation(server *domain.Server) bool {
	installImage := pm.getConfig(server, keyPodmanInstallationImage)
	installScript := pm.getConfig(server, keyPodmanInstallationScript)
	return installImage != "" && installScript != ""
}

func (pm *Podman) parseExtraVolumes(volumesJSON, workDir string) []map[string]interface{} {
	var volumes []string
	if err := json.Unmarshal([]byte(volumesJSON), &volumes); err != nil {
		// Try parsing as comma-separated string
		volumes = strings.Split(volumesJSON, ",")
	}

	mounts := make([]map[string]interface{}, 0, len(volumes))
	for _, v := range volumes {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}

		parts := strings.Split(v, ":")
		if len(parts) < 2 {
			continue
		}

		source := parts[0]
		// Resolve relative paths against workDir
		if !filepath.IsAbs(source) {
			source = filepath.Join(workDir, source)
		}

		m := map[string]interface{}{
			"type":        "bind",
			"source":      source,
			"destination": parts[1],
		}

		if len(parts) >= 3 && parts[2] == "ro" {
			m["options"] = []string{"ro"}
		}

		mounts = append(mounts, m)
	}

	return mounts
}

func isPodmanNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	errStr := err.Error()
	return strings.Contains(errStr, "not found") ||
		strings.Contains(errStr, "no such container") ||
		strings.Contains(errStr, "no container with")
}

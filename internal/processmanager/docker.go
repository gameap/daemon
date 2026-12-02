//go:build linux || darwin || windows

package processmanager

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/gameap/daemon/pkg/logger"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/pkg/errors"
	"golang.org/x/sync/errgroup"
)

const (
	defaultImage       = "docker.io/gameap/debian"
	defaultStopTimeout = 30 * time.Second
	maxLogTailLines    = "500"

	// installImageProbeSuffix ends the name of the container an installation
	// reads files of its image through, after the name of the installation
	// container, see Docker.imageArchive.
	installImageProbeSuffix = "-image"
)

var (
	errInstallationFailed = errors.New("installation failed")
	errNoImageOfContainer = errors.New("the container engine tells no image the container was created from")
)

// Docker metadata configuration keys
const (
	keyDockerImage                  = "docker_image"
	keyDockerInstallationImage      = "docker_installation_image"
	keyDockerInstallationScript     = "docker_installation_script"
	keyDockerInstallationEntrypoint = "docker_installation_entrypoint"
	keyDockerInstallationUser       = "docker_installation_user"
	keyDockerNetworkMode            = "docker_network_mode"
	keyDockerContainerName          = "docker_container_name"
	keyDockerCapabilities           = "docker_capabilities"
	keyDockerPrivileged             = "docker_privileged"
	keyDockerVolumes                = "docker_volumes"
	keyDockerHealthcheck            = "docker_healthcheck"
	keyDockerDNS                    = "docker_dns"
	keyDockerWorkDir                = "docker_workdir"
)

type Docker struct {
	cfg    *config.Config
	client *client.Client
	// confineOpts name the boundaries a server directory is opened within, see
	// fsutil.OpenDir.
	confineOpts []fsutil.ConfineOption
}

func NewDocker(cfg *config.Config, _, _ contracts.Executor, confineOpts ...fsutil.ConfineOption) *Docker {
	cli, err := client.New(dockerClientOptions(cfg)...)
	if err != nil {
		// Client will be created lazily on first use
		return &Docker{cfg: cfg, confineOpts: confineOpts}
	}
	return &Docker{cfg: cfg, client: cli, confineOpts: confineOpts}
}

func (pm *Docker) ensureClient(ctx context.Context) error {
	if pm.client != nil {
		return nil
	}

	cli, err := client.New(dockerClientOptions(pm.cfg)...)
	if err != nil {
		return errors.Wrap(err, "failed to create docker client")
	}
	pm.client = cli

	// Test connection
	_, err = cli.Ping(ctx, client.PingOptions{})
	if err != nil {
		return errors.Wrap(err, "failed to connect to docker daemon")
	}

	return nil
}

func dockerClientOptions(cfg *config.Config) []client.Opt {
	pmCfg := cfg.ProcessManager.Config
	if pmCfg == nil {
		return []client.Opt{client.FromEnv}
	}

	host := pmCfg["host"]
	certPath := pmCfg["cert_path"]
	apiVersion := pmCfg["api_version"]

	if host == "" && certPath == "" && apiVersion == "" {
		return []client.Opt{client.FromEnv}
	}

	var opts []client.Opt

	if certPath != "" {
		opts = append(opts, client.WithTLSClientConfig(
			filepath.Join(certPath, "ca.pem"),
			filepath.Join(certPath, "cert.pem"),
			filepath.Join(certPath, "key.pem"),
		))
	}

	if host != "" {
		opts = append(opts, client.WithHost(host))
	}

	if apiVersion != "" {
		opts = append(opts, client.WithAPIVersion(apiVersion))
	}

	return opts
}

func (pm *Docker) Install(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	if err := pm.ensureClient(ctx); err != nil {
		return domain.ErrorResult, err
	}

	installImage := pm.getConfig(server, keyDockerInstallationImage)
	installScript := pm.getConfig(server, keyDockerInstallationScript)

	if installImage != "" && installScript != "" {
		return pm.runInstallation(ctx, server, installImage, installScript, out)
	}

	// Default: just pull runtime image
	return pm.pullImage(ctx, server, out)
}

func (pm *Docker) runInstallation(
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
		ctx, pm.cfg, server, pm.confineOpts, lookupContainerConfig(pm.cfg, server, keyDockerInstallationUser), uid, gid,
		func() (engineUsers, error) { return pm.containerUsers(ctx) }, out,
	)
	if err != nil {
		return domain.ErrorResult, err
	}
	defer inst.close()

	tempName := installContainerName(server)

	envVars, err := server.EnvironmentVarsWithPaths(pm.cfg, domain.CommandPaths{Dir: installationContainerWorkDir})
	if err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to build server environment")
	}

	containerConfig := &container.Config{
		Image:      installImage,
		WorkingDir: installationContainerWorkDir,
		Cmd: []string{
			getInstallationEntrypoint(pm.getConfig(server, keyDockerInstallationEntrypoint), installScript),
			"-e",
			installScriptPath,
		},
		Env:  buildEnvSlice(envVars),
		User: inst.user.spec,
	}

	hostConfig := &container.HostConfig{
		Mounts: []mount.Mount{{
			Type:   mount.TypeBind,
			Source: inst.source,
			Target: installationContainerWorkDir,
		}},
		SecurityOpt: []string{installNoNewPrivileges},
		CapDrop:     inst.user.capDrop(),
	}

	// A container left by an installation that did not finish may still be
	// running, and writing into the server directory.
	_ = pm.removeContainer(ctx, tempName, true)

	configJSON, _ := json.MarshalIndent(map[string]interface{}{
		"image":        containerConfig.Image,
		"workingDir":   containerConfig.WorkingDir,
		"cmd":          containerConfig.Cmd,
		"user":         containerConfig.User,
		"exposedPorts": containerConfig.ExposedPorts,
		"mounts":       hostConfig.Mounts,
		"securityOpt":  hostConfig.SecurityOpt,
		"capDrop":      hostConfig.CapDrop,
		"env":          containerConfig.Env,
	}, "", "  ")
	_, _ = out.Write([]byte(fmt.Sprintf("Installation container config:\n%s\n", configJSON)))

	if err = inst.checkMountSource(); err != nil {
		return domain.ErrorResult, err
	}

	_, _ = out.Write([]byte("Creating installation container...\n"))
	resp, err := pm.client.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:     containerConfig,
		HostConfig: hostConfig,
		Name:       tempName,
	})
	if err != nil {
		return domain.ErrorResult, errors.Wrap(err, "failed to create installation container")
	}

	remove := func(ctx context.Context) error {
		err := pm.removeContainer(ctx, resp.ID, true)
		if err != nil && !cerrdefs.IsNotFound(err) {
			return errors.Wrap(err, "failed to remove container")
		}

		return nil
	}

	if err = pm.prepareInstallContainer(ctx, resp.ID, tempName, inst, installScript); err != nil {
		_ = removeInstallContainer(ctx, remove)

		return domain.ErrorResult, err
	}

	inst.containerStarts()

	runErr := pm.runInstallContainer(ctx, resp.ID, out)
	if err = inst.finish(runErr, removeInstallContainer(ctx, remove)); err != nil {
		return domain.ErrorResult, err
	}

	_, _ = out.Write([]byte("Installation completed successfully\n"))

	return domain.SuccessResult, nil
}

// containerUsers tells what Docker runs the users of its containers as on the
// node, by its security options: "name=userns" where it remaps them, which
// userns-remap has it do, and "name=rootless" where it runs rootless.
func (pm *Docker) containerUsers(ctx context.Context) (engineUsers, error) {
	info, err := pm.client.Info(ctx, client.InfoOptions{})
	if err != nil {
		return nodeUsers, errors.Wrap(err, "failed to ask the container engine what it runs the users of containers as")
	}

	users := nodeUsers

	for _, option := range info.Info.SecurityOptions {
		for _, field := range strings.Split(option, ",") {
			switch field {
			case "name=userns":
				return remappedUsers, nil
			case "name=rootless":
				users = rootlessEngine
			}
		}
	}

	return users, nil
}

// prepareInstallContainer readies the server directory for the container that
// has been created as containerName, see containerInstall.containerCreated,
// and puts the installation script into the container, before anything in it
// runs.
func (pm *Docker) prepareInstallContainer(
	ctx context.Context, containerID, containerName string, inst *containerInstall, installScript string,
) error {
	err := inst.containerCreated(ctx, pm.imageArchive(containerID, containerName+installImageProbeSuffix))
	if err != nil {
		return err
	}

	archive, err := inst.scriptArchive(installScript)
	if err != nil {
		return err
	}

	_, err = pm.client.CopyToContainer(ctx, containerID, client.CopyToContainerOptions{
		DestinationPath: installScriptArchiveDir,
		Content:         archive,
	})
	if err != nil {
		return errors.Wrap(err, "failed to copy the installation script into the installation container")
	}

	return inst.checkMountSource()
}

// imageArchive reads paths where Docker reads /etc/passwd to look the user of
// the installation container containerID up when it starts it: in the
// filesystem of the container, the image it was created from and what Docker
// adds to every container, without the mounts of the container. The archive
// endpoint answers with the mounts in place, and Docker mounts the server
// directory wherever the path to its target leads in the image: where
// /mnt/server is a symlink to /etc, the passwd of the server directory, a file
// of the tenant, would stand in for the one of the image. The paths are read
// through a container of the same image that mounts nothing instead, created
// as probeName for the read, never started, and removed with its volumes once
// the file has been read. One an earlier installation left under that name is
// removed first.
func (pm *Docker) imageArchive(containerID, probeName string) containerArchive {
	return func(ctx context.Context, path string) (io.ReadCloser, error) {
		inspected, err := pm.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
		if err != nil {
			return nil, errors.Wrap(err, "failed to inspect the installation container")
		}

		image := inspected.Container.Image
		if image == "" {
			return nil, errors.WithMessagef(errNoImageOfContainer, "installation container %s", containerID)
		}

		if err = pm.removeImageProbe(ctx, probeName); err != nil {
			return nil, err
		}

		probe, err := pm.client.ContainerCreate(ctx, client.ContainerCreateOptions{
			Config:     &container.Config{Image: image, Cmd: []string{"true"}},
			HostConfig: &container.HostConfig{NetworkMode: "none"},
			Name:       probeName,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to create a container of the installation image %s to read it", image)
		}

		content, readErr := readArchive(ctx, pm.containerArchive(probe.ID), path)

		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), installCleanupTimeout)
		defer cancel()

		if err = pm.removeImageProbe(cleanupCtx, probe.ID); err != nil {
			logger.Warn(ctx, err)
		}

		if readErr != nil {
			return nil, readErr
		}

		return io.NopCloser(bytes.NewReader(content)), nil
	}
}

// removeContainer removes the container nameOrID with the anonymous volumes
// Docker created for it: the volumes its image declares where nothing is
// mounted. force has Docker kill the container first where it still runs.
//
// Every container the daemon removes is gone for good: an installation
// container, the container an installation reads its image through, and the
// container of a game server, which the daemon removes once the server stops,
// before it starts the server, and when the server is deleted. The daemon
// starts no container it removed again, and the next container of the image
// gets volumes of its own, so nothing reaches those volumes any more, and each
// removal that kept them would leave another set of them on the node. Docker
// removes no named volume, and nothing mounted into the container: the server
// directory and the directories of docker_volumes stay.
func (pm *Docker) removeContainer(ctx context.Context, nameOrID string, force bool) error {
	_, err := pm.client.ContainerRemove(ctx, nameOrID, client.ContainerRemoveOptions{Force: force, RemoveVolumes: true})

	return err
}

// removeImageProbe removes the container nameOrID that imageArchive reads the
// image through, with its volumes. One that is not there is no failure.
func (pm *Docker) removeImageProbe(ctx context.Context, nameOrID string) error {
	err := pm.removeContainer(ctx, nameOrID, true)
	if err != nil && !cerrdefs.IsNotFound(err) {
		return errors.Wrapf(err, "failed to remove the container %s the installation image was read through", nameOrID)
	}

	return nil
}

// readArchive reads what archive answers with for path, at most
// maxImageArchiveSize bytes: an archive that holds a larger file is cut short,
// and its header tells the size the lookup refuses, see archivedFile.
func readArchive(ctx context.Context, archive containerArchive, path string) ([]byte, error) {
	stream, err := archive(ctx, path)
	if err != nil {
		return nil, err
	}
	defer stream.Close()

	content, err := io.ReadAll(io.LimitReader(stream, maxImageArchiveSize))
	if err != nil {
		return nil, errors.Wrapf(err, "failed to read %s in the installation image", path)
	}

	return content, nil
}

// containerArchive reads paths in the container containerID through the
// archive endpoint of the engine. Docker sends a symlink as it is, without
// following it.
func (pm *Docker) containerArchive(containerID string) containerArchive {
	return func(ctx context.Context, path string) (io.ReadCloser, error) {
		res, err := pm.client.CopyFromContainer(ctx, containerID, client.CopyFromContainerOptions{SourcePath: path})
		if cerrdefs.IsNotFound(err) {
			return nil, errors.Wrapf(os.ErrNotExist, "%s in the installation container", path)
		}

		if err != nil {
			return nil, errors.Wrapf(err, "failed to read %s in the installation container", path)
		}

		return res.Content, nil
	}
}

// runInstallContainer starts the installation container and waits for it to
// exit, streaming its output. It returns once the stream is over, so nothing
// writes to out behind the sweep that follows.
func (pm *Docker) runInstallContainer(ctx context.Context, containerID string, out io.Writer) error {
	_, _ = out.Write([]byte("Starting installation container...\n"))
	if _, err := pm.client.ContainerStart(ctx, containerID, client.ContainerStartOptions{}); err != nil {
		return errors.Wrap(err, "failed to start installation container")
	}

	logsCtx, stopLogs := context.WithCancel(ctx)
	defer stopLogs()

	logsDone := make(chan struct{})
	go func() {
		defer close(logsDone)
		logs, logErr := pm.client.ContainerLogs(logsCtx, containerID, client.ContainerLogsOptions{
			ShowStdout: true,
			ShowStderr: true,
			Follow:     true,
		})
		if logErr != nil {
			return
		}
		defer logs.Close()
		_ = copyLogFrames(out, logs)
	}()

	waitLogs := func() {
		select {
		case <-logsDone:
		case <-time.After(installLogsTimeout):
			stopLogs()
			<-logsDone
		}
	}

	waitResult := pm.client.ContainerWait(ctx, containerID, client.ContainerWaitOptions{
		Condition: container.WaitConditionNotRunning,
	})

	select {
	case err := <-waitResult.Error:
		waitLogs()

		return errors.Wrap(err, "error waiting for installation container")
	case status := <-waitResult.Result:
		waitLogs()

		if status.StatusCode != 0 {
			return errors.Wrapf(errInstallationFailed, "exit code %d", status.StatusCode)
		}

		return nil
	}
}

func (pm *Docker) pullImage(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	imageName := normalizeImageName(pm.getConfig(server, keyDockerImage))
	_, _ = out.Write([]byte(fmt.Sprintf("Pulling image %s...\n", imageName)))

	if err := pm.pullImageByName(ctx, imageName, out); err != nil {
		return domain.ErrorResult, err
	}

	_, _ = out.Write([]byte("Image pulled successfully\n"))
	return domain.SuccessResult, nil
}

func (pm *Docker) pullImageByName(ctx context.Context, imageName string, out io.Writer) error {
	reader, err := pm.client.ImagePull(ctx, imageName, client.ImagePullOptions{})
	if err != nil {
		return errors.Wrap(err, "failed to pull image")
	}
	defer reader.Close()

	_, _ = io.Copy(out, reader)
	return nil
}

func (pm *Docker) Uninstall(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	if err := pm.ensureClient(ctx); err != nil {
		return domain.ErrorResult, err
	}

	containerName := pm.resolveContainerName(ctx, server)
	_, _ = out.Write([]byte(fmt.Sprintf("Removing container %s...\n", containerName)))

	// Stop container if running
	timeout := int(defaultStopTimeout.Seconds())
	_, _ = pm.client.ContainerStop(ctx, containerName, client.ContainerStopOptions{Timeout: &timeout})

	// Remove container
	err := pm.removeContainer(ctx, containerName, true)
	if err != nil && !cerrdefs.IsNotFound(err) {
		return domain.ErrorResult, errors.Wrap(err, "failed to remove container")
	}

	// Also clean up container with the other name if different
	legacyName := pm.legacyContainerName(server)
	if legacyName != containerName {
		_, _ = pm.client.ContainerStop(ctx, legacyName, client.ContainerStopOptions{Timeout: &timeout})
		_ = pm.removeContainer(ctx, legacyName, true)
	}

	_, _ = out.Write([]byte("Container removed successfully\n"))
	return domain.SuccessResult, nil
}

func (pm *Docker) Start(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	if err := pm.ensureClient(ctx); err != nil {
		return domain.ErrorResult, err
	}

	containerName := pm.containerName(server)
	legacyName := pm.legacyContainerName(server)

	// Remove existing container (both new XID-based and legacy UUID-based names)
	_, _ = out.Write([]byte(fmt.Sprintf("Removing existing container %s if present...\n", containerName)))
	_ = pm.removeContainer(ctx, containerName, true)
	if legacyName != containerName {
		_ = pm.removeContainer(ctx, legacyName, true)
	}

	// Pull image if missing
	imageName := normalizeImageName(pm.getConfig(server, keyDockerImage))
	_, err := pm.client.ImageInspect(ctx, imageName)
	if err != nil {
		_, _ = out.Write([]byte(fmt.Sprintf("Image %s not found locally, pulling...\n", imageName)))
		if pullErr := pm.pullImageByName(ctx, imageName, out); pullErr != nil {
			return domain.ErrorResult, errors.Wrap(pullErr, "failed to pull image")
		}
	}

	// Build container config
	containerConfig, hostConfig, err := pm.buildContainerConfig(server)
	if err != nil {
		return domain.ErrorResult, errors.Wrap(err, "failed to build container config")
	}

	// Debug: log container configuration
	configJSON, _ := json.MarshalIndent(map[string]interface{}{
		"image":      containerConfig.Image,
		"workingDir": containerConfig.WorkingDir,
		"cmd":        containerConfig.Cmd,
		"user":       containerConfig.User,
		"env":        containerConfig.Env,
		"mounts":     hostConfig.Mounts,
	}, "", "  ")
	_, _ = out.Write([]byte(fmt.Sprintf("Container config:\n%s\n", configJSON)))

	// Create container
	_, _ = out.Write([]byte(fmt.Sprintf("Creating container %s...\n", containerName)))
	resp, err := pm.client.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:     containerConfig,
		HostConfig: hostConfig,
		Name:       containerName,
	})
	if err != nil {
		return domain.ErrorResult, errors.Wrap(err, "failed to create container")
	}

	// Start container
	_, _ = out.Write([]byte("Starting container...\n"))
	if _, err := pm.client.ContainerStart(ctx, resp.ID, client.ContainerStartOptions{}); err != nil {
		return domain.ErrorResult, errors.Wrap(err, "failed to start container")
	}

	_, _ = out.Write([]byte(fmt.Sprintf("Container %s started successfully\n", containerName)))
	return domain.SuccessResult, nil
}

func (pm *Docker) Stop(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	if err := pm.ensureClient(ctx); err != nil {
		return domain.ErrorResult, err
	}

	containerName := pm.resolveContainerName(ctx, server)
	_, _ = out.Write([]byte(fmt.Sprintf("Stopping container %s...\n", containerName)))

	timeout := int(defaultStopTimeout.Seconds())
	_, err := pm.client.ContainerStop(ctx, containerName, client.ContainerStopOptions{Timeout: &timeout})
	if err != nil && !cerrdefs.IsNotFound(err) {
		return domain.ErrorResult, errors.Wrap(err, "failed to stop container")
	}

	// Remove container after stop
	_, _ = out.Write([]byte("Removing container...\n"))
	err = pm.removeContainer(ctx, containerName, false)
	if err != nil && !cerrdefs.IsNotFound(err) {
		logger.Warn(ctx, errors.Wrap(err, "failed to remove container"))
	}

	_, _ = out.Write([]byte("Container stopped and removed successfully\n"))
	return domain.SuccessResult, nil
}

func (pm *Docker) Restart(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	_, err := pm.Stop(ctx, server, out)
	if err != nil {
		logger.Warn(ctx, errors.Wrap(err, "failed to stop container during restart"))
	}

	return pm.Start(ctx, server, out)
}

func (pm *Docker) Status(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	if err := pm.ensureClient(ctx); err != nil {
		return domain.ErrorResult, err
	}

	containerName := pm.resolveContainerName(ctx, server)
	inspect, err := pm.client.ContainerInspect(ctx, containerName, client.ContainerInspectOptions{})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			_, _ = out.Write([]byte(fmt.Sprintf("Container %s not found\n", containerName)))
			return domain.ErrorResult, nil
		}
		return domain.ErrorResult, errors.Wrap(err, "failed to inspect container")
	}

	if inspect.Container.State.Running {
		_, _ = out.Write([]byte(fmt.Sprintf("Container %s is running\n", containerName)))
		return domain.SuccessResult, nil
	}

	msg := fmt.Sprintf(
		"Container %s is not running (status: %s)\n",
		containerName, inspect.Container.State.Status,
	)
	_, _ = out.Write([]byte(msg))
	return domain.ErrorResult, nil
}

// GetOutput writes the last maxLogTailLines messages of the output of the
// container to out as they are read, see copyLogFrames. Docker cuts a line
// into messages of at most 16 KiB, but an engine that answers in its API need
// not: Podman 4.6 and older send a k8s-file line whole.
func (pm *Docker) GetOutput(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error) {
	if err := pm.ensureClient(ctx); err != nil {
		return domain.ErrorResult, err
	}

	containerName := pm.resolveContainerName(ctx, server)
	logs, err := pm.client.ContainerLogs(ctx, containerName, client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Tail:       maxLogTailLines,
	})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return domain.ErrorResult, nil
		}
		return domain.ErrorResult, errors.Wrap(err, "failed to get container logs")
	}
	defer logs.Close()

	if err = copyLogFrames(out, logs); err != nil {
		return domain.ErrorResult, errors.WithMessage(err, "failed to copy logs")
	}

	return domain.SuccessResult, nil
}

func (pm *Docker) SendInput(
	ctx context.Context, input string, server *domain.Server, _ io.Writer,
) (domain.Result, error) {
	if err := pm.ensureClient(ctx); err != nil {
		return domain.ErrorResult, err
	}

	containerName := pm.resolveContainerName(ctx, server)

	// Attach to container with stdin
	resp, err := pm.client.ContainerAttach(ctx, containerName, client.ContainerAttachOptions{
		Stream: true,
		Stdin:  true,
	})
	if err != nil {
		return domain.ErrorResult, errors.Wrap(err, "failed to attach to container")
	}
	defer resp.Close()

	// Write input to container stdin
	_, err = resp.Conn.Write([]byte(input + "\n"))
	if err != nil {
		return domain.ErrorResult, errors.Wrap(err, "failed to write to container stdin")
	}

	return domain.SuccessResult, nil
}

func (pm *Docker) Attach(
	ctx context.Context, server *domain.Server, in io.Reader, out io.Writer,
) error {
	if err := pm.ensureClient(ctx); err != nil {
		return err
	}

	containerName := pm.resolveContainerName(ctx, server)

	inspect, err := pm.client.ContainerInspect(ctx, containerName, client.ContainerInspectOptions{})
	if err != nil {
		return errors.Wrap(err, "failed to inspect container")
	}
	if !inspect.Container.State.Running {
		return ErrContainerNotRunning
	}

	resp, err := pm.client.ContainerAttach(ctx, containerName, client.ContainerAttachOptions{
		Stream: true,
		Stdin:  true,
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		return errors.Wrap(err, "failed to attach to container")
	}

	g, gctx := errgroup.WithContext(ctx)

	// Close the hijacked connection when context is done to unblock I/O goroutines.
	g.Go(func() error {
		<-gctx.Done()
		resp.Close()
		return nil
	})

	// stdin: copy input to container
	g.Go(func() error {
		_, cpErr := io.Copy(resp.Conn, in)
		if cw, ok := resp.Conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		if cpErr != nil && !errors.Is(cpErr, io.EOF) && !errors.Is(cpErr, net.ErrClosed) {
			return errors.Wrap(cpErr, "stdin copy failed")
		}
		return nil
	})

	// stdout/stderr: demultiplex container output
	g.Go(func() error {
		_, cpErr := stdcopy.StdCopy(out, out, resp.Reader)
		if cpErr != nil && !errors.Is(cpErr, io.EOF) && !errors.Is(cpErr, net.ErrClosed) {
			return errors.Wrap(cpErr, "stdout copy failed")
		}
		return nil
	})

	err = g.Wait()
	if err != nil && !errors.Is(err, context.Canceled) {
		return err
	}

	return nil
}

func (pm *Docker) buildContainerConfig(server *domain.Server) (
	*container.Config,
	*container.HostConfig,
	error,
) {
	imageName := normalizeImageName(pm.getConfig(server, keyDockerImage))
	containerName := pm.containerName(server)

	// Container working directory
	containerWorkDir := pm.getConfig(server, keyDockerWorkDir)
	if containerWorkDir == "" {
		containerWorkDir = "/server"
	}

	processWorkDirRel, err := server.ProcessWorkDirRel()
	if err != nil {
		return nil, nil, errors.WithMessage(err, "failed to resolve server process work directory")
	}

	containerProcessDir := containerProcessWorkDir(containerWorkDir, processWorkDirRel)

	// Parse command
	cmdSlice, err := pm.parseCommand(server, containerWorkDir, containerProcessDir)
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to parse start command")
	}

	// Get user IDs
	uid, gid, err := pm.getUserIDs(server)
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to get user IDs")
	}

	envVars, err := server.EnvironmentVarsWithPaths(pm.cfg, domain.CommandPaths{Dir: containerWorkDir})
	if err != nil {
		return nil, nil, errors.WithMessage(err, "failed to build server environment")
	}

	env := buildEnvSlice(envVars)

	// Container config
	containerConfig := &container.Config{
		Image:      imageName,
		Hostname:   containerName,
		WorkingDir: containerProcessDir,
		Env:        env,
		Cmd:        cmdSlice,
		User:       fmt.Sprintf("%s:%s", uid, gid),
		OpenStdin:  true,
		StdinOnce:  false,
	}

	// Host config
	hostConfig := &container.HostConfig{
		Mounts: []mount.Mount{{
			Type:   mount.TypeBind,
			Source: server.WorkDir(pm.cfg),
			Target: containerWorkDir,
		}},
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled},
	}

	// Port bindings
	portBindings, exposedPorts := pm.buildPortBindings(server)
	containerConfig.ExposedPorts = exposedPorts
	hostConfig.PortBindings = portBindings

	// Resource limits from server API
	if server.RAMLimit() > 0 {
		hostConfig.Resources.Memory = server.RAMLimit()
	}

	if server.CPULimit() > 0 {
		// Convert millicores to nanocpus: millicores * 1e6
		hostConfig.Resources.NanoCPUs = int64(server.CPULimit()) * 1_000_000
	}

	// Capabilities
	if caps := pm.getConfig(server, keyDockerCapabilities); caps != "" {
		hostConfig.CapAdd = strings.Split(caps, ",")
	}

	// Privileged mode
	if priv := pm.getConfig(server, keyDockerPrivileged); priv == "true" {
		hostConfig.Privileged = true
	}

	// DNS
	if dns := pm.getConfig(server, keyDockerDNS); dns != "" {
		dnsServers := strings.Split(dns, ",")
		dnsAddrs := make([]netip.Addr, 0, len(dnsServers))
		for _, s := range dnsServers {
			if addr, err := netip.ParseAddr(strings.TrimSpace(s)); err == nil {
				dnsAddrs = append(dnsAddrs, addr)
			}
		}
		hostConfig.DNS = dnsAddrs
	}

	// Extra volumes
	if volumes := pm.getConfig(server, keyDockerVolumes); volumes != "" {
		extraMounts := parseExtraVolumes(volumes, server.WorkDir(pm.cfg))
		hostConfig.Mounts = append(hostConfig.Mounts, extraMounts...)
	}

	// Network mode
	if networkMode := pm.getConfig(server, keyDockerNetworkMode); networkMode == "host" {
		hostConfig.NetworkMode = "host"
	}

	return containerConfig, hostConfig, nil
}

func (pm *Docker) buildPortBindings(server *domain.Server) (network.PortMap, network.PortSet) {
	portBindings := network.PortMap{}
	exposedPorts := network.PortSet{}

	ip := server.IP()
	connectPort := server.ConnectPort()
	queryPort := server.QueryPort()
	rconPort := server.RCONPort()

	// Connect port (TCP + UDP)
	addPortBinding(portBindings, exposedPorts, ip, connectPort, "tcp")
	addPortBinding(portBindings, exposedPorts, ip, connectPort, "udp")

	// Query port (UDP) if different from connect port
	if queryPort != 0 && queryPort != connectPort {
		addPortBinding(portBindings, exposedPorts, ip, queryPort, "udp")
	}

	// RCON port (TCP) if different from connect port
	if rconPort != 0 && rconPort != connectPort {
		addPortBinding(portBindings, exposedPorts, ip, rconPort, "tcp")
	}

	return portBindings, exposedPorts
}

func addPortBinding(portBindings network.PortMap, exposedPorts network.PortSet, ip string, port int, proto string) {
	portStr := fmt.Sprintf("%d/%s", port, proto)
	netPort, err := network.ParsePort(portStr)
	if err != nil {
		return
	}
	exposedPorts[netPort] = struct{}{}

	hostIP, _ := netip.ParseAddr(ip)
	portBindings[netPort] = []network.PortBinding{{
		HostIP:   hostIP,
		HostPort: strconv.Itoa(port),
	}}
}

// parseCommand builds the command that runs inside the container, where the
// host paths behind {dir} and {work_dir} do not exist: {dir} becomes the
// container path the server directory is mounted at and {work_dir} the
// container working directory.
func (pm *Docker) parseCommand(server *domain.Server, mountDir, processDir string) ([]string, error) {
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

func (pm *Docker) containerName(server *domain.Server) string {
	if name := pm.getConfig(server, keyDockerContainerName); name != "" {
		return name
	}
	return server.XID()
}

func (pm *Docker) legacyContainerName(server *domain.Server) string {
	if name := pm.getConfig(server, keyDockerContainerName); name != "" {
		return name
	}
	return server.UUID()
}

func (pm *Docker) resolveContainerName(ctx context.Context, server *domain.Server) string {
	name := pm.containerName(server)
	legacyName := pm.legacyContainerName(server)
	if name == legacyName {
		return name
	}

	_, err := pm.client.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err == nil {
		return name
	}

	_, err = pm.client.ContainerInspect(ctx, legacyName, client.ContainerInspectOptions{})
	if err == nil {
		return legacyName
	}

	return name
}

func (pm *Docker) getUserIDs(server *domain.Server) (string, string, error) {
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

func (pm *Docker) getConfig(server *domain.Server, key string) string {
	return getContainerConfig(pm.cfg, server, key)
}

func (pm *Docker) HasOwnInstallation(server *domain.Server) bool {
	installImage := pm.getConfig(server, keyDockerInstallationImage)
	installScript := pm.getConfig(server, keyDockerInstallationScript)
	return installImage != "" && installScript != ""
}

func normalizeImageName(imageName string) string {
	if imageName == "" {
		return defaultImage
	}
	// Add :latest if no tag specified
	if !strings.Contains(imageName, ":") && !strings.Contains(imageName, "@") {
		return imageName + ":latest"
	}
	return imageName
}

// normalizeLineEndings converts Windows/Mac line endings to Unix format.
func normalizeLineEndings(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n") // Windows → Unix
	s = strings.ReplaceAll(s, "\r", "\n")   // Old Mac → Unix
	return s
}

// detectShellFromShebang extracts the shell interpreter from a script's shebang line.
func detectShellFromShebang(script string) string {
	if !strings.HasPrefix(script, "#!") {
		return ""
	}
	firstLine := strings.SplitN(script, "\n", 2)[0]
	shebang := strings.TrimPrefix(firstLine, "#!")
	shebang = strings.TrimSpace(shebang)

	// Handle "#!/usr/bin/env bash" style
	if strings.HasPrefix(shebang, "/usr/bin/env ") {
		parts := strings.Fields(strings.TrimPrefix(shebang, "/usr/bin/env "))
		if len(parts) > 0 {
			return "/bin/" + parts[0]
		}
		return ""
	}

	// Return the path directly (e.g., "/bin/ash", "/bin/bash")
	if strings.HasPrefix(shebang, "/") {
		parts := strings.Fields(shebang)
		if len(parts) > 0 {
			return parts[0]
		}
	}
	return ""
}

// getInstallationEntrypoint returns the shell for running installation scripts.
// Priority: 1) config value, 2) script shebang, 3) /bin/sh fallback
func getInstallationEntrypoint(entrypointConfig, script string) string {
	if entrypointConfig != "" {
		if !strings.HasPrefix(entrypointConfig, "/") {
			return "/bin/" + entrypointConfig
		}
		return entrypointConfig
	}
	if shell := detectShellFromShebang(script); shell != "" {
		return shell
	}
	return "/bin/sh"
}

func parseExtraVolumes(volumesJSON, workDir string) []mount.Mount {
	var volumes []string
	if err := json.Unmarshal([]byte(volumesJSON), &volumes); err != nil {
		// Try parsing as comma-separated string
		volumes = strings.Split(volumesJSON, ",")
	}

	mounts := make([]mount.Mount, 0, len(volumes))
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

		m := mount.Mount{
			Type:   mount.TypeBind,
			Source: source,
			Target: parts[1],
		}

		if len(parts) >= 3 && parts[2] == "ro" {
			m.ReadOnly = true
		}

		mounts = append(mounts, m)
	}

	return mounts
}

// buildEnvSlice converts a map of environment variables to a slice of "KEY=value" strings.
func buildEnvSlice(envVars map[string]string) []string {
	env := make([]string, 0, len(envVars))
	var sb strings.Builder

	for k, v := range envVars {
		sb.Reset()
		sb.Grow(64)
		sb.WriteString(k)
		sb.WriteByte('=')
		sb.WriteString(v)
		env = append(env, sb.String())
	}

	return env
}

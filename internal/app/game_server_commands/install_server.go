package gameservercommands

import (
	"context"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emirpasic/gods/sets/hashset"
	"github.com/gameap/daemon/internal/app/archive"
	"github.com/gameap/daemon/internal/app/components"
	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/contracts"
	"github.com/gameap/daemon/internal/app/domain"
	"github.com/gameap/daemon/internal/app/fetch"
	"github.com/gameap/daemon/internal/app/fsutil"
	"github.com/gameap/daemon/internal/app/osowner"
	"github.com/gameap/daemon/pkg/logger"
	"github.com/pkg/errors"

	pb "github.com/gameap/gameap/pkg/proto"
	log "github.com/sirupsen/logrus"
)

type installAction int8

const (
	unknownAction installAction = iota
	downloadAnUnpackFromRemoteRepository
	unpackFromLocalRepository
	copyDirectoryFromLocalRepository
	installFromSteam
)

type installatorKind uint8

const (
	installer installatorKind = iota + 1
	updater
)

const maxSteamCMDInstallTries = 20

const (
	// The server directory is created with these modes when an installation
	// finds none. steamcmd runs as the game server user and gets a directory
	// nobody else looks into.
	serverDirPerm      os.FileMode = 0o755
	steamServerDirPerm os.FileMode = 0o750

	// serverDirOwnerAccess is what the owner of the server directory needs to
	// list it, enter it and put entries into it. A daemon that is not root
	// writes into the directory as its owner, see openToItsOwner.
	serverDirOwnerAccess os.FileMode = 0o700

	// downloadedFilePerm is the mode of a downloaded file that is kept as it is.
	downloadedFilePerm os.FileMode = 0o644

	// maxReportedSkippedLinks bounds the lines one archive adds to the
	// installation output for the symlinks it was not allowed to create.
	maxReportedSkippedLinks = 20

	// maxReportedLeftAlone bounds the lines one tree adds to the installation
	// output for the entries its owner or group was not changed of.
	maxReportedLeftAlone = 20

	// A repository file that is kept as it is, is written under a name made
	// of these and a random part between them until it is complete, see
	// stageFile.
	stagedFilePrefix = ".gameap-install-"
	stagedFileSuffix = fsutil.StagedFileSuffix
)

var repeatableSteamCMDInstallResults = hashset.New(7, 8)

var ErrDefinedNoGameInstallationRulesError = errors.New("could not determine the rules for installing the game")

var (
	errAllInstallationMethodsFailed = errors.New("all installation methods failed")
	errInstallViaSteamCMDFailed     = errors.New("failed to install via steamcmd")
	errFailedToExecuteAfterScript   = errors.New("failed to execute after installation script")
	errUnknownInstallationAction    = errors.New("unknown installation action")
	errEmptyArchive                 = errors.New("the archive holds no files")
	errWouldRunAsRoot               = errors.New("the command would run as root")
	errUserWithoutIDs               = errors.New("the user has no uid or gid")
	errAllBelowUnfollowedLinks      = errors.New(
		"nothing of the archive was unpacked: all of it lies below symlinks that are not followed",
	)
)

// afterInstallScriptProcessManagers are the process managers the after install
// script is run with. They run the game server on the node as the user of the
// server, and the script runs there as that user too. A container manager runs
// the game server in a container, and installs it in one given
// docker_installation_image and docker_installation_script: the script would be
// the one thing of the server run on the node itself.
var afterInstallScriptProcessManagers = []string{"tmux", "systemd", "simple"}

// afterInstallScriptFailure is the failure of the after install script, which
// runs once the files of a source are in place. The next source would not make
// up for it: the script is removed by then, and the source would install
// without it.
type afterInstallScriptFailure struct {
	error
}

func (f afterInstallScriptFailure) Unwrap() error {
	return f.error
}

func (f afterInstallScriptFailure) Cause() error {
	return f.error
}

func isAfterInstallScriptFailure(err error) bool {
	var failure afterInstallScriptFailure

	return errors.As(err, &failure)
}

// treeFailure is the failure of an installation rule over the tree of the
// server directory rather than over its source: the server directory cannot be
// opened, written to or handed over. The next source would meet the same tree.
type treeFailure struct {
	error
}

func (f treeFailure) Unwrap() error {
	return f.error
}

func (f treeFailure) Cause() error {
	return f.error
}

// onTheTree marks err as a failure over the tree of the server directory.
func onTheTree(err error) error {
	if err == nil {
		return nil
	}

	return treeFailure{err}
}

func isTreeFailure(err error) bool {
	var failure treeFailure

	return errors.As(err, &failure)
}

type installationRule struct {
	SourceValue string
	Action      installAction
}

type installServer struct {
	serverRepo    domain.ServerRepository
	installOutput io.ReadWriter
	statusCommand contracts.GameServerCommand
	stopCommand   contracts.GameServerCommand
	startCommand  contracts.GameServerCommand
	installator   *installator
	baseCommand
	kind                              installatorKind
	serverWasActiveBeforeInstallation bool
}

func newUpdateServer(
	cfg *config.Config,
	executor contracts.Executor,
	processManager contracts.ProcessManager,
	serverRepo domain.ServerRepository,
	statusCommand contracts.GameServerCommand,
	stopCommand contracts.GameServerCommand,
	startCommand contracts.GameServerCommand,
	confineOpts ...fsutil.ConfineOption,
) *installServer {
	buffer := components.NewSafeBuffer()
	inst := newUpdater(cfg, executor, buffer, confineOpts...)

	return &installServer{
		baseCommand:   newBaseCommand(cfg, executor, processManager),
		installator:   inst,
		serverRepo:    serverRepo,
		kind:          updater,
		installOutput: buffer,
		statusCommand: statusCommand,
		stopCommand:   stopCommand,
		startCommand:  startCommand,
	}
}

func newInstallServer(
	cfg *config.Config,
	executor contracts.Executor,
	processManager contracts.ProcessManager,
	serverRepo domain.ServerRepository,
	statusCommand contracts.GameServerCommand,
	stopCommand contracts.GameServerCommand,
	startCommand contracts.GameServerCommand,
	confineOpts ...fsutil.ConfineOption,
) *installServer {
	buffer := components.NewSafeBuffer()
	inst := newInstallator(cfg, executor, buffer, confineOpts...)

	return &installServer{
		baseCommand:   newBaseCommand(cfg, executor, processManager),
		installator:   inst,
		serverRepo:    serverRepo,
		kind:          installer,
		installOutput: buffer,
		statusCommand: statusCommand,
		stopCommand:   stopCommand,
		startCommand:  startCommand,
	}
}

func (cmd *installServer) Execute(ctx context.Context, server *domain.Server) error {
	defer func() {
		cmd.SetComplete()
	}()

	server.AffectInstall()

	var err error

	err = cmd.stopServerIfNeeded(ctx, server)
	if err != nil {
		return err
	}

	if cmd.cfg.Scripts.Install != "" {
		err = cmd.installByScript(ctx, server)
	} else {
		err = cmd.install(ctx, server)
	}

	if err != nil {
		cmd.SetResult(ErrorResult)
		return errors.WithMessage(err, "[game_server_commands.installServer] failed to install game server")
	}

	_, err = cmd.processManager.Install(ctx, server, cmd.installOutput)
	if err != nil {
		cmd.SetResult(ErrorResult)
		return errors.WithMessage(err, "failed to execute process manager install")
	}

	return cmd.startServerIfNeeded(ctx, server)
}

func (cmd *installServer) ReadOutput() []byte {
	var out []byte

	if cmd.statusCommand != nil {
		out = append(out, cmd.statusCommand.ReadOutput()...)
	}

	if cmd.stopCommand != nil {
		out = append(out, cmd.stopCommand.ReadOutput()...)
	}

	installOutput, err := io.ReadAll(cmd.installOutput)
	if err != nil {
		return nil
	}
	out = append(out, installOutput...)

	if cmd.startCommand != nil {
		out = append(out, cmd.startCommand.ReadOutput()...)
	}

	return out
}

func (cmd *installServer) stopServerIfNeeded(ctx context.Context, server *domain.Server) error {
	if server.InstallationStatus() != domain.ServerInstalled {
		return nil
	}

	err := cmd.statusCommand.Execute(ctx, server)
	if err != nil {
		return errors.WithMessage(
			err,
			"[game_server_commands.installServer] failed to check server status before installation/updating",
		)
	}

	if cmd.statusCommand.Result() != SuccessResult {
		cmd.serverWasActiveBeforeInstallation = false
		return nil
	}

	cmd.serverWasActiveBeforeInstallation = true

	err = cmd.stopCommand.Execute(ctx, server)
	if err != nil {
		return errors.WithMessage(
			err,
			"[game_server_commands.installServer] failed to stop server before installation/updating",
		)
	}

	return nil
}

func (cmd *installServer) startServerIfNeeded(ctx context.Context, server *domain.Server) error {
	if !cmd.serverWasActiveBeforeInstallation {
		return nil
	}

	// The start command would refuse anyway, but as an error, and a scheduled
	// update that did everything it was asked to would be reported as failed.
	if server.IsSuspended() {
		logger.Info(ctx, "Game server is suspended, it is not started again after installation/updating")
		_, _ = cmd.installOutput.Write([]byte(suspendedServerNotStartedAgain))

		return nil
	}

	err := cmd.startCommand.Execute(ctx, server)
	if err != nil {
		return errors.WithMessage(
			err,
			"[game_server_commands.installServer] failed to start server after installation/updating",
		)
	}

	return nil
}

func (cmd *installServer) installByScript(ctx context.Context, server *domain.Server) error {
	args, err := makeFullCommand(cmd.cfg, server, cmd.cfg.Scripts.Install, "")
	if err != nil {
		cmd.SetComplete()
		cmd.SetResult(ErrorResult)
		_, _ = cmd.installOutput.Write([]byte(err.Error()))

		return errors.WithMessage(err, "[game_server_commands.installServer] failed to build install script command")
	}

	_, _ = cmd.installOutput.Write([]byte("Executing install script ...\n"))

	result, err := cmd.executor.ExecWithWriterArgs(ctx, args, cmd.installOutput, contracts.ExecutorOptions{
		WorkDir: cmd.cfg.WorkPath,
	})

	cmd.SetComplete()
	cmd.SetResult(result)

	if err != nil {
		return errors.WithMessage(err, "[game_server_commands.installServer] failed to install by script")
	}

	if result == SuccessResult {
		_, _ = cmd.installOutput.Write([]byte("\nExecuting install script successfully completed\n"))
	} else {
		_, _ = cmd.installOutput.Write([]byte("\nExecuting script ended with an error\n"))
	}

	return nil
}

func (cmd *installServer) install(ctx context.Context, server *domain.Server) error {
	sd := installationRulesDefiner{replacements: cmd.cfg.RemoteRepositoryReplacements}

	game := server.Game()
	gameMod := server.GameMod()

	gameRules := sd.DefineGameRules(&game)
	if len(gameRules) == 0 && !cmd.processManager.HasOwnInstallation(server) {
		return ErrDefinedNoGameInstallationRulesError
	}

	if len(gameRules) > 0 {
		_, _ = cmd.installOutput.Write([]byte("Installing game files ...\n"))

		err := cmd.installator.Install(ctx, server, gameRules)
		if err != nil {
			cmd.SetResult(ErrorResult)
			return err
		}

		if cmd.kind != updater {
			gameModRules := sd.DefineGameModRules(&gameMod)

			if len(gameModRules) > 0 {
				_, _ = cmd.installOutput.Write([]byte("\n\n"))
				_, _ = cmd.installOutput.Write([]byte("Installing game mod files ...\n"))

				err = cmd.installator.Install(ctx, server, gameModRules)
				if err != nil {
					cmd.SetResult(ErrorResult)
					return err
				}
			}
		}
	}

	cmd.SetResult(SuccessResult)

	return nil
}

type installationRulesDefiner struct {
	replacements config.RepositoryReplacements
}

func (d *installationRulesDefiner) DefineGameRules(game *domain.Game) []*installationRule {
	var rules []*installationRule

	if game.LocalRepository != "" {
		rule := d.defineLocalRepositoryRule(game.LocalRepository)
		if rule != nil {
			rules = append(rules, rule)
		}
	}

	if game.RemoteRepository != "" {
		rules = append(rules, d.defineRemoteRepositoryRules(game.RemoteRepository)...)
	}

	if game.SteamAppID > 0 {
		rule := &installationRule{
			SourceValue: game.SteamAppID.String(),
			Action:      installFromSteam,
		}
		if game.SteamAppSetConfig != "" {
			rule.SourceValue += " " + game.SteamAppSetConfig
		}

		rules = append(rules, rule)
	}

	return rules
}

func (d *installationRulesDefiner) defineLocalRepositoryRule(localRepository string) *installationRule {
	rule := &installationRule{
		SourceValue: localRepository,
	}

	stat, err := os.Stat(localRepository)
	if err != nil {
		log.Warning(err)
		return nil
	}

	if stat.Mode().IsDir() {
		rule.Action = copyDirectoryFromLocalRepository
	} else if stat.Mode().IsRegular() {
		rule.Action = unpackFromLocalRepository
	}

	return rule
}

func (d *installationRulesDefiner) defineRemoteRepositoryRules(remoteRepository string) []*installationRule {
	parsedURL, err := url.Parse(remoteRepository)
	if err != nil {
		log.Warning(err)
		return nil
	}

	if parsedURL.Host == "" {
		return nil
	}

	candidates := buildRemoteRepositoryCandidates(remoteRepository, d.replacements)

	rules := make([]*installationRule, 0, len(candidates))
	for _, candidate := range candidates {
		rules = append(rules, &installationRule{
			SourceValue: candidate,
			Action:      downloadAnUnpackFromRemoteRepository,
		})
	}

	return rules
}

func (d *installationRulesDefiner) DefineGameModRules(gameMod *domain.GameMod) []*installationRule {
	var rules []*installationRule

	if gameMod.LocalRepository != "" {
		rule := d.defineLocalRepositoryRule(gameMod.LocalRepository)
		if rule != nil {
			rules = append(rules, rule)
		}
	}

	if gameMod.RemoteRepository != "" {
		rules = append(rules, d.defineRemoteRepositoryRules(gameMod.RemoteRepository)...)
	}

	return rules
}

// installator puts the files of a game server into its directory.
//
// The directory belongs to the tenant of the server, and where the daemon runs
// as root the installation does not: it unpacks archives and hands the tree to
// the game server user with privileges the tenant has no claim to. Every step
// taken with them therefore goes through one *os.Root, opened at the server
// directory by way of the work directory (fsutil.OpenDir), and never through a
// path. A path is resolved again by every call that takes it, through whatever
// the tenant has put in the way by then: a symlink under the name of an archive
// entry, in place of one of its directories, or in place of the server
// directory itself.
type installator struct {
	cfg      *config.Config
	executor contracts.Executor
	output   io.ReadWriter
	kind     installatorKind
	// confineOpts name the boundaries the server directory is opened within,
	// in addition to the directory itself.
	confineOpts []fsutil.ConfineOption

	// What the installation learns about the node it runs on, kept apart for
	// the tests to choose: the operating system, whether the daemon runs as
	// root and the account a user name stands for.
	goos       string
	isRoot     func() bool
	lookupUser func(name string) (*user.User, error)
	// written are the files the installation run by Install has written into
	// the server directory, see chown.
	written *osowner.Written
	// dirMode is the mode the archive of the rule being installed has for the
	// server directory itself, which the directory takes once it has been
	// handed over, see install and serverDirMode.
	dirMode *os.FileMode
	// hardLinksProtected tells whether the node protects hard links, see
	// osowner.Handover. Tests choose.
	hardLinksProtected func() bool
}

func newInstallator(
	cfg *config.Config, executor contracts.Executor, output io.ReadWriter, confineOpts ...fsutil.ConfineOption,
) *installator {
	return newInstallatorOfKind(installer, cfg, executor, output, confineOpts)
}

func newUpdater(
	cfg *config.Config, executor contracts.Executor, output io.ReadWriter, confineOpts ...fsutil.ConfineOption,
) *installator {
	return newInstallatorOfKind(updater, cfg, executor, output, confineOpts)
}

func newInstallatorOfKind(
	kind installatorKind,
	cfg *config.Config,
	executor contracts.Executor,
	output io.ReadWriter,
	confineOpts []fsutil.ConfineOption,
) *installator {
	return &installator{
		cfg:                cfg,
		executor:           executor,
		output:             output,
		kind:               kind,
		confineOpts:        confineOpts,
		goos:               runtime.GOOS,
		isRoot:             isRootUser,
		lookupUser:         user.Lookup,
		hardLinksProtected: osowner.HardLinksProtected,
	}
}

func (in *installator) Install(ctx context.Context, server *domain.Server, rules []*installationRule) error {
	owner, err := ownerOf(server)
	if err != nil {
		in.writeOutput(ctx, err.Error())

		return err
	}

	createsDir := in.serverDirMissing(server)

	in.written = osowner.NewWritten()

	var success bool

	for i, rule := range rules {
		if rule.Action == unknownAction {
			log.Error("Unknown action found suddenly")

			continue
		}

		err = in.install(ctx, server, *rule, owner, createsDir)
		if err != nil {
			_, _ = in.output.Write([]byte(err.Error() + "\n"))
			log.Error(err)

			// A source without the script would otherwise go through, and the
			// installation with it, although its script failed.
			if isAfterInstallScriptFailure(err) {
				if i < len(rules)-1 {
					in.writeOutput(ctx, "The other installation sources are not tried: the after install script failed")
				}

				return err
			}

			// The sources after this one would meet the same tree. steamcmd
			// would run over a tree an update has just failed on, and an
			// installation that did not do what it was asked to would end as
			// one that went through.
			if isTreeFailure(err) {
				if i < len(rules)-1 {
					in.writeOutput(
						ctx,
						"The other installation sources are not tried: the server directory, not the source, is in the way",
					)
				}

				return err
			}

			continue
		}

		success = true
		break
	}

	if err != nil {
		return err
	}

	if !success {
		return errAllInstallationMethodsFailed
	}

	return nil
}

// ownerOf looks the game server user up, once for all the rules of an
// installation: an archive gives every entry it unpacks the owner, and a
// lookup by name may go as far as a directory service of the node.
func ownerOf(server *domain.Server) (osowner.Options, error) {
	owner, err := osowner.Resolved(osowner.Options{User: server.User()})
	if err != nil {
		return osowner.Options{}, errors.WithMessagef(
			err, "[game_server_commands.installator] failed to look up the game server user %q", server.User(),
		)
	}

	return owner, nil
}

// serverDirMissing reports whether the server directory is not there yet: the
// rules of this installation are the ones to create it.
func (in *installator) serverDirMissing(server *domain.Server) bool {
	root, err := fsutil.OpenOwnDir(in.cfg.WorkDir(), server.Dir(), in.serverDirOpts(server)...)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}

	_ = root.Close()

	return false
}

// install runs one rule. owner is the game server user, and createsDir tells
// that the server directory was not there before the installation.
func (in *installator) install(
	ctx context.Context,
	server *domain.Server,
	rule installationRule,
	owner osowner.Options,
	createsDir bool,
) error {
	dst := server.WorkDir(in.cfg)
	in.dirMode = nil

	perm := serverDirPerm
	if rule.Action == installFromSteam {
		perm = steamServerDirPerm
	}

	root, err := fsutil.OpenDir(in.cfg.WorkDir(), server.Dir(), perm, in.serverDirOpts(server)...)
	if errors.Is(err, fsutil.ErrNotOwnDir) {
		return onTheTree(errors.WithMessagef(
			err, "[game_server_commands.installator] failed to open server directory %q", server.Dir(),
		))
	}

	if err != nil {
		return onTheTree(errors.WithMessagef(
			err,
			"[game_server_commands.installator] failed to open server directory %q inside the work directory, "+
				"symlinks that lead out of it are not followed",
			server.Dir(),
		))
	}
	defer root.Close()

	if !in.isRoot() {
		if err := openToItsOwner(root); err != nil {
			return onTheTree(errors.WithMessagef(
				err, "[game_server_commands.installator] failed to open server directory %q to its owner", server.Dir(),
			))
		}
	}

	// A source tried before steamcmd has created the directory with the mode
	// of the files it installs, and failed after that. steamcmd is given the
	// directory it would have created.
	if rule.Action == installFromSteam && createsDir {
		if err := root.Chmod(".", steamServerDirPerm); err != nil {
			return onTheTree(errors.Wrapf(
				err, "[game_server_commands.installator] failed to set the mode of server directory %q", server.Dir(),
			))
		}
	}

	switch rule.Action {
	case downloadAnUnpackFromRemoteRepository:
		err = in.downloadAndUnpackFiles(ctx, root, dst, rule.SourceValue, owner)
	case unpackFromLocalRepository:
		err = in.unpackLocalFile(ctx, root, dst, rule.SourceValue, owner)
	case copyDirectoryFromLocalRepository:
		err = in.copyDirectoryFromLocalRepository(ctx, root, dst, rule.SourceValue)
	case installFromSteam:
		err = in.installFromSteam(ctx, in.cfg, in.output, server, root, rule.SourceValue, owner)
	default:
		err = errUnknownInstallationAction
	}

	if err != nil {
		return err
	}

	err = in.chown(ctx, root, owner)
	if err != nil {
		err = errors.WithMessage(err, "[game_server_commands.installator] failed to chown files")
		in.writeOutput(ctx, err.Error())
		return onTheTree(err)
	}

	// The hand-over gives the server directory itself last. One that was closed
	// to the other users of the node, as one an installation container left
	// locked to root with what it holds unchecked, stays closed until then,
	// whatever mode the archive has for it.
	if in.dirMode != nil {
		mode := in.serverDirMode(*in.dirMode)

		if err = root.Chmod(".", mode); err != nil {
			err = errors.Wrapf(err,
				"[game_server_commands.installator] failed to give server directory %q the mode %04o, taken from its archive",
				server.Dir(), uint32(mode.Perm()),
			)
			in.writeOutput(ctx, err.Error())

			return onTheTree(err)
		}
	}

	err = in.runAfterInstallScript(ctx, root, server, dst)
	if err != nil {
		return afterInstallScriptFailure{err}
	}

	return nil
}

// openToItsOwner gives the server directory root is opened at the access of its
// owner, see serverDirOwnerAccess, where it lacks it, and nothing for anyone
// else. A daemon that is not root owns the directory and writes into it as its
// owner, from whatever source and in whatever order the entries come. A
// directory an earlier tar or the game server closed to its owner, as one a
// tar listed with 0555, would fail the installation otherwise, at the first
// entry put into it or taken out of it.
func openToItsOwner(root *os.Root) error {
	info, err := root.Stat(".")
	if err != nil {
		return errors.Wrap(err, "failed to stat the directory")
	}

	mode := info.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
	if mode&serverDirOwnerAccess == serverDirOwnerAccess {
		return nil
	}

	return errors.Wrap(root.Chmod(".", mode|serverDirOwnerAccess), "failed to chmod the directory")
}

// serverDirMode is the mode the server directory is given for perm, the mode
// its archive has for it. A daemon that is not root keeps the access of the
// owner in it, see openToItsOwner: the game servers run as that user as well,
// and can give the access back to themselves at any time, so taking it away
// closes the directory to nobody but the next update.
func (in *installator) serverDirMode(perm os.FileMode) os.FileMode {
	if in.isRoot() {
		return perm
	}

	return perm | serverDirOwnerAccess
}

// unpacking says what becomes of a repository file once it is at hand: an
// archive is unpacked, anything else is stored under its own name.
type unpacking struct {
	archive bool
	// format is what an archive is unpacked as. Left unspecified, the archive
	// tells by its content and its name.
	format pb.ArchiveFormat
}

// unpackingByName reads off the name of a file whether it is an archive. The
// content does not tell a game distributed as an archive from one distributed
// as a jar, which is an archive only to whatever looks inside.
func unpackingByName(name string) unpacking {
	return unpacking{archive: archive.IsArchiveName(name)}
}

// unpackingOf reads off a source what becomes of its file. The name decides
// unless the source says otherwise with its archive parameter: false keeps a
// file with the name of an archive as it is, true unpacks one whose name does
// not tell, and the name of a format unpacks it as that format, whatever the
// file is called and looks like.
func unpackingOf(source *fetch.Source) (unpacking, error) {
	value := source.Archive()
	if value == "" {
		return unpackingByName(source.Name()), nil
	}

	if unpack, err := strconv.ParseBool(value); err == nil {
		return unpacking{archive: unpack}, nil
	}

	format, ok := archive.FormatByName(value)
	if !ok {
		return unpacking{}, errors.Errorf(
			"unsupported archive parameter %q of the source: true, false or a format is expected, one of %s",
			value, strings.Join(archive.FormatNames(), ", "),
		)
	}

	return unpacking{archive: true, format: format}, nil
}

// downloadAndUnpackFiles fetches a remote repository file and installs it. An
// archive is downloaded into the temporary directory, where no tenant can
// reach it, and unpacked once it is complete and, for a source with a
// checksum, verified. A file kept as it is is downloaded next to its place in
// the server directory, see downloadFile. Either way, the server directory
// sees a finished file or none.
func (in *installator) downloadAndUnpackFiles(
	ctx context.Context,
	root *os.Root,
	dst string,
	rawSource string,
	owner osowner.Options,
) error {
	source, err := fetch.Parse(rawSource)
	if err != nil {
		return errors.WithMessage(err, "[game_server_commands.installator] failed to download files")
	}

	// Before the download: a file is not fetched to find out that the source
	// asks for what cannot be done with it.
	how, err := unpackingOf(source)
	if err != nil {
		return errors.WithMessage(err, "[game_server_commands.installator] failed to download files")
	}

	// The source as it may be shown: the output is read by whoever looks at the
	// task, and the link is what gives access to the repository.
	in.writeOutput(ctx, "Downloading and unpacking from "+source.String()+" to "+dst+" ...")

	progressTracker := components.NewDownloadProgressTracker(in.output, 5*time.Second)

	if !how.archive {
		err = downloadFile(ctx, root, source, progressTracker, in.written.Add)
	} else {
		err = in.downloadArchive(ctx, root, source, how, progressTracker, owner)
	}

	if err != nil {
		return err
	}

	in.writeOutput(ctx, "Downloading successfully completed")

	return nil
}

func (in *installator) downloadArchive(
	ctx context.Context,
	root *os.Root,
	source *fetch.Source,
	how unpacking,
	tracker fetch.ProgressTracker,
	owner osowner.Options,
) error {
	downloaded, err := os.CreateTemp("", "gameap-install-*")
	if err != nil {
		return errors.Wrap(err, "[game_server_commands.installator] failed to create a file to download to")
	}
	defer func() {
		_ = downloaded.Close()
		_ = os.Remove(downloaded.Name())
	}()

	_, err = source.Download(ctx, downloaded, tracker)
	if err != nil {
		return errors.WithMessage(err, "[game_server_commands.installator] failed to download files")
	}

	return in.installFile(ctx, root, downloaded, source.Name(), how, downloadedFilePerm, owner)
}

// downloadFile downloads a remote repository file that is kept as it is into
// the server directory: under a staged name next to its place, which it takes
// once the download is complete and, for a source with a checksum, verified,
// see stageFile. A regular file that stood under its name keeps its mode, see
// keptPerm. placed is told of the file, see stageFile.
func downloadFile(
	ctx context.Context,
	root *os.Root,
	source *fetch.Source,
	tracker fetch.ProgressTracker,
	placed func(os.FileInfo),
) error {
	name := source.Name()

	var downloadErr error

	err := stageFile(root, name, keptPerm(root, name, downloadedFilePerm), placed, func(w io.Writer) error {
		out := &writeRecorder{w: w}

		if _, err := source.Download(ctx, out, tracker); err != nil {
			downloadErr = errors.WithMessage(err, "[game_server_commands.installator] failed to download files")

			// What could not be written is the server directory's failure,
			// a full disk say. Anything else is the source's.
			if out.err != nil {
				downloadErr = onTheTree(downloadErr)
			}
		}

		return downloadErr
	})

	switch {
	case err == nil:
		return nil
	case downloadErr != nil:
		return err
	default:
		return errors.WithMessagef(err, "[game_server_commands.installator] failed to store %q", name)
	}
}

// keptPerm is the mode a file stored under name in the directory root is
// opened at is given: that of the regular file standing there, which whoever
// runs the game server may have changed since, making a downloaded binary
// executable, and perm for a file stored anew. Only the permission bits are
// kept, never the setuid and setgid ones.
func keptPerm(root *os.Root, name string, perm os.FileMode) os.FileMode {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return perm
	}

	return info.Mode().Perm()
}

// writeRecorder passes what is written on to w and keeps the first error w
// gives: it tells a copy that failed over its destination from one that failed
// over its source.
type writeRecorder struct {
	w   io.Writer
	err error
}

func (r *writeRecorder) Write(p []byte) (int, error) {
	n, err := r.w.Write(p)
	if err != nil && r.err == nil {
		r.err = err
	}

	return n, err
}

func (in *installator) unpackLocalFile(
	ctx context.Context,
	root *os.Root,
	dst string,
	source string,
	owner osowner.Options,
) error {
	in.writeOutput(ctx, "Unpacking from "+source+" to "+dst+" ...")
	in.warnOfRepositoryWriters(ctx, source)

	file, err := fsutil.OpenFileNoSymlinks(source)
	if err != nil {
		return repositoryOpenError(err, "file", source)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return errors.Wrap(err, "[game_server_commands.installator] failed to stat the local repository file")
	}

	name := filepath.Base(source)

	err = in.installFile(ctx, root, file, name, unpackingByName(name), info.Mode().Perm(), owner)
	if err != nil {
		return err
	}

	in.writeOutput(ctx, "Unpacking successfully completed")

	return nil
}

// installFile puts a repository file into the server directory: an archive is
// unpacked, anything else is stored under its own name with perm.
func (in *installator) installFile(
	ctx context.Context,
	root *os.Root,
	file *os.File,
	name string,
	how unpacking,
	perm os.FileMode,
	owner osowner.Options,
) error {
	if !how.archive {
		err := storeFile(root, name, file, perm, in.written.Add)
		if err != nil {
			return errors.WithMessagef(err, "[game_server_commands.installator] failed to store %q", name)
		}

		return nil
	}

	result, err := archive.ExtractTree(ctx, file, name, root, archive.TreeOptions{
		Owner:    owner,
		Format:   how.format,
		Placed:   in.written.Add,
		DestMode: func(perm os.FileMode) { in.dirMode = new(perm) },
	})
	if err != nil {
		err = errors.WithMessagef(err, "[game_server_commands.installator] failed to unpack %q", name)
		if archive.IsSourceError(err) {
			return err
		}

		return onTheTree(err)
	}

	// Before the archive is turned away as empty: the links left out are the
	// likely reason it holds nothing else.
	in.reportStrippedPrefixes(ctx, result.StrippedPrefixes)
	in.reportSkippedLinks(ctx, result.SkippedLinks)
	in.reportUnfollowedLinks(ctx, "of the archive", "unpacked", result.UnfollowedLinks)

	if result.FilesProcessed == 0 {
		if len(result.UnfollowedLinks) > 0 {
			return onTheTree(errors.WithMessagef(
				errAllBelowUnfollowedLinks, "[game_server_commands.installator] failed to unpack %q", name,
			))
		}

		return errors.WithMessagef(errEmptyArchive, "[game_server_commands.installator] failed to unpack %q", name)
	}

	return nil
}

// reportStrippedPrefixes tells in the installation output that absolute entry
// names of an archive were unpacked below the server directory, in the words
// of GNU tar, which does the same.
func (in *installator) reportStrippedPrefixes(ctx context.Context, prefixes []string) {
	if len(prefixes) == 0 {
		return
	}

	quoted := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		quoted = append(quoted, "'"+prefix+"'")
	}

	in.writeOutput(ctx, "Removing leading "+strings.Join(quoted, ", ")+" from member names")
}

// reportUnfollowedLinks tells in the installation output which symlinks of the
// server directory the entries of the source below them were left out for:
// they lead out of the directory or nowhere and are not followed. The server
// keeps them, and whatever lies where they lead stays as it was.
func (in *installator) reportUnfollowedLinks(ctx context.Context, of, done string, links []fsutil.UnfollowedLink) {
	for i, link := range links {
		if i == maxReportedSkippedLinks {
			in.writeOutput(ctx, "... and "+strconv.Itoa(len(links)-i)+" more symlinks were not followed")

			return
		}

		entries := strconv.Itoa(link.Entries) + " entries"
		if link.Entries == 1 {
			entries = "1 entry"
		}

		in.writeOutput(
			ctx,
			"Warning: "+entries+" "+of+" below "+strconv.Quote(link.Link)+" were not "+done+
				": it is a symlink to "+strconv.Quote(link.Target)+
				" that is not followed inside the server directory: "+link.Reason,
		)
	}
}

// reportSkippedLinks tells in the installation output which symlinks of the
// archive were not created. The installation goes on without them, and a game
// that misses one of them is otherwise hard to explain.
func (in *installator) reportSkippedLinks(ctx context.Context, skipped []archive.SkippedLink) {
	for i, link := range skipped {
		if i == maxReportedSkippedLinks {
			in.writeOutput(ctx, "... and "+strconv.Itoa(len(skipped)-i)+" more symlinks were not created")

			return
		}

		in.writeOutput(
			ctx,
			"Warning: symlink "+strconv.Quote(link.Name)+" -> "+strconv.Quote(link.Target)+
				" was not created: "+link.Reason,
		)
	}
}

// reportLeftAlone tells in the installation output which entries of a tree
// were not done as the rest: what an entry with more names than one leads to
// may be any file of the node, and stays as it is. A file that was removed
// from the tree instead, see osowner.Handover, is told as such. rest says what
// became of the entries past those named: a share of a tree removes nothing.
func (in *installator) reportLeftAlone(ctx context.Context, tree, done, rest string, report osowner.Report) {
	told := 0

	for _, entry := range report.Skipped {
		if told == maxReportedLeftAlone {
			break
		}

		what := "was not " + done
		if entry.Removed {
			what = "was removed"
		}

		in.writeOutput(ctx, "Warning: "+strconv.Quote(entry.Name)+" in the "+tree+" "+what+": "+entry.Reason)
		told++
	}

	if more := report.Count - told; more > 0 {
		in.writeOutput(ctx, "... and "+strconv.Itoa(more)+" more entries were "+rest)
	}
}

// storeFile writes src into the directory root is opened at, under name and in
// place of what stands there. placed is told of the file, see stageFile.
//
// The file is written next to its destination and renamed onto it once it is
// complete. What stood under the name stays until then, so a write that fails
// leaves the server with the file it had. The rename takes the place of a
// symlink under that name and does not write through it. A directory there is
// not replaced, as with an archive entry: the file is not stored then.
func storeFile(root *os.Root, name string, src io.ReadSeeker, perm os.FileMode, placed func(os.FileInfo)) error {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return errors.Wrap(err, "failed to rewind the source")
	}

	return stageFile(root, name, perm, placed, func(w io.Writer) error {
		out := &writeRecorder{w: w}

		_, err := io.Copy(out, src)
		if err == nil {
			return nil
		}

		err = errors.Wrap(err, "failed to write the file")
		if out.err != nil {
			return onTheTree(err)
		}

		return err
	})
}

// stageFile puts what write writes under name in the directory root is opened
// at, in place of what stands there, the way storeFile describes: under a
// staged name first, renamed onto name once write is through. An error of
// write is returned as it is, and the staged file taken away.
//
// The staged file is closed to everybody but the daemon until then: nothing
// that is not complete, or not verified yet, can be run or read in the server
// directory. Staged files an installation that was cut short left behind are
// taken away before.
//
// placed, when given, is told of the file, as its descriptor describes it once
// it is written: the installation hands what it wrote to the game server user,
// see installator.chown.
func stageFile(
	root *os.Root, name string, perm os.FileMode, placed func(os.FileInfo), write func(io.Writer) error,
) error {
	removeStagedFiles(root)

	var writeErr error

	err := fsutil.PutFile(root, name, stagedFilePrefix, 0o600, func(out *os.File) error {
		if writeErr = write(out); writeErr != nil {
			return writeErr
		}

		// The mode asked for is set on the file itself: creating it is subject
		// to the umask, and its name may lead elsewhere by now.
		if err := out.Chmod(perm); err != nil {
			return errors.Wrap(err, "failed to set the file mode")
		}

		if placed == nil {
			return nil
		}

		info, err := out.Stat()
		if err != nil {
			return errors.Wrap(err, "failed to stat the file")
		}

		placed(info)

		return nil
	})
	if writeErr != nil {
		return writeErr
	}

	return onTheTree(err)
}

const (
	// stagedListBatch is how many names of the server directory
	// removeStagedFiles reads at a time.
	stagedListBatch = 1024

	// maxStagedRemovals bounds the staged files removeStagedFiles takes away
	// at once.
	maxStagedRemovals = 256
)

// removeStagedFiles takes away the staged files of stageFile left in the
// directory root is opened at: a daemon stopped in the middle of a download
// leaves its file behind. Nobody else names a file that way. A directory under
// such a name is not one of them, and is left as it is.
//
// The tenant can put as many entries into the server directory as its disk
// holds, under such names as well. The directory is read stagedListBatch names
// at a time, and no more than maxStagedRemovals files under such names are
// kept, and taken away once the listing is done with: a listing that goes on
// past names removed from the directory may skip others on some file systems,
// see Go issue 20841. A directory is not counted among them, as it stays:
// however many the tenant makes, they keep no file from being taken away.
// What a listing that fails has read is taken away all the same.
func removeStagedFiles(root *os.Root) {
	dir, err := root.Open(".")
	if err != nil {
		return
	}

	var staged []string

	for len(staged) < maxStagedRemovals {
		names, err := dir.Readdirnames(stagedListBatch)

		for _, name := range names {
			if len(staged) == maxStagedRemovals ||
				!strings.HasPrefix(name, stagedFilePrefix) || !strings.HasSuffix(name, stagedFileSuffix) {
				continue
			}

			if info, err := root.Lstat(name); err == nil && !info.IsDir() {
				staged = append(staged, name)
			}
		}

		if err != nil {
			break
		}
	}

	_ = dir.Close()

	for _, name := range staged {
		if info, err := root.Lstat(name); err == nil && !info.IsDir() {
			_ = root.Remove(name)
		}
	}
}

func (in *installator) copyDirectoryFromLocalRepository(
	ctx context.Context,
	root *os.Root,
	dst string,
	source string,
) error {
	in.writeOutput(ctx, "Copying files from "+source+" to "+dst+" ...")
	in.warnOfRepositoryWriters(ctx, source)

	sourceRoot, err := fsutil.OpenRootNoSymlinks(source)
	if err != nil {
		err = repositoryOpenError(err, "directory", source)
		in.writeOutput(ctx, err.Error())
		return err
	}
	defer sourceRoot.Close()

	var unfollowed []fsutil.UnfollowedLink

	// As with an archive, a file of the repository takes the place of a symlink
	// standing under its name instead of being written to where the link leads,
	// and what lies below a link that leads out of the server directory is left
	// out.
	err = fsutil.CopyTree(sourceRoot, ".", root, ".", fsutil.CopyOptions{
		Unfollowed: func(link fsutil.UnfollowedLink) {
			unfollowed = append(unfollowed, link)
		},
		Placed: in.written.Add,
	})

	in.reportUnfollowedLinks(ctx, "of the local repository", "copied", unfollowed)

	// A copy that failed over the repository is one more source that failed, as
	// an archive that could not be read is. Any other failure is the tree's: the
	// next source is not tried over it.
	if err != nil {
		err = errors.WithMessage(err, "[game_server_commands.installator] failed to copy files")
		in.writeOutput(ctx, err.Error())

		if fsutil.IsSourceError(err) {
			return err
		}

		return onTheTree(err)
	}

	in.writeOutput(ctx, "Copying files successfully completed")

	return nil
}

func (in *installator) installFromSteam(
	ctx context.Context,
	cfg *config.Config,
	output io.Writer,
	server *domain.Server,
	root *os.Root,
	source string,
	owner osowner.Options,
) error {
	execCmd := in.makeSteamCMDCommand(source, server)

	in.writeOutput(ctx, "Installing from steam ...")

	steamCMDDir, err := in.openSteamCMDDir()
	if err != nil {
		err = errors.WithMessagef(err, "steamcmd directory %s is not accessible", cfg.SteamCMDPath)
		in.writeOutput(ctx, err.Error())

		return err
	}

	err = in.shareSteamCMDDir(ctx, steamCMDDir, owner)
	_ = steamCMDDir.Close()

	if err != nil {
		err = errors.Wrapf(err, "failed to share steamcmd directory %s with the game server group", cfg.SteamCMDPath)
		in.writeOutput(ctx, err.Error())

		return err
	}

	// steamcmd is started by its path, which is resolved once more: a process
	// is not started through a root. The root the directory was opened by
	// confines what the daemon does to the tree as root, sharing it. It does
	// not vouch for what runs from the tree, which the group of the game
	// servers may write to, and steamcmd runs as the user of the server.
	executorOptions, err := in.asServerUser(server, contracts.ExecutorOptions{
		WorkDir:         cfg.SteamCMDPath,
		FallbackWorkDir: server.WorkDir(in.cfg),
		Env:             map[string]string{"HOME": cfg.SteamCMDPath},
	})
	if err != nil {
		err = errors.WithMessage(err, "steamcmd is not run")
		in.writeOutput(ctx, err.Error())

		return err
	}

	// steamcmd runs as the game server user and has to own the directory it
	// installs into before it starts.
	err = in.chown(ctx, root, owner)
	if err != nil {
		err = errors.Wrapf(err, "failed to chown server work directory %s", server.WorkDir(in.cfg))
		in.writeOutput(ctx, err.Error())

		return err
	}

	installTries := maxSteamCMDInstallTries
	var result int
	for installTries > 0 {
		result, err = in.executor.ExecWithWriter(
			ctx,
			execCmd,
			output,
			executorOptions,
		)
		var exitErr *exec.ExitError
		if err != nil && !errors.As(err, &exitErr) {
			return errors.WithMessage(err, "failed to execute steamcmd")
		}
		if exitErr != nil {
			result = exitErr.ExitCode()
		}

		if result == SuccessResult {
			break
		}

		if !repeatableSteamCMDInstallResults.Contains(result) {
			break
		}

		installTries--
	}

	if result != SuccessResult {
		return errInstallViaSteamCMDFailed
	}

	return nil
}

// shareSteamCMDDir makes the steamcmd tree writable for the group of the game
// servers, see osowner.ApplyGroupSharedRecursiveInRoot.
//
// The tree is all there is below the directory, whatever stands under its
// name. Where a user other than root can put another directory there, that
// user picks what is shared: the directory of another game server, or the one
// all of them lie in. Below a directory that is the work directory or holds it
// there are the game servers of the node as well. Sharing either would let
// every user of that group write to the files of other servers. Such a
// directory is left as it is, and the installation output says so: steamcmd is
// given a directory of its own, that only root can replace.
func (in *installator) shareSteamCMDDir(ctx context.Context, steamCMDDir *os.Root, owner osowner.Options) error {
	// A daemon that is not root shares nothing, and neither does one on
	// Windows: there is nothing to say then.
	sharing := in.isRoot() && in.goos != "windows"

	if sharing {
		if reason, replaceable := replaceableDir(steamCMDDir, in.cfg.SteamCMDPath); replaceable {
			in.writeOutput(
				ctx,
				"Warning: steamcmd directory "+in.cfg.SteamCMDPath+" is not shared with the game server group: "+
					reason+". A user other than root could put another directory in its place, "+
					"the directory of another game server among them. Keep steamcmd_path in a directory "+
					"only root can change, with no symlink on the way to it, such as /opt/gameap/steamcmd",
			)

			return nil
		}
	}

	holdsWorkDir, err := holdsDir(steamCMDDir, in.cfg.WorkDir())
	if err != nil {
		return errors.WithMessage(err, "failed to tell whether it holds the work directory")
	}

	if holdsWorkDir {
		if sharing {
			in.writeOutput(
				ctx,
				"Warning: steamcmd directory "+in.cfg.SteamCMDPath+" holds the work directory "+in.cfg.WorkDir()+
					" and is not shared with the game server group: the game servers would be shared along with it. "+
					"Point steamcmd_path to a directory of its own",
			)
		}

		return nil
	}

	shared := owner
	shared.Group = in.cfg.SteamConfig.Group

	skipped, err := osowner.ApplyGroupSharedRecursiveInRootReporting(steamCMDDir, shared)

	in.reportLeftAlone(
		ctx, "steamcmd directory "+in.cfg.SteamCMDPath, "shared with the game server group", "left as they were", skipped,
	)

	return err
}

// replaceableDir tells why the directory opened as root, configured as p, may
// not be the one root put there: a user other than root can change a
// directory on the way to it, see nonRootChanger, there is a symlink on the
// way, or the path does not lead to root at all. p itself may be anyone's: who
// owns it changes what lies in it, not what stands under its name.
//
// The directories on the way are looked at first. Once only root can change
// them, what the path leads to stays as it is found next.
func replaceableDir(root *os.Root, p string) (string, bool) {
	if dir, how, found := nonRootChanger(filepath.Dir(filepath.Clean(p))); found {
		return dir + " " + how, true
	}

	named, err := fsutil.OpenRootNoSymlinks(p)
	if err != nil {
		return err.Error(), true
	}
	defer named.Close()

	namedInfo, err := named.Stat(".")
	if err != nil {
		return errors.Wrap(err, "failed to stat it").Error(), true
	}

	opened, err := root.Stat(".")
	if err != nil {
		return errors.Wrap(err, "failed to stat it").Error(), true
	}

	if !os.SameFile(namedInfo, opened) {
		return "it was replaced while it was being opened", true
	}

	return "", false
}

// holdsDir reports whether dir is the directory root is opened at or lies
// below it. They are compared as directories and not by name: a directory can
// be spelled in more than one way.
func holdsDir(root *os.Root, dir string) (bool, error) {
	rootInfo, err := root.Stat(".")
	if err != nil {
		return false, errors.Wrap(err, "failed to stat the directory")
	}

	// The directories dir lies in are the ones its name leads through once the
	// links in it are resolved. A directory that is not there yet has only the
	// name it is configured by.
	current := dir
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		current = resolved
	}

	current, err = filepath.Abs(current)
	if err != nil {
		return false, errors.Wrapf(err, "failed to make %q absolute", dir)
	}

	for {
		if info, err := os.Stat(current); err == nil && os.SameFile(rootInfo, info) {
			return true, nil
		}

		parent := filepath.Dir(current)
		if parent == current {
			return false, nil
		}

		current = parent
	}
}

func (in *installator) makeSteamCMDCommand(appID string, server *domain.Server) string {
	execCmd := strings.Builder{}

	execCmd.WriteString(filepath.Join(in.cfg.SteamCMDPath, config.SteamCMDExecutableFile))

	execCmd.WriteString(" +force_install_dir \"")
	execCmd.WriteString(server.WorkDir(in.cfg))
	execCmd.WriteString("\"")

	if in.cfg.SteamConfig.Login != "" && in.cfg.SteamConfig.Password != "" {
		execCmd.WriteString(" +login ")
		execCmd.WriteString(in.cfg.SteamConfig.Login)
		execCmd.WriteString(" ")
		execCmd.WriteString(in.cfg.SteamConfig.Password)
	} else {
		execCmd.WriteString(" +login anonymous")
	}

	execCmd.WriteString(" +app_update ")
	execCmd.WriteString(appID)

	if in.kind == installer {
		execCmd.WriteString(" validate")
	}

	execCmd.WriteString(" +quit")

	return execCmd.String()
}

// openSteamCMDDir opens the steamcmd directory as the root its tree is shared
// with the game server group through.
//
// The directory may lie in the work directory, next to the game servers, where
// the user they run as can put a symlink in its place. It is reached through
// the work directory then, like a server directory, and a link that leads out
// of it fails the installation. A directory the operator keeps elsewhere is
// opened by its path. Either is shared only when nobody but root could have
// put it there, see shareSteamCMDDir.
func (in *installator) openSteamCMDDir() (*os.Root, error) {
	if rel, ok := relativeToWorkDir(in.cfg.WorkDir(), in.cfg.SteamCMDPath); ok {
		steamCMDDir, err := fsutil.OpenExistingDir(in.cfg.WorkDir(), rel, in.confineOpts...)
		if err != nil {
			return nil, errors.WithMessage(
				err,
				"failed to open it inside the work directory, symlinks that lead out of it are not followed",
			)
		}

		return steamCMDDir, nil
	}

	steamCMDDir, err := os.OpenRoot(in.cfg.SteamCMDPath)
	if err != nil {
		return nil, errors.Wrap(err, "failed to open directory")
	}

	return steamCMDDir, nil
}

// relativeToWorkDir expresses dir relative to workDir when it lies inside.
//
// The two are compared by their names, and a directory has more than one: the
// operator may have configured either of them through a symlink of the node,
// /srv for /mnt/data/srv. The work directory is therefore tried as configured
// and with its links resolved, and dir as configured and with the links of the
// directory holding it resolved. One match is enough: a directory that can be
// reached inside the work directory is one a tenant may have got to.
//
// The last element of dir is never resolved. What stands under that name is
// what the caller is about to open.
//
// A relative name is compared as the directory it names for whoever opens it:
// from the directory the daemon runs in, which may well be the work directory.
func relativeToWorkDir(workDir, dir string) (string, bool) {
	if dir == "" {
		return "", false
	}

	if abs, err := filepath.Abs(workDir); err == nil {
		workDir = abs
	}

	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}

	bases := []string{workDir}
	if resolved, err := filepath.EvalSymlinks(workDir); err == nil {
		bases = append(bases, resolved)
	}

	dirs := []string{dir}
	if parent, err := filepath.EvalSymlinks(filepath.Dir(dir)); err == nil {
		dirs = append(dirs, filepath.Join(parent, filepath.Base(dir)))
	}

	for _, base := range bases {
		for _, candidate := range dirs {
			rel, err := filepath.Rel(base, candidate)
			if err == nil && filepath.IsLocal(rel) {
				return rel, true
			}
		}
	}

	return "", false
}

// chown hands the server directory root is opened at to owner. Where hard links
// are not protected, a file of another user is handed over only when this
// installation wrote it, see osowner.Handover: one it did not write may be a
// file of the node with no other name left.
func (in *installator) chown(ctx context.Context, root *os.Root, owner osowner.Options) error {
	skipped, err := osowner.ApplyRecursiveInRootReporting(root, owner, osowner.Handover{
		Written:            in.written,
		HardLinksProtected: in.hardLinksProtected(),
	})

	in.reportLeftAlone(ctx, "server directory", "given to "+owner.User, "left as they were, or removed", skipped)

	if err != nil {
		err = errors.WithMessage(err, "[game_server_commands.installator] chown failed")
		in.writeOutput(ctx, err.Error())

		return err
	}

	return nil
}

// asServerUser makes opts run a command as the user of the game server.
//
// A daemon that runs as root runs what the tenant of a game server has a hand
// in as the user of that server, never as itself: the after install script is
// a file of the tenant, and steamcmd runs from a tree the game servers write
// to. A server without a user, or with one that is root, leaves nobody to run
// the command as but root, and the command is refused. A daemon that is not
// root cannot run a command as anyone else, and opts are left as they are.
func (in *installator) asServerUser(
	server *domain.Server, opts contracts.ExecutorOptions,
) (contracts.ExecutorOptions, error) {
	if !in.isRoot() {
		return opts, nil
	}

	name := server.User()
	if name == "" {
		return opts, errors.WithMessage(errWouldRunAsRoot, "the game server has no user (su_user)")
	}

	systemUser, err := in.lookupUser(name)
	if err != nil {
		return opts, errors.Wrapf(err, "failed to look up game server user %q", name)
	}

	// The executor drops privileges only when it is given both ids, and runs
	// the command as root otherwise.
	if systemUser.Uid == "" || systemUser.Gid == "" {
		return opts, errors.WithMessagef(errUserWithoutIDs, "game server user %q", name)
	}

	if uid, convErr := strconv.Atoi(systemUser.Uid); convErr == nil && uid == 0 {
		return opts, errors.WithMessagef(errWouldRunAsRoot, "game server user %q has uid 0", name)
	}

	opts.UID = systemUser.Uid
	opts.GID = systemUser.Gid

	return opts, nil
}

// runAfterInstallScript runs the script a game server may carry in its
// directory under domain.AfterInstallScriptName once its files are installed.
//
// The script is a file of the tenant: whoever writes to the server directory,
// through the file manager of the panel or as the game server, decides what it
// is and what it does. It is run as the user of the game server (see
// asServerUser), and only where the game server itself runs on the node as
// that user. On Windows the daemon cannot run it as anyone but itself, and a
// PE image is started under any name.
//
// A script that is not run because of the process manager, or because it would
// run as root, is left where it is: the game server may run it itself, with no
// more rights than it has anyway, as the FiveM runner does on its first start.
// Any other script is removed: once it has run, whatever its outcome, when it
// cannot be run, on Windows, when it is not a regular file and on an update,
// which runs no script. What stands under its name is looked at and removed
// through the root the installation holds, never by its path: a symlink and
// not what it leads to.
func (in *installator) runAfterInstallScript(
	ctx context.Context, root *os.Root, server *domain.Server, serverPath string,
) error {
	if in.kind != installer {
		in.removeAfterInstallScript(ctx, root)

		return nil
	}

	info, err := root.Lstat(domain.AfterInstallScriptName)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		in.removeAfterInstallScript(ctx, root)

		return errors.Wrapf(err, "failed to stat after install script %s", domain.AfterInstallScriptName)
	}

	if reason := in.afterInstallScriptRemoval(info); reason != "" {
		in.dropAfterInstallScript(ctx, root, reason)

		return nil
	}

	if !slices.Contains(afterInstallScriptProcessManagers, in.cfg.ProcessManager.Name) {
		in.leaveAfterInstallScript(
			ctx,
			"it is run only with the "+strings.Join(afterInstallScriptProcessManagers, ", ")+
				" process managers, not with "+strconv.Quote(in.cfg.ProcessManager.Name)+
				"; a container installation needs docker_installation_image and docker_installation_script",
		)

		return nil
	}

	opts, err := in.asServerUser(server, contracts.ExecutorOptions{})
	if errors.Is(err, errWouldRunAsRoot) {
		in.leaveAfterInstallScript(ctx, err.Error())

		return nil
	}

	defer in.removeAfterInstallScript(ctx, root)

	if err != nil {
		return errors.WithMessagef(err, "after install script %s is not run", domain.AfterInstallScriptName)
	}

	opts.WorkDir, err = filepath.Abs(serverPath)
	if err != nil {
		return errors.Wrapf(err, "failed to make server directory %s absolute", serverPath)
	}

	in.writeOutput(ctx, "Executing after install script "+domain.AfterInstallScriptName)

	// A process is not started through a root: the script is run by its path,
	// which the tenant can point elsewhere between the look above and the start.
	// What starts then runs with no more rights than the game server, which can
	// start anything anyway. The path is the one argument it is and not a
	// command line to split: the name of a server directory may hold a space.
	script := filepath.Join(opts.WorkDir, domain.AfterInstallScriptName)

	result, err := in.executor.ExecWithWriterArgs(ctx, []string{script}, in.output, opts)
	if err != nil {
		return errors.WithMessage(err, "failed to execute after install script")
	}

	if result != SuccessResult {
		return errors.WithMessage(errFailedToExecuteAfterScript, afterInstallScriptExit(result))
	}

	return nil
}

// afterInstallScriptExit tells how the after install script ended with result.
// The executor gives -1 for a script killed by a signal, which has no exit code.
func afterInstallScriptExit(result int) string {
	if result < 0 {
		return domain.AfterInstallScriptName + " was killed by a signal"
	}

	return domain.AfterInstallScriptName + " exited with code " + strconv.Itoa(result)
}

// afterInstallScriptRemoval tells why the after install script described by
// info is removed without being run, or returns "" when it is not.
func (in *installator) afterInstallScriptRemoval(info os.FileInfo) string {
	switch {
	case in.goos == "windows":
		return "after install scripts are not run on Windows"
	case !info.Mode().IsRegular():
		return "it is " + fileKind(info.Mode()) + ", not a regular file"
	default:
		return ""
	}
}

func (in *installator) dropAfterInstallScript(ctx context.Context, root *os.Root, reason string) {
	in.writeOutput(ctx, "After install script "+domain.AfterInstallScriptName+" is not run and is removed: "+reason)
	in.removeAfterInstallScript(ctx, root)
}

func (in *installator) leaveAfterInstallScript(ctx context.Context, reason string) {
	in.writeOutput(
		ctx,
		"After install script "+domain.AfterInstallScriptName+" is not run and is left in place: "+reason,
	)
}

// removeAfterInstallScript removes whatever stands under the name of the after
// install script, a tree as deep and as wide as the tenant made it among them,
// see fsutil.RemoveAll. A tree stops being taken away once ctx is done, and
// what was not reached yet stays. A script that stays does not fail the
// installation: the next one decides about it as this one did.
func (in *installator) removeAfterInstallScript(ctx context.Context, root *os.Root) {
	err := fsutil.RemoveAll(ctx, root, domain.AfterInstallScriptName)
	if err == nil {
		return
	}

	err = errors.WithMessagef(err, "failed to remove after install script %s", domain.AfterInstallScriptName)
	logger.Error(ctx, err)
	in.writeOutput(ctx, err.Error())
}

// fileKind names the kind of file mode describes, for a message.
func fileKind(mode os.FileMode) string {
	switch {
	case mode&os.ModeSymlink != 0:
		return "a symlink"
	case mode.IsDir():
		return "a directory"
	case mode&os.ModeNamedPipe != 0:
		return "a named pipe"
	default:
		return "a special file (" + mode.String() + ")"
	}
}

// serverDirConfinement returns the boundaries the directory of server is
// opened within, by its installation and by its removal alike: those opts
// name, and the directories the node keeps for itself, which are no directory
// of a game server under whatever name the server is given one of them. A
// directory a symlink leads to has to belong to root or to the user the server
// runs as, see fsutil.WithServerUser.
func serverDirConfinement(
	cfg *config.Config, server *domain.Server, opts []fsutil.ConfineOption,
) []fsutil.ConfineOption {
	return append(
		slices.Clip(opts),
		fsutil.WithReservedDirs(cfg.SteamCMDPath, cfg.ToolsPath),
		fsutil.WithServerUser(server.User()),
	)
}

// serverDirOpts returns the boundaries the directory of server is opened
// within, see serverDirConfinement.
func (in *installator) serverDirOpts(server *domain.Server) []fsutil.ConfineOption {
	return serverDirConfinement(in.cfg, server, in.confineOpts)
}

func (in *installator) writeOutput(ctx context.Context, line string) {
	_, err := in.output.Write([]byte(line))
	if err != nil {
		logger.Error(ctx, err)
	}

	_, err = in.output.Write([]byte("\n"))
	if err != nil {
		logger.Error(ctx, err)
	}
}

package domain

import (
	"strconv"
	"strings"

	"github.com/gameap/daemon/pkg/shellquote"
	"github.com/pkg/errors"
)

// CommandPaths overrides the directory placeholders for a command that runs
// where the host paths are not visible, such as inside a container. An empty
// field keeps the host value.
type CommandPaths struct {
	Dir     string
	WorkDir string
}

// BuildCommandArgs turns a wrapper template and a server command template into a
// concrete argument vector. Both templates are tokenized first and placeholders
// are substituted into the individual tokens afterwards, so every substituted
// value (server name, vars, rcon password, ...) always stays within a single
// argument regardless of the spaces, quotes or shell metacharacters it contains.
//
// The {command} placeholder is the only one that may expand into more than one
// argument: as a standalone token in the wrapper it is replaced by the tokens of
// the server command.
func BuildCommandArgs(
	cfg workDirReader,
	server *Server,
	wrapperTemplate string,
	serverCommand string,
) ([]string, error) {
	return BuildCommandArgsWithPaths(cfg, server, wrapperTemplate, serverCommand, CommandPaths{})
}

// BuildCommandArgsWithPaths is BuildCommandArgs with {dir} and {work_dir}
// pointed at the given paths.
func BuildCommandArgsWithPaths(
	cfg workDirReader,
	server *Server,
	wrapperTemplate string,
	serverCommand string,
	paths CommandPaths,
) ([]string, error) {
	if wrapperTemplate == "" {
		return nil, nil
	}

	wrapTokens, err := shellquote.Split(wrapperTemplate)
	if err != nil {
		return nil, errors.WithMessage(err, "failed to split command wrapper template")
	}

	var cmdTokens []string
	if serverCommand != "" {
		cmdTokens, err = shellquote.Split(serverCommand)
		if err != nil {
			return nil, errors.WithMessage(err, "failed to split server command")
		}
	}

	replacer, err := newServerReplacer(cfg, server, paths)
	if err != nil {
		return nil, err
	}

	args := make([]string, 0, len(wrapTokens)+len(cmdTokens))
	for _, token := range wrapTokens {
		if token == "{command}" {
			for _, cmdToken := range cmdTokens {
				args = append(args, replacer.Replace(cmdToken))
			}

			continue
		}

		args = append(args, replacer.Replace(token))
	}

	return args, nil
}

// MakeFullCommand builds the argument vector of a command the daemon runs on
// its own behalf, such as scripts.install and scripts.delete. The template is
// tokenized before the placeholders are substituted, as in BuildCommandArgs.
//
// It used to substitute into the template and leave the splitting to the
// executor, so a value with a space or a quote in it turned into arguments of
// its own. Those scripts run as root on a daemon that runs as root, and the
// values include what a tenant sets: the server variables and settings.
func MakeFullCommand(
	cfg workDirReader,
	server *Server,
	commandTemplate string,
	serverCommand string,
) ([]string, error) {
	return BuildCommandArgs(cfg, server, commandTemplate, serverCommand)
}

func ReplaceShortCodes(commandTemplate string, cfg workDirReader, server *Server) (string, error) {
	replacer, err := newServerReplacer(cfg, server, CommandPaths{})
	if err != nil {
		return "", err
	}

	return replacer.Replace(commandTemplate), nil
}

// newServerReplacer builds a single-pass replacer for all supported
// placeholders. A single pass means a substituted value is never re-scanned, so
// one variable value cannot expand another variable's placeholder, and the
// result no longer depends on Go map iteration order. Built-in placeholders are
// registered before server variables, so a variable cannot shadow a built-in:
// {dir} is the server directory and {work_dir} the directory the process runs
// in, even when a server variable is called work_dir.
//
// {game} is the one exception: the games catalogue defines it as a mod variable
// (Quake 2 starts with "+set game {game}" and a variable game=baseq2), so a
// variable named game wins and the game start code is only the fallback.
//
// It fails when the configured work_dir is not a relative path inside the
// server directory; the same value is rejected again before the server starts.
func newServerReplacer(cfg workDirReader, server *Server, paths CommandPaths) (*strings.Replacer, error) {
	// The configured work_dir is validated even when the placeholder is
	// overridden, so a container command fails on the same values as a host one.
	processWorkDir, err := server.ProcessWorkDir(cfg)
	if err != nil {
		return nil, errors.WithMessage(err, "failed to resolve server process work directory")
	}

	dir := server.WorkDir(cfg)

	if paths.Dir != "" {
		dir = paths.Dir
	}

	if paths.WorkDir != "" {
		processWorkDir = paths.WorkDir
	}

	vars := server.Vars()

	const builtinPairs = 34

	pairs := make([]string, 0, builtinPairs+6*len(vars))
	pairs = append(pairs,
		"{dir}", dir,
		"{work_dir}", processWorkDir,
		"{uuid}", server.UUID(),
		"{uuid_short}", server.UUIDShort(),
		"{id}", strconv.Itoa(server.ID()),
		"{host}", server.IP(),
		"{ip}", server.IP(),
		"{port}", strconv.Itoa(server.ConnectPort()),
		"{SERVER_PORT}", strconv.Itoa(server.ConnectPort()),
		"{PORT}", strconv.Itoa(server.ConnectPort()),
		"{query_port}", strconv.Itoa(server.QueryPort()),
		"{rcon_port}", strconv.Itoa(server.RCONPort()),
		"{rcon_password}", server.RCONPassword(),
		"{user}", server.User(),
		"{node_work_path}", cfg.WorkDir(),
		"{node_tools_path}", cfg.ToolsDir(),
	)

	for k, v := range vars {
		pairs = append(pairs,
			"{"+k+"}", v,
			"{"+strings.ToLower(k)+"}", v,
			"{"+strings.ToUpper(k)+"}", v,
		)
	}

	pairs = append(pairs, "{game}", server.Game().StartCode)

	return strings.NewReplacer(pairs...), nil
}

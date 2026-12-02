package contracts

import (
	"context"
	"io"
	"time"

	"github.com/gameap/daemon/internal/app/domain"
)

type Cache interface {
	Set(ctx context.Context, key string, val interface{}, ttl time.Duration)
	Get(ctx context.Context, key string)
	Delete(ctx context.Context, key string)
}

type Store interface {
	Set(ctx context.Context, key string, val interface{})
	Get(ctx context.Context, key string)
	Delete(ctx context.Context, key string)
}

type OutputReader interface {
	ReadOutput() []byte
}

type CommandResultReader interface {
	OutputReader
	Result() int
	IsComplete() bool
}

type GameServerCommand interface {
	CommandResultReader

	Execute(ctx context.Context, server *domain.Server) error
}

type Executor interface {
	Exec(ctx context.Context, command string, options ExecutorOptions) ([]byte, int, error)
	ExecWithWriter(ctx context.Context, command string, out io.Writer, options ExecutorOptions) (int, error)

	// ExecArgs and ExecWithWriterArgs execute a pre-tokenized argument vector
	// directly, without any shell-style splitting. Callers that build a command
	// from user-controlled values must use these so each value stays a single
	// argument.
	ExecArgs(ctx context.Context, args []string, options ExecutorOptions) ([]byte, int, error)
	ExecWithWriterArgs(ctx context.Context, args []string, out io.Writer, options ExecutorOptions) (int, error)
}

type ProcessManager interface {
	Install(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error)
	Uninstall(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error)

	Start(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error)
	Stop(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error)
	Restart(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error)
	Status(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error)
	GetOutput(ctx context.Context, server *domain.Server, out io.Writer) (domain.Result, error)
	SendInput(ctx context.Context, input string, server *domain.Server, out io.Writer) (domain.Result, error)

	// Attach connects to the process stdin/stdout for interactive I/O.
	// Blocks until ctx is cancelled, in is closed, or an error occurs.
	Attach(ctx context.Context, server *domain.Server, in io.Reader, out io.Writer) error

	// Metrics collects runtime metrics for the given server (cpu, memory,
	// network, ...). Returns structured samples instead of writing text
	// because they are forwarded to the panel via Prometheus-like proto
	// messages, not displayed to a human. Implementations should not
	// return an error for "metrics unavailable" — they should return an
	// empty slice (or only liveness metrics) and log on debug instead.
	Metrics(ctx context.Context, server *domain.Server) ([]domain.Metric, error)

	// HasOwnInstallation checks if the ProcessManager can install server files itself.
	HasOwnInstallation(server *domain.Server) bool
}

type DomainPrimitiveValidator interface {
	Validate() error
}

type ExecutorOptions struct {
	Env             map[string]string
	WorkDir         string
	FallbackWorkDir string
	UID             string
	GID             string

	// SearchWorkDir makes a bare program name, one without a path separator,
	// be looked up in WorkDir before PATH. Only the commands of a game server
	// set it: their WorkDir is the server directory, and the start command
	// names a program shipped with the server. Any other command finds a bare
	// name in PATH alone, because the directory it runs in may be one a tenant
	// writes to, and a file put there under the name of a system program would
	// run instead of it. A name with a separator, like ./run.sh, is resolved
	// against WorkDir either way.
	//
	// A command that sets it is also not held to what a root daemon requires
	// of the programs it runs as root (see components.ExecWithWriterArgs): the
	// files of a game server belong to its tenant, and running them is what
	// such a command is for.
	SearchWorkDir bool
}

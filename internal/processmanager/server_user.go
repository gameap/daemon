package processmanager

import (
	"os"
	"os/user"

	"github.com/gameap/daemon/internal/app/domain"
	"github.com/pkg/errors"
)

// geteuid is os.Geteuid, a variable so that tests can see what a daemon that
// runs as root does without being root. It is -1 on Windows.
var geteuid = os.Geteuid

// serverUser returns the account the game server runs as: the user configured
// for it, or the one the daemon runs as when it has none.
func serverUser(server *domain.Server) (*user.User, error) {
	if server.User() == "" {
		u, err := user.Current()
		if err != nil {
			return nil, errors.Wrap(err, "failed to get current user")
		}

		return u, nil
	}

	u, err := user.Lookup(server.User())
	if err != nil {
		return nil, errors.Wrapf(err, "failed to lookup user %s", server.User())
	}

	return u, nil
}

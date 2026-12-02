package processmanager

import (
	"path"
	"strings"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/domain"
)

// installationContainerWorkDir is where the server directory is mounted inside
// the short-lived installation container, for both docker and podman.
const installationContainerWorkDir = "/mnt/server"

// The places a container configuration value is looked up in, by priority.
const (
	containerConfigFromServerVars = "the server variables"
	containerConfigFromGameMod    = "the game mod metadata"
	containerConfigFromGame       = "the game metadata"
	containerConfigFromConfig     = "process_manager.config"
)

// containerConfigValue is a configuration value and where it was found.
type containerConfigValue struct {
	value string
	// key is the name the value was found under, and source what holds it.
	// A message that tells the operator to change the value names them.
	key    string
	source string
}

// getContainerConfig retrieves configuration value with priority:
// 1. Server vars
// 2. GameMod metadata
// 3. Game metadata
// 4. ProcessManager config
func getContainerConfig(cfg *config.Config, server *domain.Server, key string) string {
	return lookupContainerConfig(cfg, server, key).value
}

// lookupContainerConfig is getContainerConfig that tells where the value was
// found. An empty value is not found, and the next place is looked at.
func lookupContainerConfig(cfg *config.Config, server *domain.Server, key string) containerConfigValue {
	if val, ok := server.Vars()[key]; ok && val != "" {
		return containerConfigValue{value: val, key: key, source: containerConfigFromServerVars}
	}

	if val, ok := server.GameMod().Metadata[key]; ok {
		if strVal, isStr := val.(string); isStr && strVal != "" {
			return containerConfigValue{value: strVal, key: key, source: containerConfigFromGameMod}
		}
	}

	if val, ok := server.Game().Metadata[key]; ok {
		if strVal, isStr := val.(string); isStr && strVal != "" {
			return containerConfigValue{value: strVal, key: key, source: containerConfigFromGame}
		}
	}

	if cfg.ProcessManager.Config != nil {
		// Map docker_ prefixed keys to config keys without prefix
		configKey := strings.TrimPrefix(key, "docker_")
		if val, ok := cfg.ProcessManager.Config[configKey]; ok && val != "" {
			return containerConfigValue{value: val, key: configKey, source: containerConfigFromConfig}
		}
		// Also check with original key
		if val, ok := cfg.ProcessManager.Config[key]; ok && val != "" {
			return containerConfigValue{value: val, key: key, source: containerConfigFromConfig}
		}
	}

	return containerConfigValue{}
}

// containerProcessWorkDir joins the server's relative process work directory
// onto the container path the server directory is mounted at. The mount itself
// stays on the server directory; only the container working directory moves.
func containerProcessWorkDir(containerWorkDir, rel string) string {
	if rel == "." {
		return containerWorkDir
	}

	return path.Join(containerWorkDir, rel)
}

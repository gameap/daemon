package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdatePaths(t *testing.T) {
	cfg := &Config{
		CACertificateFile:    "./certs/ca.crt",
		CertificateChainFile: "./certs/server.crt",
		PrivateKeyFile:       "./certs/server.key",
	}

	updatedCfg := updatePaths(configPath, cfg)

	assert.Equal(t, caCertificateFilePath, updatedCfg.CACertificateFile)
	assert.Equal(t, certificateChainFilePath, updatedCfg.CertificateChainFile)
	assert.Equal(t, privateKeyFilePath, updatedCfg.PrivateKeyFile)
}

func TestUpdatePaths_EmptyFilePaths(t *testing.T) {
	cfg := &Config{}

	updatedCfg := updatePaths(configPath, cfg)

	assert.Empty(t, updatedCfg.CACertificateFile)
	assert.Empty(t, updatedCfg.CertificateChainFile)
	assert.Empty(t, updatedCfg.PrivateKeyFile)
}

// The startup checks of a Windows node look at who can change the config file
// the daemon was started with.
func TestLoad_RemembersTheConfigFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gameap-daemon.yaml")
	require.NoError(t, os.WriteFile(path, []byte(
		"ds_id: 1\napi_key: key\ngrpc:\n  address: 127.0.0.1:31718\n  insecure: true\n"+
			"process_manager:\n  name: simple\n",
	), 0o600))

	cfg, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, path, cfg.FilePath())

	t.Chdir(dir)

	cfg, err = Load("gameap-daemon.yaml")
	require.NoError(t, err)
	require.True(t, filepath.IsAbs(cfg.FilePath()), cfg.FilePath())

	loaded, err := os.Stat(cfg.FilePath())
	require.NoError(t, err)
	written, err := os.Stat(path)
	require.NoError(t, err)
	assert.True(t, os.SameFile(written, loaded))
}

func TestFilePath_NotLoadedFromAFile(t *testing.T) {
	assert.Empty(t, NewConfig().FilePath())
}

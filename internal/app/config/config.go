package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
)

type Scripts struct {
	Install     string
	Reinstall   string
	Update      string
	Start       string
	Pause       string
	Unpause     string
	Stop        string
	Kill        string
	Restart     string
	Status      string
	GetConsole  string
	SendCommand string
	Delete      string
}

type SteamConfig struct {
	Login    string `yaml:"login"`
	Password string `yaml:"password"`

	// Group is the shared OS group applied (with setgid) to the steamcmd
	// directory so that game servers running under their own su_user can let
	// steamcmd self-update. Empty falls back to the su_user primary group.
	Group string `yaml:"group"`
}

type GRPCConfig struct {
	Insecure              bool          `yaml:"insecure"`
	Address               string        `yaml:"address"`
	HeartbeatInterval     time.Duration `yaml:"heartbeat_interval"`
	ConnectTimeout        time.Duration `yaml:"connect_timeout"`
	InitialReconnectDelay time.Duration `yaml:"initial_reconnect_delay"`
	MaxReconnectDelay     time.Duration `yaml:"max_reconnect_delay"`
}

type MetricsConfig struct {
	Enabled            *bool         `yaml:"enabled"`
	CollectionInterval time.Duration `yaml:"collection_interval"`
	RetentionDuration  time.Duration `yaml:"retention_duration"`
}

// IsEnabled reports whether metrics collection should run. Defaults to true
// when the field is absent from the yaml config.
func (m MetricsConfig) IsEnabled() bool {
	if m.Enabled == nil {
		return true
	}
	return *m.Enabled
}

const (
	MetricsDefaultCollectionInterval = 5 * time.Second
	MetricsDefaultRetentionDuration  = 10 * time.Minute
	MetricsMinRetentionDuration      = 10 * time.Minute
	MetricsMaxRetentionDuration      = 60 * time.Minute
	MetricsMinCollectionInterval     = 1 * time.Second
)

//nolint:govet
type Config struct {
	NodeID uint `yaml:"ds_id"`

	// APIHost is deprecated: it is kept only as a fallback source for the
	// gRPC address (see GRPCAddress) and the insecure transport detection.
	APIHost string `yaml:"api_host"`
	APIKey  string `yaml:"api_key"`

	CACertificateFile    string `yaml:"ca_certificate_file"`
	CACertificate        string `yaml:"ca_certificate"`
	CertificateChainFile string `yaml:"certificate_chain_file"`
	CertificateChain     string `yaml:"certificate_chain"`
	PrivateKeyFile       string `yaml:"private_key_file"`
	PrivateKey           string `yaml:"private_key"`
	PrivateKeyPassword   string `yaml:"private_key_password"`

	IFList     []string `yaml:"if_list"`
	DrivesList []string `yaml:"drives_list"`

	// Log config
	LogLevel  string `yaml:"log_level"`
	OutputLog string `yaml:"output_log"`
	ErrorLog  string `yaml:"error_log"`

	// Dedicated server config
	Path7zip    string `yaml:"path_7zip"`
	PathStarter string `yaml:"path_starter"`

	WorkPath     string `yaml:"work_path"`
	ToolsPath    string `yaml:"tools_path"`
	SteamCMDPath string `yaml:"steamcmd_path"`

	// StatePath is the directory the daemon keeps the files it writes for
	// itself in, the ones nobody but root may change. See StateDir.
	StatePath string `yaml:"state_path"`

	SteamConfig SteamConfig `yaml:"steam_config"`

	RemoteRepositoryReplacements RepositoryReplacements `yaml:"remote_repository_replacements"`

	Scripts Scripts

	TaskManager struct {
		RunTaskPeriod time.Duration `yaml:"run_task_period"`
		TaskTimeout   time.Duration `yaml:"task_timeout"`
		WorkersCount  int           `yaml:"workers_count"`
	} `yaml:"task_manager"`

	ProcessManager struct {
		Name   string            `yaml:"name"`
		Config map[string]string `yaml:"config"`
	} `yaml:"process_manager"`

	GRPC GRPCConfig `yaml:"grpc"`

	Metrics MetricsConfig `yaml:"metrics"`

	Users map[string]string `yaml:"users"`

	// Windows specific settings

	// If true, the daemon will run servers under the "NT AUTHORITY\NetworkService" user.
	// This user has limited permissions and is suitable for running game servers securely.
	// If false, servers will run under the user specified in the "users" section of the config.
	UseNetworkServiceUser bool `yaml:"use_network_service_user"`

	// configuredToolsPath is tools_path as configured, once
	// RelocateUnsafeToolsPath has replaced it. See ConfiguredToolsPath.
	configuredToolsPath string

	// toolsPathDefault tells that the configuration does not set tools_path,
	// and that ToolsPath holds the default Init gave it. See
	// ConfiguredToolsPath.
	toolsPathDefault bool

	// filePath is the file the configuration was loaded from. See FilePath.
	filePath string
}

func NewConfig() *Config {
	return &Config{
		LogLevel: "info",
	}
}

func (cfg *Config) Init() error {
	if cfg.ToolsPath == "" {
		cfg.ToolsPath = filepath.Join(cfg.WorkPath, toolsDirName)
		cfg.toolsPathDefault = true
	}

	if cfg.StatePath == "" {
		cfg.StatePath = defaultStatePath(runtime.GOOS, os.Getenv)
	}

	cfg.StatePath = filepath.Clean(cfg.StatePath)

	if cfg.TaskManager.RunTaskPeriod == 0 {
		cfg.TaskManager.RunTaskPeriod = 10 * time.Millisecond
	}

	if cfg.TaskManager.TaskTimeout == 0 {
		cfg.TaskManager.TaskTimeout = 2 * time.Hour
	}

	if cfg.ProcessManager.Name == "" {
		cfg.ProcessManager.Name = detectDefaultProcessManager()

		log.Infof(
			"process manager not specified, detected and set to '%s'",
			cfg.ProcessManager.Name,
		)
	}

	if scope, ok := cfg.ProcessManager.Config["scope"]; ok {
		cfg.ProcessManager.Config["scope"] = strings.ToLower(strings.TrimSpace(scope))
	}

	// GRPC defaults
	if cfg.GRPC.HeartbeatInterval == 0 {
		cfg.GRPC.HeartbeatInterval = 30 * time.Second
	}

	if cfg.GRPC.ConnectTimeout == 0 {
		cfg.GRPC.ConnectTimeout = 30 * time.Second
	}

	if cfg.GRPC.InitialReconnectDelay == 0 {
		cfg.GRPC.InitialReconnectDelay = 1 * time.Second
	}

	if cfg.GRPC.MaxReconnectDelay == 0 {
		cfg.GRPC.MaxReconnectDelay = 60 * time.Second
	}

	cfg.initMetricsDefaults()

	return cfg.validate()
}

func (cfg *Config) initMetricsDefaults() {
	if cfg.Metrics.CollectionInterval <= 0 {
		cfg.Metrics.CollectionInterval = MetricsDefaultCollectionInterval
	} else if cfg.Metrics.CollectionInterval < MetricsMinCollectionInterval {
		cfg.Metrics.CollectionInterval = MetricsMinCollectionInterval
	}

	if cfg.Metrics.RetentionDuration <= 0 {
		cfg.Metrics.RetentionDuration = MetricsDefaultRetentionDuration
	}
	if cfg.Metrics.RetentionDuration < MetricsMinRetentionDuration {
		cfg.Metrics.RetentionDuration = MetricsMinRetentionDuration
	}
	if cfg.Metrics.RetentionDuration > MetricsMaxRetentionDuration {
		cfg.Metrics.RetentionDuration = MetricsMaxRetentionDuration
	}
}

func (cfg *Config) validate() error {
	if cfg.NodeID == 0 {
		return ErrEmptyNodeID
	}

	if err := cfg.validateProcessManager(); err != nil {
		return err
	}

	if err := cfg.RemoteRepositoryReplacements.validate(); err != nil {
		return err
	}

	// A relative state_path would be relative to wherever the daemon happens
	// to be started.
	if cfg.StatePath != "" && !filepath.IsAbs(cfg.StatePath) {
		return errors.WithMessagef(ErrStatePathNotAbsolute, "state_path %q", cfg.StatePath)
	}

	if cfg.APIKey == "" {
		return ErrEmptyAPIKey
	}

	if cfg.GRPC.Address == "" && cfg.APIHost == "" {
		return ErrNoGRPCAddress
	}

	if !cfg.IsInsecure() {
		if cfg.CACertificate == "" {
			if cfg.CACertificateFile == "" {
				return ErrNoCACertificate
			}
			if _, err := os.Stat(cfg.CACertificateFile); err != nil {
				return NewInvalidFileError("invalid CA certificate file (ca_certificate_file)", err)
			}
		}

		if cfg.CertificateChain == "" {
			if cfg.CertificateChainFile == "" {
				return ErrNoCertificateChain
			}
			if _, err := os.Stat(cfg.CertificateChainFile); err != nil {
				return NewInvalidFileError("invalid certificate chain file (certificate_chain_file)", err)
			}
		}

		if cfg.PrivateKey == "" {
			if cfg.PrivateKeyFile == "" {
				return ErrNoPrivateKey
			}
			if _, err := os.Stat(cfg.PrivateKeyFile); err != nil {
				return NewInvalidFileError("invalid private key file (private_key_file)", err)
			}
		}
	}

	return nil
}

func (cfg *Config) validateProcessManager() error {
	scope, hasScope := cfg.ProcessManager.Config["scope"]
	if !hasScope || scope == "" {
		return nil
	}

	if cfg.ProcessManager.Name != "systemd" {
		return ErrScopeOnlyForSystemD
	}

	if scope != "system" && scope != "user" {
		return ErrInvalidSystemDScope
	}

	return nil
}

func (cfg *Config) CACertificatePEM() ([]byte, error) {
	if cfg.CACertificate != "" {
		return []byte(cfg.CACertificate), nil
	}
	return os.ReadFile(cfg.CACertificateFile)
}

func (cfg *Config) CertificateChainPEM() ([]byte, error) {
	if cfg.CertificateChain != "" {
		return []byte(cfg.CertificateChain), nil
	}
	return os.ReadFile(cfg.CertificateChainFile)
}

func (cfg *Config) PrivateKeyPEM() ([]byte, error) {
	if cfg.PrivateKey != "" {
		return []byte(cfg.PrivateKey), nil
	}
	return os.ReadFile(cfg.PrivateKeyFile)
}

func (cfg *Config) WorkDir() string {
	return cfg.WorkPath
}

// FilePath returns the absolute path of the file the configuration was loaded
// from, or "" for a configuration that was not loaded from a file.
func (cfg *Config) FilePath() string {
	return cfg.filePath
}

// IsInsecure reports whether the panel connection runs without TLS, either
// because it is configured explicitly or because the deprecated api_host
// carries an http:// scheme. Certificates are not validated in that case.
func (cfg *Config) IsInsecure() bool {
	return cfg.GRPC.Insecure || strings.HasPrefix(cfg.APIHost, "http://")
}

func (cfg *Config) GRPCAddress() string {
	if cfg.GRPC.Address != "" {
		return cfg.GRPC.Address
	}

	host := cfg.APIHost
	// Remove scheme (https://, http://)
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimPrefix(host, "http://")
	// Remove path if present
	if idx := strings.Index(host, "/"); idx != -1 {
		host = host[:idx]
	}

	// Replace port with default gRPC port if present
	if colonIdx := strings.LastIndex(host, ":"); colonIdx != -1 {
		host = host[:colonIdx]
	}
	return host + ":31718"
}

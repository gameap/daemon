package config

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInit_ToolsPathNotSet_InitializedDefaultToolsPath(t *testing.T) {
	cfg := givenValidConfig(t)

	err := cfg.Init()

	assert.Nil(t, err)
	assert.Equal(t, "/tmp/config_test/tools", cfg.ToolsPath)
	assert.Equal(t, "/tmp/config_test/tools", cfg.ToolsDir())
	assert.Empty(t, cfg.ConfiguredToolsPath(), "the default is not configured")
}

func TestInit_ToolsPathSet(t *testing.T) {
	for _, toolsPath := range []string{"/opt/gameap-tools", "/tmp/config_test/tools"} {
		cfg := givenValidConfig(t)
		cfg.ToolsPath = toolsPath

		require.NoError(t, cfg.Init())

		assert.Equal(t, toolsPath, cfg.ToolsPath)
		assert.Equal(t, toolsPath, cfg.ConfiguredToolsPath())
	}
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name            string
		configSetupFunc func(cfg *Config)
		expectedError   error
	}{
		{
			"empty NodeID",
			func(cfg *Config) {
				cfg.NodeID = 0
			},
			ErrEmptyNodeID,
		},
		{
			"no gRPC address sources",
			func(cfg *Config) {
				cfg.APIHost = ""
				cfg.GRPC.Address = ""
			},
			ErrNoGRPCAddress,
		},
		{
			"empty APIKey",
			func(cfg *Config) {
				cfg.APIKey = ""
			},
			ErrEmptyAPIKey,
		},
		{
			"no CA certificate source",
			func(cfg *Config) {
				cfg.CACertificateFile = ""
				cfg.CACertificate = ""
			},
			ErrNoCACertificate,
		},
		{
			"no certificate chain source",
			func(cfg *Config) {
				cfg.CertificateChainFile = ""
				cfg.CertificateChain = ""
			},
			ErrNoCertificateChain,
		},
		{
			"no private key source",
			func(cfg *Config) {
				cfg.PrivateKeyFile = ""
				cfg.PrivateKey = ""
			},
			ErrNoPrivateKey,
		},
		{
			"invalid systemd scope",
			func(cfg *Config) {
				cfg.ProcessManager.Name = "systemd"
				cfg.ProcessManager.Config = map[string]string{"scope": "bogus"}
			},
			ErrInvalidSystemDScope,
		},
		{
			"scope set for non-systemd backend",
			func(cfg *Config) {
				cfg.ProcessManager.Name = "tmux"
				cfg.ProcessManager.Config = map[string]string{"scope": "user"}
			},
			ErrScopeOnlyForSystemD,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := givenValidConfig(t)
			test.configSetupFunc(cfg)

			err := cfg.Init()

			assert.ErrorIs(t, err, test.expectedError)
		})
	}
}

func TestValidate_SystemDScope_AcceptsValidValues(t *testing.T) {
	for _, scope := range []string{"system", "user", "SYSTEM", "  user  "} {
		t.Run("scope="+scope, func(t *testing.T) {
			cfg := givenValidConfig(t)
			cfg.ProcessManager.Name = "systemd"
			cfg.ProcessManager.Config = map[string]string{"scope": scope}

			err := cfg.Init()

			assert.NoError(t, err)
		})
	}
}

func TestValidate_GRPCAddressWithoutAPIHost(t *testing.T) {
	cfg := givenValidConfig(t)
	cfg.APIHost = ""
	cfg.GRPC.Address = "panel.example.com:31718"

	err := cfg.Init()

	assert.NoError(t, err)
}

func TestValidate_InsecureWithoutCerts(t *testing.T) {
	cfg := NewConfig()
	cfg.NodeID = 1
	cfg.APIHost = "http://localhost:8025"
	cfg.APIKey = "api-key"
	cfg.WorkPath = "/tmp/config_test"

	err := cfg.Init()

	assert.Nil(t, err)
}

func TestValidate_InlineCerts(t *testing.T) {
	cfg := NewConfig()
	cfg.NodeID = 1
	cfg.APIHost = "https://localhost"
	cfg.APIKey = "api-key"
	cfg.WorkPath = "/tmp/config_test"
	cfg.CACertificate = "-----BEGIN CERTIFICATE-----\ntest\n-----END CERTIFICATE-----"
	cfg.CertificateChain = "-----BEGIN CERTIFICATE-----\ntest\n-----END CERTIFICATE-----"
	cfg.PrivateKey = "-----BEGIN PRIVATE KEY-----\ntest\n-----END PRIVATE KEY-----"

	err := cfg.Init()

	assert.Nil(t, err)
}

func TestCACertificatePEM_Inline(t *testing.T) {
	cfg := &Config{CACertificate: "inline-ca-pem"}

	pem, err := cfg.CACertificatePEM()

	require.NoError(t, err)
	assert.Equal(t, []byte("inline-ca-pem"), pem)
}

func TestCACertificatePEM_File(t *testing.T) {
	cfg := &Config{CACertificateFile: "../../../config/certs/rootca.crt"}

	pem, err := cfg.CACertificatePEM()

	require.NoError(t, err)
	expected, _ := os.ReadFile("../../../config/certs/rootca.crt")
	assert.Equal(t, expected, pem)
}

func TestCACertificatePEM_InlineTakesPrecedence(t *testing.T) {
	cfg := &Config{
		CACertificate:     "inline-value",
		CACertificateFile: "../../../config/certs/rootca.crt",
	}

	pem, err := cfg.CACertificatePEM()

	require.NoError(t, err)
	assert.Equal(t, []byte("inline-value"), pem)
}

func TestCertificateChainPEM_Inline(t *testing.T) {
	cfg := &Config{CertificateChain: "inline-cert-pem"}

	pem, err := cfg.CertificateChainPEM()

	require.NoError(t, err)
	assert.Equal(t, []byte("inline-cert-pem"), pem)
}

func TestPrivateKeyPEM_Inline(t *testing.T) {
	cfg := &Config{PrivateKey: "inline-key-pem"}

	pem, err := cfg.PrivateKeyPEM()

	require.NoError(t, err)
	assert.Equal(t, []byte("inline-key-pem"), pem)
}

func TestGRPCAddress(t *testing.T) {
	tests := []struct {
		name     string
		apiHost  string
		address  string
		expected string
	}{
		{"explicit address wins", "https://panel.example.com", "panel.example.com:31719", "panel.example.com:31719"},
		{"derived from api_host", "https://panel.example.com", "", "panel.example.com:31718"},
		{"derived with path", "https://panel.example.com/some/path", "", "panel.example.com:31718"},
		{"derived with scheme and port", "http://panel.example.com:8080", "", "panel.example.com:31718"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{APIHost: tt.apiHost}
			cfg.GRPC.Address = tt.address

			assert.Equal(t, tt.expected, cfg.GRPCAddress())
		})
	}
}

func TestIsInsecure(t *testing.T) {
	tests := []struct {
		name         string
		apiHost      string
		grpcInsecure bool
		expected     bool
	}{
		{"http api_host", "http://localhost:8025", false, true},
		{"http api_host without port", "http://example.com", false, true},
		{"https api_host", "https://example.com", false, false},
		{"https api_host with port", "https://localhost:8025", false, false},
		{"api_host without scheme", "example.com", false, false},
		{"empty config", "", false, false},
		{"grpc insecure flag", "", true, true},
		{"grpc insecure flag with https api_host", "https://example.com", true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{APIHost: tt.apiHost}
			cfg.GRPC.Insecure = tt.grpcInsecure

			assert.Equal(t, tt.expected, cfg.IsInsecure())
		})
	}
}

func TestValidate_InsecureGRPCDoesNotRequireCertificates(t *testing.T) {
	cfg := NewConfig()
	cfg.NodeID = 1
	cfg.APIKey = "api-key"
	cfg.GRPC.Address = "panel.example.com:31718"
	cfg.GRPC.Insecure = true

	assert.NoError(t, cfg.validate())
}

func givenValidConfig(t *testing.T) *Config {
	t.Helper()

	cfg := NewConfig()
	cfg.NodeID = 1
	cfg.APIHost = "https://localhost"
	cfg.APIKey = "api-key"
	cfg.WorkPath = "/tmp/config_test"
	cfg.CACertificateFile = "../../../config/certs/rootca.crt"
	cfg.CertificateChainFile = "../../../config/certs/server.crt"
	cfg.PrivateKeyFile = "../../../config/certs/server.key"

	return cfg
}

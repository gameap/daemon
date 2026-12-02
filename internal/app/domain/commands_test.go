package domain

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeWorkDirReader struct {
	workDir  string
	toolsDir string
}

func (f fakeWorkDirReader) WorkDir() string {
	return f.workDir
}

func (f fakeWorkDirReader) ToolsDir() string {
	return f.toolsDir
}

// The tools directory can be moved out of the work directory, see
// config.RelocateUnsafeToolsPath, and the placeholder has to follow it.
func TestReplaceShortCodes_NodePaths(t *testing.T) {
	cfg := fakeWorkDirReader{workDir: "/srv/gameap", toolsDir: "/var/lib/gameap-daemon/tools"}
	server := newTestServerForVars(nil, nil, nil)

	result, err := ReplaceShortCodes("{node_tools_path}/amxxpc {node_work_path}/servers", cfg, server)

	require.NoError(t, err)
	assert.Equal(t, "/var/lib/gameap-daemon/tools/amxxpc /srv/gameap/servers", result)
}

func TestReplaceShortCodes_ReplacesBuiltinPlaceholders(t *testing.T) {
	cfg := fakeWorkDirReader{workDir: "/work-path"}
	server := newTestServerForVars(nil, nil, nil)

	template := "ip={ip} port={port} query_port={query_port} rcon_port={rcon_port} " +
		"rcon_password={rcon_password} dir={dir} uuid={uuid} id={id}"

	result, err := ReplaceShortCodes(template, cfg, server)

	require.NoError(t, err)
	assert.Equal(t,
		"ip=127.0.0.1 port=27015 query_port=27016 rcon_port=27017 "+
			"rcon_password=rconpass dir=/work-path/server-dir uuid=test-uuid id=1",
		result,
	)
}

func TestReplaceShortCodes_ResolvesHostnameFromGameModDefault(t *testing.T) {
	cfg := fakeWorkDirReader{workDir: "/work-path"}
	server := newTestServerForVars(
		[]GameModVarTemplate{
			{Key: "hostname", DefaultValue: "Default Hostname"},
		},
		nil,
		nil,
	)

	result, err := ReplaceShortCodes("+set hostname '{hostname}'", cfg, server)

	require.NoError(t, err)
	assert.Equal(t, "+set hostname 'Default Hostname'", result)
}

func TestReplaceShortCodes_ResolvesHostnameFromServerVars(t *testing.T) {
	cfg := fakeWorkDirReader{workDir: "/work-path"}
	server := newTestServerForVars(
		[]GameModVarTemplate{
			{Key: "hostname", DefaultValue: "Default Hostname"},
		},
		map[string]string{"hostname": "Vars Hostname"},
		nil,
	)

	result, err := ReplaceShortCodes("+set hostname '{hostname}'", cfg, server)

	require.NoError(t, err)
	assert.Equal(t, "+set hostname 'Vars Hostname'", result)
}

func TestReplaceShortCodes_ResolvesHostnameFromServerSettings(t *testing.T) {
	cfg := fakeWorkDirReader{workDir: "/work-path"}
	server := newTestServerForVars(
		[]GameModVarTemplate{
			{Key: "hostname", DefaultValue: "Default Hostname"},
		},
		map[string]string{"hostname": "Vars Hostname"},
		Settings{"hostname": "Settings Hostname"},
	)

	result, err := ReplaceShortCodes("+set hostname '{hostname}'", cfg, server)

	require.NoError(t, err)
	assert.Equal(t, "+set hostname 'Settings Hostname'", result)
}

func TestReplaceShortCodes_CaseInsensitivePlaceholder(t *testing.T) {
	cfg := fakeWorkDirReader{workDir: "/work-path"}
	server := newTestServerForVars(
		[]GameModVarTemplate{
			{Key: "hostname", DefaultValue: "Default Hostname"},
		},
		nil,
		Settings{"hostname": "Settings Hostname"},
	)

	result, err := ReplaceShortCodes("+set hostname '{HOSTNAME}'", cfg, server)

	require.NoError(t, err)
	assert.Equal(t, "+set hostname 'Settings Hostname'", result)
}

func TestMakeFullCommand_InjectsServerCommand(t *testing.T) {
	cfg := fakeWorkDirReader{workDir: "/work-path"}
	server := newTestServerForVars(
		[]GameModVarTemplate{
			{Key: "hostname", DefaultValue: "Default Hostname"},
		},
		nil,
		Settings{"hostname": "Settings Hostname"},
	)

	result, err := MakeFullCommand(
		cfg,
		server,
		"./wrapper --ip {ip} -- {command}",
		"./run.sh +set hostname '{hostname}'",
	)

	require.NoError(t, err)
	assert.Equal(t,
		[]string{"./wrapper", "--ip", "127.0.0.1", "--", "./run.sh", "+set", "hostname", "Settings Hostname"},
		result,
	)
}

// The scripts built with MakeFullCommand run as root on a daemon that runs as
// root. A value used to be substituted into the template before the template
// was split into arguments, so a server variable with a space or a quote in it
// added arguments of its own to a command root runs.
func TestMakeFullCommand_ValuesStayWithinTheirArgument(t *testing.T) {
	cfg := fakeWorkDirReader{workDir: "/work-path"}
	server := newTestServerForVars(nil, map[string]string{
		"hostname": `My "Best" Server`,
		"motd":     `it's ok; rm -rf / --no-preserve-root`,
		"map":      `de_dust2' --evil 'x`,
		"empty":    "",
	}, nil)

	result, err := MakeFullCommand(
		cfg,
		server,
		`/opt/install.sh --name {hostname} --motd "{motd}" --map '{map}' --empty {empty} {command}`,
		"",
	)

	require.NoError(t, err)
	assert.Equal(t, []string{
		"/opt/install.sh",
		"--name", `My "Best" Server`,
		"--motd", `it's ok; rm -rf / --no-preserve-root`,
		"--map", `de_dust2' --evil 'x`,
		"--empty", "",
	}, result)
}

func TestReplaceShortCodes_WorkDirDefaultsToServerDir(t *testing.T) {
	cfg := fakeWorkDirReader{workDir: "/work-path"}
	server := newTestServerForVars(nil, nil, nil)

	result, err := ReplaceShortCodes("dir={dir} work_dir={work_dir}", cfg, server)

	require.NoError(t, err)
	assert.Equal(t,
		"dir="+filepath.Join("/work-path", "server-dir")+" work_dir="+filepath.Join("/work-path", "server-dir"),
		result,
	)
}

func TestReplaceShortCodes_WorkDirPlaceholderIsAbsoluteEvenWhenSetAsServerVar(t *testing.T) {
	cfg := fakeWorkDirReader{workDir: "/work-path"}
	server := newTestServerForVars(nil, map[string]string{"work_dir": "bin/x"}, nil)

	result, err := ReplaceShortCodes("dir={dir} work_dir={work_dir}", cfg, server)

	require.NoError(t, err)
	assert.Equal(t,
		"dir="+filepath.Join("/work-path", "server-dir")+" work_dir="+filepath.Join("/work-path", "server-dir", "bin", "x"),
		result,
	)
}

func TestReplaceShortCodes_InvalidWorkDirReturnsError(t *testing.T) {
	cfg := fakeWorkDirReader{workDir: "/work-path"}
	server := newTestServerForVars(nil, map[string]string{"work_dir": "../other"}, nil)

	_, err := ReplaceShortCodes("{work_dir}", cfg, server)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to resolve server process work directory")
	assert.Contains(t, err.Error(), `invalid work_dir "../other" from server vars`)
	assert.Contains(t, err.Error(), "path is outside work directory")
}

func TestMakeFullCommand_InvalidWorkDirReturnsError(t *testing.T) {
	cfg := fakeWorkDirReader{workDir: "/work-path"}
	server := newTestServerForVars(nil, map[string]string{"work_dir": "/abs"}, nil)

	_, err := MakeFullCommand(cfg, server, "{command}", "./run.sh")

	require.Error(t, err)
	assert.Contains(t, err.Error(), `invalid work_dir "/abs" from server vars`)
	assert.Contains(t, err.Error(), "must be a path relative to the server directory")
}

func TestReplaceShortCodes_GamePlaceholder(t *testing.T) {
	cfg := fakeWorkDirReader{workDir: "/work-path"}

	tests := []struct {
		name        string
		game        Game
		gameModVars []GameModVarTemplate
		settings    Settings
		expected    string
	}{
		{
			name:        "mod_variable_wins_over_start_code",
			game:        Game{StartCode: "q2"},
			gameModVars: []GameModVarTemplate{{Key: "game", DefaultValue: "baseq2"}},
			expected:    "+set game baseq2",
		},
		{
			name:        "server_setting_overrides_the_variable_default",
			game:        Game{StartCode: "q2"},
			gameModVars: []GameModVarTemplate{{Key: "game", DefaultValue: "baseq2"}},
			settings:    Settings{"game": "ctf"},
			expected:    "+set game ctf",
		},
		{
			name:     "start_code_is_the_fallback",
			game:     Game{StartCode: "cstrike"},
			expected: "+set game cstrike",
		},
		{
			// The panel sends no start code over gRPC, so a mod without a game
			// variable renders an empty value.
			name:     "empty_without_start_code_and_variable",
			game:     Game{},
			expected: "+set game ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newTestServerForVarsWithGame(tt.game, tt.gameModVars, nil, tt.settings)

			result, err := ReplaceShortCodes("+set game {game}", cfg, server)

			require.NoError(t, err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

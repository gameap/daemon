//go:build linux || darwin || windows

package processmanager

import (
	"bytes"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	readmeJSONBlock      = regexp.MustCompile("(?s)```json\n(.*?)```")
	packageInstallations = regexp.MustCompile(`\b(apk add|apt-get install|apt install|yum install|dnf install)\b`)
)

// An installation script of the README that installs packages asks for root:
// as the game server user, which the installation container runs as unless
// told otherwise, the package manager fails.
func TestReadmeExamples_ScriptsThatInstallPackagesAskForRoot(t *testing.T) {
	t.Parallel()

	readme, err := os.ReadFile("README.md")
	require.NoError(t, err)

	lf := bytes.ReplaceAll(readme, []byte("\r\n"), []byte("\n"))

	// A checkout with core.autocrlf ends the lines of the README with CRLF.
	for name, readme := range map[string][]byte{
		"lf_line_endings":   lf,
		"crlf_line_endings": bytes.ReplaceAll(lf, []byte("\n"), []byte("\r\n")),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			examples := 0

			for _, vars := range readmeInstallationExamples(t, readme) {
				if !packageInstallations.MatchString(vars[keyDockerInstallationScript]) {
					continue
				}

				examples++

				configured := containerConfigValue{
					value:  vars[keyDockerInstallationUser],
					key:    keyDockerInstallationUser,
					source: containerConfigFromServerVars,
				}
				assert.True(t, resolveInstallUser(configured, "1002", "1002").root, vars)
			}

			assert.Positive(t, examples, "the README shows a script that installs packages")
		})
	}
}

func readmeInstallationExamples(t *testing.T, readme []byte) []map[string]string {
	t.Helper()

	readme = bytes.ReplaceAll(readme, []byte("\r\n"), []byte("\n"))

	var examples []map[string]string

	for _, block := range readmeJSONBlock.FindAllStringSubmatch(string(readme), -1) {
		if !strings.Contains(block[1], keyDockerInstallationScript) {
			continue
		}

		var vars map[string]string
		require.NoError(t, json.Unmarshal([]byte(block[1]), &vars), block[1])

		examples = append(examples, vars)
	}

	return examples
}

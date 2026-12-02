package gameservercommands

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/gameap/daemon/internal/app/config"
	"github.com/gameap/daemon/internal/app/osowner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A walk names the first entries it left as they were and counts all of them:
// the output tells the ones named and how many more there were.
func TestInstallator_TellsTheEntriesLeftAloneAndCountsTheRest(t *testing.T) {
	var out bytes.Buffer

	in := newInstallator(&config.Config{WorkPath: t.TempDir()}, nil, &out)

	report := osowner.Report{Count: 1000}
	for i := range osowner.MaxReported {
		report.Skipped = append(report.Skipped, osowner.Skipped{Name: fmt.Sprintf("f%02d", i), Reason: "it is a device node"})
	}

	in.reportLeftAlone(context.Background(), "server directory", "given to gameap", "left as they were, or removed", report)

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, maxReportedLeftAlone+1)
	assert.Equal(t, `Warning: "f00" in the server directory was not given to gameap: it is a device node`, lines[0])
	assert.Equal(t, "... and 980 more entries were left as they were, or removed", lines[maxReportedLeftAlone])
}

package main

import (
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/internal/platform/config"
	"github.com/pyvvo/funcd/internal/testkit/funcdenv"
)

// TestUsagePageConfigParses holds every funcdconfig.yaml example of the guide's pages on running a server to what funcd
// accepts, so a page cannot drift from the config struct.
func TestUsagePageConfigParses(t *testing.T) {
	funcdenv.Clear(t)
	for _, page := range []string{"running-funcd/index.md", "disaster-recovery/platform-backup.md", "disaster-recovery/platform-restore.md"} {
		data, err := os.ReadFile("../../docs/guide/develop/" + page)
		require.NoError(t, err)
		blocks := regexp.MustCompile("(?s)```yaml\n(.*?)\n *```").FindAllSubmatch(data, -1)
		require.NotEmpty(t, blocks, "%s shows no configuration example", page)
		for _, block := range blocks {
			_, err := config.Parse(page, block[1], config.Flags{})
			require.NoError(t, err, "%s: %s", page, block[1])
		}
	}
}

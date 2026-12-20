package embedimg

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The duckdb runtime image installs its extensions with the duckdb wheel, which writes them under the wheel's version,
// and checks each against duckdb.sha256; scripts/fetch-lake-engine.sh takes the Lake engine's CLI from the same file.
// All three name one DuckDB release (ADR-0263), or the image no longer builds: #1616 bumped only the wheel.
func TestDuckDBImagePinsOneRelease(t *testing.T) {
	read := func(path ...string) string {
		b, err := os.ReadFile(filepath.Join(append([]string{"..", "..", ".."}, path...)...))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	m := regexp.MustCompile(`(?m)^duckdb==(\S+)`).FindStringSubmatch(read("images", "runtime", "duckdb", "requirements.txt"))
	if m == nil {
		t.Fatal("images/runtime/duckdb/requirements.txt pins no duckdb")
	}
	release := m[1]
	for _, line := range strings.Split(strings.TrimSpace(read("images", "runtime", "duckdb", "duckdb.sha256")), "\n") {
		if fields := strings.Fields(line); len(fields) != 2 || !strings.HasPrefix(fields[1], "v"+release+"/") {
			t.Errorf("duckdb.sha256 pins %q, not a file of the wheel's DuckDB %s", line, release)
		}
	}
	if !strings.Contains(read("scripts", "fetch-lake-engine.sh"), `ver="${3:-`+release+`}"`) {
		t.Errorf("scripts/fetch-lake-engine.sh does not default to the wheel's DuckDB %s", release)
	}
}

package testutil

import (
	"os"
	"testing"
)

// RunInTempDir runs the tests with their own temporary folder and removes it
// afterwards: many tests build an engine they never close, and each leaves
// its scratch folder.
func RunInTempDir(m *testing.M) int {
	dir, err := os.MkdirTemp("", "goh-test-")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		os.Setenv(name, dir)
	}
	return m.Run()
}

//go:build !windows

package testsupport

import (
	"os"
	"testing"
)

func AssertPrivateMode(t *testing.T, path string, info os.FileInfo, mode os.FileMode) {
	t.Helper()
	if got := info.Mode().Perm(); got != mode {
		t.Fatalf("%s mode=%04o, want %04o", path, got, mode)
	}
}

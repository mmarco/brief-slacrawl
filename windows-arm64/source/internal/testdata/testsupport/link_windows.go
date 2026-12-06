//go:build windows

package testsupport

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// Keep real symlinks where this account can create them. Directory junctions
// exercise the same escaping/contained reparse paths without elevated setup.
// A file-only symlink fixture remains explicitly unavailable without privilege.
func Symlink(t *testing.T, target, link string) error {
	t.Helper()
	err := os.Symlink(target, link)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.Errno(1314)) {
		return err
	}
	resolved := target
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(filepath.Dir(link), target)
	}
	info, statErr := os.Stat(resolved)
	if statErr != nil || !info.IsDir() {
		t.Skipf("file-symlink fixture needs Windows symlink privilege: %v", err)
		return err
	}
	output, err := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"), "/d", "/c", "mklink", "/J", link, resolved).CombinedOutput()
	if err != nil {
		return fmt.Errorf("native junction: %w: %s", err, output)
	}
	return nil
}

//go:build !windows

package testsupport

import (
	"os"
	"testing"
)

func Symlink(t *testing.T, target, link string) error { t.Helper(); return os.Symlink(target, link) }

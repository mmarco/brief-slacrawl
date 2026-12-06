//go:build !windows

package fsutil

import "os"

// Existing callers already supplied the original POSIX creation modes.
func SetPrivateMode(_ string, _ os.FileMode) error       { return nil }
func SetPrivateFileMode(_ *os.File, _ os.FileMode) error { return nil }

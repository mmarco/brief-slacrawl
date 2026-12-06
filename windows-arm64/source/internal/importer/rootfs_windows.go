//go:build windows

package importer

import (
	"golang.org/x/sys/windows"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type containedRootFS struct{ root *os.Root }

func exportRootFS(root *os.Root) fs.FS { return containedRootFS{root} }

func canonicalHandlePath(handle windows.Handle) (string, error) {
	buffer := make([]uint16, 32768)
	n, err := windows.GetFinalPathNameByHandle(handle, &buffer[0], uint32(len(buffer)), 0)
	if err != nil {
		return "", err
	}
	if n == 0 || n >= uint32(len(buffer)) {
		return "", fs.ErrInvalid
	}
	name := windows.UTF16ToString(buffer[:n])
	if strings.HasPrefix(name, "\\\\?\\UNC\\") {
		return "\\\\" + name[8:], nil
	}
	return strings.TrimPrefix(name, "\\\\?\\"), nil
}

// Junctions contain absolute targets. Compare canonical handle names, then open
// the relative result through the pinned Root. The final open still rejects a
// replacement that escapes it; no source bytes are read through the probe.
func (r containedRootFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) || strings.Contains(name, ":") || strings.Contains(name, "\\") {
		return nil, fs.ErrInvalid
	}
	held, err := r.root.Open(".")
	if err != nil {
		return nil, err
	}
	base, err := canonicalHandlePath(windows.Handle(held.Fd()))
	_ = held.Close()
	if err != nil {
		return nil, err
	}
	probe, err := windows.UTF16PtrFromString(filepath.Join(base, filepath.FromSlash(name)))
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(probe, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, err
	}
	resolved, err := canonicalHandlePath(handle)
	_ = windows.CloseHandle(handle)
	if err != nil {
		return nil, err
	}
	relative, err := filepath.Rel(base, resolved)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return nil, fs.ErrPermission
	}
	return r.root.Open(relative)
}

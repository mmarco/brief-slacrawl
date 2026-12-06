//go:build windows

package importer

import (
	"io/fs"
	"runtime"
	"syscall"
	"unsafe"
)

var fileInformation = syscall.NewLazyDLL("kernel32.dll").NewProc("GetFileInformationByHandleEx")

func openedPhysicalIdentity(file fs.File, _ fs.FileInfo) (fileIdentity, bool) {
	opened, ok := file.(interface{ Fd() uintptr })
	if !ok {
		return fileIdentity{}, false
	}
	var identity struct {
		Volume uint64
		ID     [16]byte
	}
	result, _, _ := fileInformation.Call(opened.Fd(), 18, uintptr(unsafe.Pointer(&identity)), unsafe.Sizeof(identity))
	runtime.KeepAlive(file)
	if result == 0 {
		return fileIdentity{}, false
	}
	return fileIdentity{device: identity.Volume, fileID: identity.ID}, true
}

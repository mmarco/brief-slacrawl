//go:build windows

package fsutil

import (
	"fmt"
	"golang.org/x/sys/windows"
	"os"
	"runtime"
)

var reopenPrivateFile = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReOpenFile")

// SetPrivateMode installs a protected owner/System/Administrators DACL. Windows
// mode bits do not enforce POSIX 0600/0700; other modes are rejected.
func SetPrivateMode(path string, mode os.FileMode) error {
	if mode.Perm() != 0600 && mode.Perm() != 0700 {
		return fmt.Errorf("unsupported private mode")
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	handle, err := windows.CreateFile(name, windows.WRITE_DAC|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	return securePrivateHandle(handle)
}

// ReOpenFile binds WRITE_DAC to the existing object, even if its name changes.
// The borrowed Go descriptor remains open and owned by the caller.
func SetPrivateFileMode(file *os.File, mode os.FileMode) error {
	if mode.Perm() != 0600 && mode.Perm() != 0700 {
		return fmt.Errorf("unsupported private mode")
	}
	handle, _, err := reopenPrivateFile.Call(file.Fd(), uintptr(windows.WRITE_DAC|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES), uintptr(windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE), uintptr(windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT))
	runtime.KeepAlive(file)
	if windows.Handle(handle) == windows.InvalidHandle {
		return err
	}
	defer windows.CloseHandle(windows.Handle(handle))
	return securePrivateHandle(windows.Handle(handle))
}

func securePrivateHandle(handle windows.Handle) error {
	var facts windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &facts); err != nil {
		return err
	}
	if facts.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("private path is a reparse point")
	}
	token, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	current, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := current.Owner()
	if err != nil {
		return err
	}
	if owner == nil || !owner.Equals(token.User.Sid) {
		return fmt.Errorf("private object is not owned by current user")
	}
	flags := ""
	if facts.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		flags = "OICI"
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;" + flags + ";FA;;;" + token.User.Sid.String() + ")(A;" + flags + ";FA;;;SY)(A;" + flags + ";FA;;;BA)")
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}

//go:build windows

package testsupport

import (
	"golang.org/x/sys/windows"
	"os"
	"strings"
	"testing"
)

func AssertPrivateMode(t *testing.T, path string, _ os.FileInfo, _ os.FileMode) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	control, _, err := sd.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		t.Fatalf("unprotected private DACL: %s %v", sd.String(), err)
	}
	token, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	text := sd.String()
	start := strings.Index(text, "(")
	if start < 0 {
		t.Fatalf("missing ACL: %s", text)
	}
	allowed := map[string]bool{token.User.Sid.String(): true, "SY": true, "BA": true}
	seen := map[string]bool{}
	for _, entry := range strings.Split(strings.TrimSuffix(text[start:], ")"), ")(") {
		parts := strings.Split(strings.TrimPrefix(entry, "("), ";")
		if len(parts) != 6 || parts[0] != "A" || parts[2] != "FA" || !allowed[parts[5]] || seen[parts[5]] {
			t.Fatalf("unexpected private ACL: %s", text)
		}
		seen[parts[5]] = true
	}
	if len(seen) != 3 {
		t.Fatalf("incomplete private ACL: %s", text)
	}
}

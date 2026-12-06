//go:build windows

package importer

import (
	"github.com/openclaw/slacrawl/internal/testdata/testsupport"
	"os"
	"path/filepath"
	"testing"
)

func TestWindowsContainedJunctionOpen(t *testing.T) {
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "data", "one.json"), []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := testsupport.Symlink(t, "data", filepath.Join(base, "alias")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	actualBase, e1 := filepath.EvalSymlinks(root.Name())
	resolved, e2 := filepath.EvalSymlinks(filepath.Join(actualBase, "alias"))
	relative, e3 := filepath.Rel(actualBase, resolved)
	t.Logf("base=%q resolved=%q relative=%q errors=%v %v %v", actualBase, resolved, relative, e1, e2, e3)
	opened, err := exportRootFS(root).Open("alias")
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	info, err := opened.Stat()
	if err != nil || !info.IsDir() {
		t.Fatalf("directory=%v error=%v", info, err)
	}
}

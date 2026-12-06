//go:build !windows

package importer

import (
	"io/fs"
	"os"
)

func exportRootFS(root *os.Root) fs.FS { return root.FS() }

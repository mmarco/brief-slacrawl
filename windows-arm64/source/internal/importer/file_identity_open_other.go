//go:build !windows

package importer

import "io/fs"

func openedPhysicalIdentity(_ fs.File, info fs.FileInfo) (fileIdentity, bool) {
	return physicalIdentity(info)
}

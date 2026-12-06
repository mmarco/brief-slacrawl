//go:build !darwin && !linux && !windows

package importer

import "io/fs"

func physicalIdentity(fs.FileInfo) (fileIdentity, bool) { return fileIdentity{}, false }

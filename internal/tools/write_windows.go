//go:build windows

package tools

import "os"

// keepOwner does nothing: Windows files have no uid or gid.
func keepOwner(*os.File, os.FileInfo) {}

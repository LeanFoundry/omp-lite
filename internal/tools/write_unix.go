//go:build !windows

package tools

import (
	"os"
	"syscall"
)

// keepOwner gives the replacement file the owner and group of the file it
// replaces, as far as this process is allowed to; a refusal is not an error.
func keepOwner(file *os.File, info os.FileInfo) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	if file.Chown(int(stat.Uid), int(stat.Gid)) != nil {
		// Only root gives a file away; the group may still be one of ours.
		_ = file.Chown(-1, int(stat.Gid))
	}
}

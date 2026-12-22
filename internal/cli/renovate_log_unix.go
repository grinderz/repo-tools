//go:build unix

package cli

import (
	"os"
	"syscall"
)

// A symlink or FIFO can replace a regular file between Lstat and OpenFile.
const renovateLogFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

// A hard link passes SameFile. Check the descriptor before changing the
// permissions or contents shared by every name of this file.
func validRenovateLogLinks(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)

	return ok && stat.Nlink == 1
}

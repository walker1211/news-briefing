//go:build linux || darwin

package fetcher

import (
	"os"
	"syscall"
)

// A read-only bind mount shares its inode across jobs. Closing the descriptor
// releases the lock, including when the process exits during a request.
func lockRedditKey(key *os.File) bool {
	return syscall.Flock(int(key.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
}

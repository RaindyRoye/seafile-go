package store

import (
	"os"

	"golang.org/x/sys/unix"
)

// syncDir flushes all pending writes of the filesystem holding dir.
// syncfs is Linux-specific; elsewhere we fall back to syncing the directory
// file descriptor only, which still guarantees the rename ordering.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := unix.Syncfs(int(f.Fd())); err == nil {
		return nil
	}
	return f.Sync()
}

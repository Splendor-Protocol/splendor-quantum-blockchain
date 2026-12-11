//go:build !windows

package filesync

import "os"

// SyncDir flushes the directory entry changes made by rename or unlink.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

//go:build !windows

package filesync

import (
	"errors"
	"os"
)

// SyncDir flushes the directory entry changes made by rename or unlink.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

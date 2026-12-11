package filesync

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// SyncDir opens a directory with the write access required by FlushFileBuffers.
func SyncDir(dir string) error {
	if dir == "" {
		return &os.PathError{Op: "open", Path: dir, Err: syscall.ENOENT}
	}
	path, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	// Match the long-path support of os.Open, including UNC paths.
	if len(path) >= 248 && !strings.HasPrefix(path, `\\?\`) && !strings.HasPrefix(path, `\\.\`) {
		if strings.HasPrefix(path, `\\`) {
			path = `\\?\UNC\` + path[2:]
		} else {
			path = `\\?\` + path
		}
	}
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return &os.PathError{Op: "open", Path: dir, Err: err}
	}
	handle, err := syscall.CreateFile(name, syscall.GENERIC_WRITE,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: dir, Err: err}
	}
	if err := errors.Join(syscall.FlushFileBuffers(handle), syscall.CloseHandle(handle)); err != nil {
		return &os.PathError{Op: "sync", Path: dir, Err: err}
	}
	return nil
}

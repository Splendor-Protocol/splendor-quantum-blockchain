package main

import (
	"errors"
	"syscall"
)

func processRunning(pid int) bool {
	if uint64(pid) > uint64(^uint32(0)) {
		return false
	}
	handle, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		// An inaccessible process can still own the PID file.
		return errors.Is(err, syscall.ERROR_ACCESS_DENIED)
	}
	defer syscall.CloseHandle(handle)
	result, err := syscall.WaitForSingleObject(handle, 0)
	return err != nil || result != syscall.WAIT_OBJECT_0
}

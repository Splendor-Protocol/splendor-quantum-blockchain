//go:build !windows

package sqpl

import "os"

func createPrivateKeyFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
}

func createReplayDirectory(path string) error {
	return os.MkdirAll(path, 0o700)
}

func privateStorage(_ *os.File, info os.FileInfo) bool {
	return info.Mode().Perm()&0o077 == 0
}

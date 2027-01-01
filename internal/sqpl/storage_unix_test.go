//go:build !windows

package sqpl

import (
	"os"
	"testing"
)

func makePublic(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

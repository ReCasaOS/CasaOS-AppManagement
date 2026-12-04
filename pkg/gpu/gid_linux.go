//go:build linux

package gpu

import (
	"errors"
	"os"
	"syscall"
)

// FileGID returns the group owning path.
func FileGID(path string) (int, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return -1, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return -1, errors.New("no unix stat")
	}
	return int(st.Gid), nil
}

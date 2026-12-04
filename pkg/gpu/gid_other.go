//go:build !linux

package gpu

import "errors"

// FileGID is Linux-only; elsewhere there is no group to read.
func FileGID(string) (int, error) { return -1, errors.New("not supported on this OS") }

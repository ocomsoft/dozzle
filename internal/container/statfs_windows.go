//go:build windows

package container

import "errors"

func statfs(_ string) (total uint64, free uint64, err error) {
	return 0, 0, errors.New("statfs not supported on windows")
}

// DiskUsage returns total, used and free bytes for the filesystem hosting path.
func DiskUsage(_ string) (total uint64, used uint64, free uint64, err error) {
	return 0, 0, 0, errors.New("disk usage not supported on windows")
}

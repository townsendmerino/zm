//go:build unix

package main

import (
	"os"
	"syscall"
)

func tryMmapReadOnly(f *os.File, size int64) ([]byte, func(), bool) {
	if size <= 0 || uint64(size) > uint64(int(^uint(0)>>1)) {
		return nil, nil, false
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, int(size), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return nil, nil, false
	}
	unmapped := false
	cleanup := func() {
		if !unmapped {
			unmapped = true
			_ = syscall.Munmap(data)
		}
	}
	return data, cleanup, true
}

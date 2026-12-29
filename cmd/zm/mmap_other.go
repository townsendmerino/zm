//go:build !unix

package main

import "os"

func tryMmapReadOnly(_ *os.File, _ int64) ([]byte, func(), bool) {
	return nil, nil, false
}

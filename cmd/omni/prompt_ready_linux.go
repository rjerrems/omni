//go:build linux

package main

import (
	"fmt"
	"syscall"
)

func fdReady(fd int) (bool, error) {
	var readSet syscall.FdSet
	if fd < 0 || fd >= len(readSet.Bits)*64 {
		return false, fmt.Errorf("stdin descriptor exceeds readiness limit")
	}
	readSet.Bits[fd/64] |= 1 << uint(fd%64)
	timeout := syscall.Timeval{}
	n, err := syscall.Select(fd+1, &readSet, nil, nil, &timeout)
	if err != nil {
		return false, fmt.Errorf("check stdin readiness: %w", err)
	}
	return n > 0, nil
}

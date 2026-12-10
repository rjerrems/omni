//go:build darwin

package main

import (
	"fmt"
	"syscall"
)

func fdReady(fd int) (bool, error) {
	var readSet syscall.FdSet
	if fd < 0 || fd >= len(readSet.Bits)*32 {
		return false, fmt.Errorf("stdin descriptor exceeds readiness limit")
	}
	readSet.Bits[fd/32] |= 1 << uint(fd%32)
	timeout := syscall.Timeval{}
	err := syscall.Select(fd+1, &readSet, nil, nil, &timeout)
	if err != nil {
		return false, fmt.Errorf("check stdin readiness: %w", err)
	}
	return readSet.Bits[fd/32]&(1<<uint(fd%32)) != 0, nil
}

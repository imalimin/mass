//go:build unix

package core

import "syscall"

func openNonBlockFlag() int {
	return syscall.O_NONBLOCK
}

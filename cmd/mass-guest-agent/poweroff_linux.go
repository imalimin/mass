//go:build linux

package main

import "syscall"

func powerOffGuest() {
	syscall.Sync()
	_ = syscall.Reboot(syscall.LINUX_REBOOT_CMD_POWER_OFF)
}

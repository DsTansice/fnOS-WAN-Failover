//go:build linux

package main

import (
	"syscall"
)

func bindDeviceControl(iface string) func(string, string, syscall.RawConn) error {
	return func(_, _ string, rawConn syscall.RawConn) error {
		var socketErr error
		if err := rawConn.Control(func(fd uintptr) {
			socketErr = syscall.SetsockoptString(int(fd), syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE, iface)
		}); err != nil {
			return err
		}
		return socketErr
	}
}

//go:build !linux

package main

import (
	"errors"
	"syscall"
)

func bindDeviceControl(_ string) func(string, string, syscall.RawConn) error {
	return func(_, _ string, _ syscall.RawConn) error {
		return errors.New("SO_BINDTODEVICE 探测仅支持 Linux")
	}
}

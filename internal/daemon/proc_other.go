//go:build !unix

package daemon

import "syscall"

func detachSysProcAttr() *syscall.SysProcAttr {
	return nil
}

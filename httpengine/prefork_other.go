//go:build !linux

package httpengine

import "syscall"

func workerProcAttr() *syscall.SysProcAttr { return nil }

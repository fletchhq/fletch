package httpengine

import "syscall"

// workerProcAttr has the kernel send a worker SIGTERM when the thread that
// started it exits, without waiting for watchParent to notice.
func workerProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
}

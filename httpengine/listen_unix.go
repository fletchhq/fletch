//go:build darwin || linux

package httpengine

import (
	"context"
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

var errTooManyFiles error = syscall.EMFILE

// Listen listens like net.Listen, with SO_REUSEADDR and SO_REUSEPORT set so
// that, on Linux, Serve can open one socket per event loop on the same
// address and let the kernel spread connections over them.
func Listen(network, addr string) (net.Listener, error) {
	lc := net.ListenConfig{Control: func(_, _ string, rc syscall.RawConn) error {
		var serr error
		err := rc.Control(func(fd uintptr) {
			if serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); serr != nil {
				return
			}
			serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
		})
		if err != nil {
			return err
		}
		return serr
	}}
	return lc.Listen(context.Background(), network, addr)
}

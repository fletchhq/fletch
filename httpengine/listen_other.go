//go:build !darwin && !linux

package httpengine

import (
	"net"
	"syscall"
)

var errTooManyFiles error = syscall.EMFILE

// Listen is net.Listen; SO_REUSEPORT event loops are Linux and macOS only.
func Listen(network, addr string) (net.Listener, error) { return net.Listen(network, addr) }

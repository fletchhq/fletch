//go:build !darwin && !linux

package httpengine

import (
	"errors"
	"net"
)

const reactorSupported = false

var errReactorUnavailable = errors.New("httpengine: event loop unavailable")

type loop struct{}

type reactorConn struct{ loop *loop }

func (*loop) wake() {}

func (*Server) serveReactor(*net.TCPListener) error { return errReactorUnavailable }

func (*Server) loopsIdleLocked() bool { return true }

func (c *conn) detach() error { return errReactorUnavailable }

func (*reactorConn) flush(*conn) error { return errReactorUnavailable }

func (*reactorConn) remoteString() string { return "" }

func (*conn) watchOnLoop(*reqContext) bool { return false }

func (*conn) stopLoopWatch(*reqContext) {}

//go:build linux

package httpengine

import (
	"golang.org/x/sys/unix"
)

// poller is an epoll instance. Connection read interest is EPOLLONESHOT:
// disabled after each event, enabled again with rearm, so a connection busy
// on another goroutine produces no events.
type poller struct {
	ep     int
	events []unix.EpollEvent
}

func newPoller() (*poller, error) {
	ep, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if err != nil {
		return nil, err
	}
	return &poller{ep: ep, events: make([]unix.EpollEvent, 256)}, nil
}

func (p *poller) close() { unix.Close(p.ep) }

func (p *poller) addListener(fd int) error {
	return unix.EpollCtl(p.ep, unix.EPOLL_CTL_ADD, fd, &unix.EpollEvent{Events: unix.EPOLLIN, Fd: int32(fd)})
}

func (p *poller) addConn(fd int) error {
	return unix.EpollCtl(p.ep, unix.EPOLL_CTL_ADD, fd, &unix.EpollEvent{Events: unix.EPOLLIN | unix.EPOLLRDHUP | unix.EPOLLONESHOT, Fd: int32(fd)})
}

func (p *poller) rearm(fd int, _ bool) error {
	return unix.EpollCtl(p.ep, unix.EPOLL_CTL_MOD, fd, &unix.EpollEvent{Events: unix.EPOLLIN | unix.EPOLLRDHUP | unix.EPOLLONESHOT, Fd: int32(fd)})
}

func (p *poller) watchWrite(fd int) error {
	return unix.EpollCtl(p.ep, unix.EPOLL_CTL_MOD, fd, &unix.EpollEvent{Events: unix.EPOLLOUT | unix.EPOLLONESHOT, Fd: int32(fd)})
}

func (p *poller) remove(fd int) {
	unix.EpollCtl(p.ep, unix.EPOLL_CTL_DEL, fd, nil)
}

type pollEvent struct {
	fd    int
	write bool
	eof   bool
}

func (p *poller) wait(dst []pollEvent, timeoutMs int) ([]pollEvent, error) {
	n, err := unix.EpollWait(p.ep, p.events, timeoutMs)
	if err != nil {
		if err == unix.EINTR {
			return dst, nil
		}
		return dst, err
	}
	for _, ev := range p.events[:n] {
		dst = append(dst, pollEvent{
			fd:    int(ev.Fd),
			write: ev.Events&unix.EPOLLOUT != 0,
			eof:   ev.Events&(unix.EPOLLHUP|unix.EPOLLERR) != 0,
		})
	}
	return dst, nil
}

// reusePortBalances reports whether SO_REUSEPORT sockets share incoming
// connections: on Linux the kernel spreads them over the group.
const reusePortBalances = true

func acceptConn(lfd int) (int, unix.Sockaddr, error) {
	return unix.Accept4(lfd, unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC)
}

//go:build darwin

package httpengine

import (
	"golang.org/x/sys/unix"
)

// poller is a kqueue. Read interest is EV_DISPATCH: it is disabled after
// each event and enabled again with rearm, so a connection busy on another
// goroutine produces no events.
type poller struct {
	kq      int
	changes []unix.Kevent_t
	events  []unix.Kevent_t
}

func newPoller() (*poller, error) {
	kq, err := unix.Kqueue()
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(kq)
	return &poller{kq: kq, events: make([]unix.Kevent_t, 256)}, nil
}

func (p *poller) close() { unix.Close(p.kq) }

func (p *poller) apply(ev unix.Kevent_t) error {
	_, err := unix.Kevent(p.kq, []unix.Kevent_t{ev}, nil, nil)
	return err
}

func kev(fd int, filter int16, flags uint16) unix.Kevent_t {
	var ev unix.Kevent_t
	unix.SetKevent(&ev, fd, int(filter), int(flags))
	return ev
}

// addListener watches a listening socket or the wake pipe: level-triggered.
func (p *poller) addListener(fd int) error {
	return p.apply(kev(fd, unix.EVFILT_READ, unix.EV_ADD|unix.EV_ENABLE))
}

func (p *poller) addConn(fd int) error {
	return p.apply(kev(fd, unix.EVFILT_READ, unix.EV_ADD|unix.EV_ENABLE|unix.EV_DISPATCH))
}

// rearm enables read events again. From the loop goroutine the change rides
// along with the next wait; from another goroutine it is applied at once.
func (p *poller) rearm(fd int, onLoop bool) error {
	ev := kev(fd, unix.EVFILT_READ, unix.EV_ENABLE|unix.EV_DISPATCH)
	if onLoop {
		p.changes = append(p.changes, ev)
		return nil
	}
	return p.apply(ev)
}

func (p *poller) watchWrite(fd int) error {
	return p.apply(kev(fd, unix.EVFILT_WRITE, unix.EV_ADD|unix.EV_ENABLE|unix.EV_ONESHOT))
}

func (p *poller) remove(fd int) {
	_ = p.apply(kev(fd, unix.EVFILT_READ, unix.EV_DELETE))
	_ = p.apply(kev(fd, unix.EVFILT_WRITE, unix.EV_DELETE))
}

type pollEvent struct {
	fd    int
	write bool
	eof   bool
}

func (p *poller) wait(dst []pollEvent, timeoutMs int) ([]pollEvent, error) {
	ts := unix.NsecToTimespec(int64(timeoutMs) * 1e6)
	n, err := unix.Kevent(p.kq, p.changes, p.events, &ts)
	p.changes = p.changes[:0]
	if err != nil {
		if err == unix.EINTR {
			return dst, nil
		}
		return dst, err
	}
	for _, ev := range p.events[:n] {
		dst = append(dst, pollEvent{
			fd:    int(ev.Ident),
			write: ev.Filter == unix.EVFILT_WRITE,
			eof:   ev.Flags&unix.EV_EOF != 0,
		})
	}
	return dst, nil
}

// reusePortBalances reports whether SO_REUSEPORT sockets share incoming
// connections. On macOS they do not, so every loop polls one listener.
const reusePortBalances = false

func acceptConn(lfd int) (int, unix.Sockaddr, error) {
	fd, sa, err := unix.Accept(lfd)
	if err != nil {
		return -1, nil, err
	}
	unix.CloseOnExec(fd)
	if err := unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return -1, nil, err
	}
	_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_NOSIGPIPE, 1)
	return fd, sa, nil
}

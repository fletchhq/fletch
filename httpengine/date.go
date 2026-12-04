package httpengine

import (
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// dateLine holds "Date: <IMF-fixdate>\r\n", rebuilt once a second while any
// server runs, so a response copies the header instead of formatting it.
var dateLine atomic.Pointer[[]byte]

var dateClock struct {
	mu    sync.Mutex
	users int
	stop  chan struct{}
	done  chan struct{}
}

func formatDate(t time.Time) *[]byte {
	b := make([]byte, 0, 40)
	b = append(b, "Date: "...)
	b = t.UTC().AppendFormat(b, http.TimeFormat)
	b = append(b, "\r\n"...)
	return &b
}

// startDateClock starts the shared ticker; each call needs one stopDateClock.
func startDateClock() {
	dateClock.mu.Lock()
	defer dateClock.mu.Unlock()
	dateClock.users++
	if dateClock.users > 1 {
		return
	}
	dateLine.Store(formatDate(time.Now()))
	stop, done := make(chan struct{}), make(chan struct{})
	dateClock.stop, dateClock.done = stop, done
	go func() {
		defer close(done)
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case now := <-t.C:
				dateLine.Store(formatDate(now))
			case <-stop:
				return
			}
		}
	}()
}

func stopDateClock() {
	dateClock.mu.Lock()
	defer dateClock.mu.Unlock()
	dateClock.users--
	if dateClock.users == 0 {
		close(dateClock.stop)
		<-dateClock.done
		dateLine.Store(nil)
	}
}

func appendDate(b []byte) []byte {
	if d := dateLine.Load(); d != nil {
		return append(b, *d...)
	}
	return append(b, *formatDate(time.Now())...)
}

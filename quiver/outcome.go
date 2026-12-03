package quiver

import (
	"errors"
	"fmt"
	"time"
)

type discardError struct{ err error }

func (e *discardError) Error() string {
	if e.err == nil {
		return "quiver: job discarded"
	}
	return e.err.Error()
}

func (e *discardError) Unwrap() error { return e.err }

// Discard returns an error that buries the job now, without using its
// remaining attempts, for failures that a retry cannot fix.
func Discard(err error) error { return &discardError{err} }

// IsDiscard reports whether err came from Discard.
func IsDiscard(err error) bool {
	var d *discardError
	return errors.As(err, &d)
}

type snoozeError struct{ d time.Duration }

func (e *snoozeError) Error() string { return fmt.Sprintf("quiver: job snoozed for %s", e.d) }

// Snooze returns an error that runs the job again after d without counting
// the attempt, for work that is not ready yet.
func Snooze(d time.Duration) error { return &snoozeError{max(d, 0)} }

// IsSnooze reports whether err came from Snooze.
func IsSnooze(err error) bool {
	var s *snoozeError
	return errors.As(err, &s)
}

func snoozeDelay(err error) (time.Duration, bool) {
	var s *snoozeError
	if errors.As(err, &s) {
		return s.d, true
	}
	return 0, false
}

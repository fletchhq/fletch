package mail

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
)

// DeliveryState says how far a failed Send got.
type DeliveryState int

const (
	// DeliveryNotSent means the transport provably did not take the message:
	// it could not connect, was refused, or answered with an error code
	// before accepting it. Sending again cannot duplicate it.
	DeliveryNotSent DeliveryState = iota + 1
	// DeliveryUncertain means the message may have been accepted: the
	// connection broke or timed out after the message was sent. Sending
	// again may deliver it twice.
	DeliveryUncertain
	// DeliverySent means the message was accepted. Send reports no error
	// for it; the state exists for code that records outcomes.
	DeliverySent
)

func (s DeliveryState) String() string {
	switch s {
	case DeliveryNotSent:
		return "not sent"
	case DeliveryUncertain:
		return "uncertain"
	case DeliverySent:
		return "sent"
	}
	return "unknown"
}

// ErrNotSent matches, with errors.Is, every DeliveryError whose State is
// DeliveryNotSent. Any other transport error from a Mailer may mean the
// message went out.
var ErrNotSent = errors.New("mail: not sent")

// DeliveryError is a transport failure that says whether the message went
// out. Validation errors (ErrInvalidMessage) and local configuration errors
// are not DeliveryErrors: nothing was attempted.
type DeliveryError struct {
	State DeliveryState
	Err   error
}

func (e *DeliveryError) Error() string {
	if e.Err == nil {
		return "mail: delivery " + e.State.String()
	}
	return e.Err.Error()
}

func (e *DeliveryError) Unwrap() error { return e.Err }

// Is reports whether target is ErrNotSent and the message was not sent.
func (e *DeliveryError) Is(target error) bool {
	return target == ErrNotSent && e.State == DeliveryNotSent
}

// NotSent wraps err as a DeliveryNotSent DeliveryError.
func NotSent(err error) error { return &DeliveryError{State: DeliveryNotSent, Err: err} }

// Uncertain wraps err as a DeliveryUncertain DeliveryError.
func Uncertain(err error) error { return &DeliveryError{State: DeliveryUncertain, Err: err} }

// HTTPError classifies an error from http.Client.Do for an HTTP mail
// adapter: DeliveryNotSent when the request provably never reached the
// server (DNS, dial, or TLS verification failed), DeliveryUncertain
// otherwise, since the server may have read the request before a timeout or
// a broken connection.
func HTTPError(err error) error {
	if err == nil {
		return nil
	}
	var op *net.OpError
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var hostname x509.HostnameError
	var record tls.RecordHeaderError
	switch {
	case errors.As(err, &op) && op.Op == "dial", errors.As(err, &dns), errors.As(err, &cert), errors.As(err, &hostname), errors.As(err, &record):
		return NotSent(err)
	}
	return Uncertain(err)
}

package mail

import "context"

// Receipt records a send attempt. DeliverySent means the provider accepted
// the message and issued MessageID, not that it reached the recipient.
type Receipt struct {
	MessageID string
	Status    DeliveryState
}

// SendOptions controls a single send attempt. Leave IdempotencyKey empty
// to omit it. Reuse a key only with an identical message and within the
// provider's deduplication window.
type SendOptions struct {
	IdempotencyKey string
}

// ReceiptMailer is an optional Mailer capability. On failure the receipt
// reports the DeliveryError state, or DeliveryNotSent for preflight errors.
type ReceiptMailer interface {
	Mailer
	SendWithReceipt(context.Context, Message, SendOptions) (Receipt, error)
}

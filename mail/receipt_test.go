package mail_test

import (
	"testing"

	"fletch.page/mail"
)

func TestOptionalProviderCapabilities(t *testing.T) {
	var m mail.Mailer = mail.Outbox()
	if _, ok := m.(mail.ReceiptMailer); ok {
		t.Error("outbox IDs are not provider receipts")
	}
	if _, ok := m.(mail.DomainManager); ok {
		t.Error("outbox cannot manage sending domains")
	}
}

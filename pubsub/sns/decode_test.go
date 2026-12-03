package sns

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
)

func TestDecodeSQSRawDelivery(t *testing.T) {
	b := New(nil)
	str := func(v string) sqstypes.MessageAttributeValue {
		return sqstypes.MessageAttributeValue{DataType: aws.String("String"), StringValue: aws.String(v)}
	}
	m := sqstypes.Message{
		MessageId: aws.String("sqs-1"),
		Body:      aws.String(`{"order":9}`),
		MessageAttributes: map[string]sqstypes.MessageAttributeValue{
			EnvelopeAttribute: str(`{"id":"e-1","topic":"orders.paid","trace":"tr","published_at":"2026-12-02T12:00:00Z"}`),
			"tenant":          str("acme"),
		},
	}
	msg, err := b.decodeSQS(m)
	if err != nil {
		t.Fatal(err)
	}
	if msg.ID != "e-1" || msg.Topic != "orders.paid" || msg.Trace != "tr" || string(msg.Payload) != `{"order":9}` ||
		msg.Meta["tenant"] != "acme" || len(msg.Meta) != 1 || !msg.PublishedAt.Equal(time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("%+v", msg)
	}
	if _, err := b.decodeSQS(sqstypes.Message{Body: aws.String("plain text")}); err == nil {
		t.Fatal("a raw message without an envelope decoded")
	}
	if _, err := b.decodeSQS(sqstypes.Message{Body: aws.String("x"), MessageAttributes: map[string]sqstypes.MessageAttributeValue{EnvelopeAttribute: str("{")}}); err == nil {
		t.Fatal("a bad envelope decoded")
	}
}

func TestDecodeSQSNotificationWithoutEnvelopeUsesTheARN(t *testing.T) {
	b := New(nil, WithTopicARNs(map[string]string{"orders": "arn:aws:sns:us-east-1:1:orders"}))
	body := `{"Type":"Notification","MessageId":"n-1","TopicArn":"arn:aws:sns:us-east-1:1:orders","Message":"hi","Timestamp":"2026-12-02T12:00:00.000Z"}`
	msg, err := b.decodeSQS(sqstypes.Message{Body: aws.String(body)})
	if err != nil {
		t.Fatal(err)
	}
	if msg.ID != "n-1" || msg.Topic != "orders" || string(msg.Payload) != "hi" || msg.PublishedAt.IsZero() {
		t.Fatalf("%+v", msg)
	}
}

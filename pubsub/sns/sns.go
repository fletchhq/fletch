// Package sns is a pubsub.Broker over Amazon SNS.
//
// Publish calls sns:Publish on the topic's ARN. The message body is the
// payload and the envelope (ID, topic, trace, publish time) rides in one
// "fletch" message attribute, so the metadata entries become plain string
// attributes that SNS filter policies can match. Subject carries the
// SHA-256 of those attributes: SNS signs Subject but not attributes, so
// WebhookHandler trusts the attributes only when they match it. FIFO
// topics get MessageGroupId and MessageDeduplicationId from
// pubsub.WithGroupID and pubsub.WithDedupID.
//
// Messages come back two ways:
//
//   - Consumer groups (pubsub.WithGroup) read an SQS queue subscribed to the
//     topic, one queue per group. Members long-poll it, delete a message
//     when the handler succeeds, and otherwise leave it to reappear after a
//     backoff, so the queue's redrive policy moves poison messages to its
//     dead-letter queue. SNS envelopes and raw message delivery both work.
//   - Broadcast subscriptions (Subscribe) are fed by WebhookHandler, the
//     HTTPS endpoint an SNS subscription pushes to. It checks the AWS
//     signature of every request and confirms subscriptions itself.
//
// SNS has no transactions; wrap the broker in a pubsub.Bus with
// pubsub.WithOutbox for PublishTx.
package sns

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	awssns "github.com/aws/aws-sdk-go-v2/service/sns"
	snstypes "github.com/aws/aws-sdk-go-v2/service/sns/types"
	awssqs "github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/fletchhq/fletch/pubsub"
)

// EnvelopeAttribute is the message attribute carrying the envelope.
const EnvelopeAttribute = "fletch"

// maxAttributes is SNS's limit of message attributes per message.
const maxAttributes = 10

var attrNameRE = regexp.MustCompile(`^[A-Za-z0-9_\-.]{1,256}$`)

// API is the part of the SNS client the broker uses; *sns.Client
// implements it.
type API interface {
	Publish(ctx context.Context, in *awssns.PublishInput, opts ...func(*awssns.Options)) (*awssns.PublishOutput, error)
}

// SQSAPI is the part of the SQS client consumer groups use; *sqs.Client
// implements it.
type SQSAPI interface {
	ReceiveMessage(ctx context.Context, in *awssqs.ReceiveMessageInput, opts ...func(*awssqs.Options)) (*awssqs.ReceiveMessageOutput, error)
	DeleteMessage(ctx context.Context, in *awssqs.DeleteMessageInput, opts ...func(*awssqs.Options)) (*awssqs.DeleteMessageOutput, error)
	ChangeMessageVisibility(ctx context.Context, in *awssqs.ChangeMessageVisibilityInput, opts ...func(*awssqs.Options)) (*awssqs.ChangeMessageVisibilityOutput, error)
}

// Option configures a Broker.
type Option func(*Broker)

// WithTopicARNs maps topic names to SNS topic ARNs. The webhook accepts
// notifications from these ARNs.
func WithTopicARNs(m map[string]string) Option {
	return func(b *Broker) {
		for topic, arn := range m {
			b.arns[topic] = arn
			b.topics[arn] = topic
		}
	}
}

// WithTopicResolver resolves the ARN of a topic missing from
// WithTopicARNs.
func WithTopicResolver(fn func(topic string) (arn string, err error)) Option {
	return func(b *Broker) { b.resolveARN = fn }
}

// WithTopicFromARN maps an ARN missing from WithTopicARNs back to its
// topic for the webhook and for SQS messages without an envelope; ok false
// rejects the ARN.
func WithTopicFromARN(fn func(arn string) (topic string, ok bool)) Option {
	return func(b *Broker) { b.resolveTopic = fn }
}

// WithSQS sets the SQS client consumer groups read their queues with.
func WithSQS(api SQSAPI) Option { return func(b *Broker) { b.sqs = api } }

// WithGroupQueues maps consumer group names to the URLs of their SQS
// queues.
func WithGroupQueues(m map[string]string) Option {
	return func(b *Broker) {
		for g, u := range m {
			b.queues[g] = u
		}
	}
}

// WithQueueResolver resolves the queue URL of a group missing from
// WithGroupQueues.
func WithQueueResolver(fn func(topic, group string) (queueURL string, err error)) Option {
	return func(b *Broker) { b.resolveQueue = fn }
}

// WithWaitTime sets the SQS long-poll wait, at most 20s. Default 20s.
func WithWaitTime(d time.Duration) Option {
	return func(b *Broker) { b.wait = min(max(d, 0), 20*time.Second) }
}

// WithVisibilityTimeout sets how long a received group message stays
// hidden while its handler runs. Default 30s.
func WithVisibilityTimeout(d time.Duration) Option {
	return func(b *Broker) {
		if d > 0 {
			b.visibility = d
		}
	}
}

// WithRetryDelay sets how long a failed group message stays hidden before
// its first redelivery, doubling with each receive up to 12 hours. SQS
// counts whole seconds. Default 1s.
func WithRetryDelay(d time.Duration) Option {
	return func(b *Broker) {
		if d > 0 {
			b.retryDelay = d
		}
	}
}

// Broker implements pubsub.Broker over SNS, with consumer groups over SQS.
type Broker struct {
	api          API
	sqs          SQSAPI
	arns         map[string]string
	topics       map[string]string
	resolveARN   func(string) (string, error)
	resolveTopic func(string) (string, bool)
	queues       map[string]string
	resolveQueue func(topic, group string) (string, error)
	wait         time.Duration
	visibility   time.Duration
	retryDelay   time.Duration
	hook         webhookConfig

	mu     sync.Mutex
	subs   map[string]map[*subscriber]struct{}
	closed bool
	groups sync.WaitGroup
	stops  map[*groupMember]struct{}
}

var (
	_ pubsub.Broker      = (*Broker)(nil)
	_ pubsub.GroupDriver = (*Broker)(nil)
)

// New returns a Broker publishing with api. It does no I/O.
func New(api API, opts ...Option) *Broker {
	b := &Broker{
		api:        api,
		arns:       map[string]string{},
		topics:     map[string]string{},
		queues:     map[string]string{},
		wait:       20 * time.Second,
		visibility: 30 * time.Second,
		retryDelay: time.Second,
		hook:       defaultWebhookConfig(),
		subs:       map[string]map[*subscriber]struct{}{},
		stops:      map[*groupMember]struct{}{},
	}
	for _, o := range opts {
		o(b)
	}
	return b
}

// Describe reports the provider and its topic and queue bindings.
func (b *Broker) Describe() pubsub.Description {
	s := map[string]string{"topics": strconv.Itoa(len(b.arns)), "group_queues": strconv.Itoa(len(b.queues))}
	if b.resolveARN != nil {
		s["topic_resolver"] = "custom"
	}
	if b.resolveQueue != nil {
		s["queue_resolver"] = "custom"
	}
	return pubsub.Description{Provider: "pubsub.sns", Settings: s}
}

func (b *Broker) topicARN(topic string) (string, error) {
	if arn, ok := b.arns[topic]; ok {
		return arn, nil
	}
	if b.resolveARN != nil {
		return b.resolveARN(topic)
	}
	return "", fmt.Errorf("sns: no topic ARN for %q", topic)
}

func (b *Broker) topicOf(arn string) (string, bool) {
	if t, ok := b.topics[arn]; ok {
		return t, true
	}
	if b.resolveTopic != nil {
		return b.resolveTopic(arn)
	}
	return "", false
}

// envelope is the JSON in the "fletch" message attribute.
type envelope struct {
	ID          string    `json:"id"`
	Topic       string    `json:"topic"`
	Trace       string    `json:"trace,omitempty"`
	PublishedAt time.Time `json:"published_at"`
	// Enc is "base64" when the payload was not UTF-8, which SNS bodies
	// must be.
	Enc string `json:"enc,omitempty"`
}

// Publish publishes msg on its topic's ARN.
func (b *Broker) Publish(ctx context.Context, msg *pubsub.RawMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	arn, err := b.topicARN(msg.Topic)
	if err != nil {
		return err
	}
	if len(msg.Meta)+1 > maxAttributes {
		return fmt.Errorf("sns: %d metadata entries; SNS allows %d", len(msg.Meta), maxAttributes-1)
	}
	env := envelope{ID: msg.ID, Topic: msg.Topic, Trace: msg.Trace, PublishedAt: msg.PublishedAt}
	body := string(msg.Payload)
	if !utf8.Valid(msg.Payload) {
		env.Enc, body = "base64", base64.StdEncoding.EncodeToString(msg.Payload)
	}
	if body == "" {
		// SNS rejects an empty message.
		env.Enc, body = "empty", " "
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	attrs := map[string]snstypes.MessageAttributeValue{
		EnvelopeAttribute: {DataType: aws.String("String"), StringValue: aws.String(string(raw))},
	}
	signed := map[string]string{EnvelopeAttribute: string(raw)}
	for k, v := range msg.Meta {
		if k == EnvelopeAttribute || !attrNameRE.MatchString(k) {
			return fmt.Errorf("sns: metadata key %q is not a valid message attribute name", k)
		}
		if v == "" {
			return fmt.Errorf("sns: metadata %q is empty; SNS attributes need a value", k)
		}
		attrs[k] = snstypes.MessageAttributeValue{DataType: aws.String("String"), StringValue: aws.String(v)}
		signed[k] = v
	}
	in := &awssns.PublishInput{TopicArn: aws.String(arn), Message: aws.String(body), MessageAttributes: attrs, Subject: aws.String(attrsDigest(signed))}
	if msg.MessageGroupID != "" {
		in.MessageGroupId = aws.String(msg.MessageGroupID)
	}
	if msg.DedupID != "" {
		in.MessageDeduplicationId = aws.String(msg.DedupID)
	}
	if _, err := b.api.Publish(ctx, in); err != nil {
		return fmt.Errorf("sns: publish: %w", err)
	}
	return nil
}

// decodeMessage rebuilds a message from a body and its string attributes.
// Without an envelope attribute it falls back to the SNS message ID,
// timestamp, and the topic of arn.
func (b *Broker) decodeMessage(body string, attrs map[string]string, snsID, arn, timestamp string) (*pubsub.RawMessage, error) {
	msg := &pubsub.RawMessage{Payload: []byte(body)}
	if raw, ok := attrs[EnvelopeAttribute]; ok {
		var env envelope
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			return nil, fmt.Errorf("sns: bad %q attribute: %w", EnvelopeAttribute, err)
		}
		msg.ID, msg.Topic, msg.Trace, msg.PublishedAt = env.ID, env.Topic, env.Trace, env.PublishedAt
		switch env.Enc {
		case "base64":
			p, err := base64.StdEncoding.DecodeString(body)
			if err != nil {
				return nil, fmt.Errorf("sns: bad base64 body: %w", err)
			}
			msg.Payload = p
		case "empty":
			msg.Payload = []byte{}
		}
	} else {
		msg.ID = snsID
		if t, ok := b.topicOf(arn); ok {
			msg.Topic = t
		}
		msg.PublishedAt, _ = time.Parse(time.RFC3339Nano, timestamp)
	}
	for k, v := range attrs {
		if k == EnvelopeAttribute {
			continue
		}
		if msg.Meta == nil {
			msg.Meta = map[string]string{}
		}
		msg.Meta[k] = v
	}
	return msg, nil
}

// Subscribe delivers messages on topic that reach WebhookHandler after it
// returns, one at a time and in arrival order.
func (b *Broker) Subscribe(ctx context.Context, topic string, fn pubsub.Handler) (func(), error) {
	if fn == nil {
		return nil, errors.New("pubsub: nil handler")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, errors.New("sns: closed")
	}
	s := newSubscriber(ctx, fn)
	if b.subs[topic] == nil {
		b.subs[topic] = map[*subscriber]struct{}{}
	}
	b.subs[topic][s] = struct{}{}
	b.mu.Unlock()
	go s.run()
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subs[topic], s)
			if len(b.subs[topic]) == 0 {
				delete(b.subs, topic)
			}
			b.mu.Unlock()
			s.close()
		})
	}
	stop := context.AfterFunc(ctx, cleanup)
	return func() {
		stop()
		cleanup()
	}, nil
}

func (b *Broker) dispatch(msg *pubsub.RawMessage) {
	b.mu.Lock()
	subs := make([]*subscriber, 0, len(b.subs[msg.Topic]))
	for s := range b.subs[msg.Topic] {
		subs = append(subs, s)
	}
	b.mu.Unlock()
	for _, s := range subs {
		s.push(msg.Clone())
	}
}

// Close stops every consumer group member and ends all subscriptions. It
// waits for running group handlers, so do not call it from one.
func (b *Broker) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	for _, set := range b.subs {
		for s := range set {
			s.close()
		}
	}
	b.subs = map[string]map[*subscriber]struct{}{}
	for m := range b.stops {
		m.cancel()
	}
	b.mu.Unlock()
	b.groups.Wait()
	return nil
}

func (b *Broker) queueURL(topic, group string) (string, error) {
	if u, ok := b.queues[group]; ok {
		return u, nil
	}
	if b.resolveQueue != nil {
		return b.resolveQueue(topic, group)
	}
	return "", fmt.Errorf("sns: no SQS queue for group %q", group)
}

type groupMember struct {
	cancel context.CancelFunc
}

// SubscribeGroup joins consumer group group on topic by long-polling the
// group's SQS queue. Messages on the queue for other topics are left for
// the members of those topics.
func (b *Broker) SubscribeGroup(ctx context.Context, topic, group string, fn pubsub.Handler) (func(), error) {
	if fn == nil {
		return nil, errors.New("pubsub: nil handler")
	}
	if group == "" {
		return nil, errors.New("sns: empty group name")
	}
	if b.sqs == nil {
		return nil, fmt.Errorf("%w: consumer groups need WithSQS", pubsub.ErrUnsupported)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	url, err := b.queueURL(topic, group)
	if err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithCancel(ctx)
	m := &groupMember{cancel: cancel}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		cancel()
		return nil, errors.New("sns: closed")
	}
	b.stops[m] = struct{}{}
	b.groups.Add(1)
	b.mu.Unlock()
	go func() {
		defer b.groups.Done()
		defer func() {
			b.mu.Lock()
			delete(b.stops, m)
			b.mu.Unlock()
		}()
		b.poll(runCtx, url, topic, group, fn)
	}()
	return cancel, nil
}

func (b *Broker) poll(ctx context.Context, url, topic, group string, fn pubsub.Handler) {
	for ctx.Err() == nil {
		out, err := b.sqs.ReceiveMessage(ctx, &awssqs.ReceiveMessageInput{
			QueueUrl: aws.String(url), MaxNumberOfMessages: 10,
			WaitTimeSeconds: int32(b.wait / time.Second), VisibilityTimeout: seconds(b.visibility),
			MessageAttributeNames: []string{"All"},
			MessageSystemAttributeNames: []sqstypes.MessageSystemAttributeName{
				sqstypes.MessageSystemAttributeNameApproximateReceiveCount,
			},
		})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Default().Warn("pubsub/sns: receive failed", "group", group, "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		for i, m := range out.Messages {
			if ctx.Err() != nil {
				b.release(out.Messages[i:], url)
				return
			}
			b.handle(ctx, m, url, topic, group, fn)
		}
	}
}

func seconds(d time.Duration) int32 {
	return int32((d + time.Second - 1) / time.Second)
}

func (b *Broker) backoff(received int) time.Duration {
	d := b.retryDelay
	for i := 1; i < received && d < 12*time.Hour; i++ {
		d *= 2
	}
	return min(d, 12*time.Hour)
}

func (b *Broker) setVisibility(m sqstypes.Message, url string, d time.Duration) {
	_, err := b.sqs.ChangeMessageVisibility(context.Background(), &awssqs.ChangeMessageVisibilityInput{
		QueueUrl: aws.String(url), ReceiptHandle: m.ReceiptHandle, VisibilityTimeout: seconds(d),
	})
	if err != nil {
		slog.Default().Warn("pubsub/sns: change visibility failed", "error", err)
	}
}

// release makes received messages this member will not handle visible
// again.
func (b *Broker) release(ms []sqstypes.Message, url string) {
	for _, m := range ms {
		b.setVisibility(m, url, 0)
	}
}

func (b *Broker) handle(ctx context.Context, m sqstypes.Message, url, topic, group string, fn pubsub.Handler) {
	msg, err := b.decodeSQS(m)
	if err != nil {
		slog.Default().Error("pubsub/sns: undecodable SQS message left for the dead-letter queue",
			"group", group, "message_id", aws.ToString(m.MessageId), "error", err)
		return
	}
	if msg.Topic != topic {
		// Another topic's message: leave it hidden for the visibility
		// timeout instead of receiving it again at once.
		slog.Default().Debug("pubsub/sns: skipping a message for another topic", "group", group, "topic", msg.Topic)
		return
	}
	msg.Group = group
	if herr := fn(ctx, msg); herr != nil {
		received, _ := strconv.Atoi(m.Attributes[string(sqstypes.MessageSystemAttributeNameApproximateReceiveCount)])
		b.setVisibility(m, url, b.backoff(max(received, 1)))
		return
	}
	if _, err := b.sqs.DeleteMessage(context.Background(), &awssqs.DeleteMessageInput{QueueUrl: aws.String(url), ReceiptHandle: m.ReceiptHandle}); err != nil {
		slog.Default().Warn("pubsub/sns: delete failed; the message will be delivered again", "group", group, "error", err)
	}
}

// snsNotification is the JSON SNS posts to HTTPS endpoints and writes to
// SQS queues without raw message delivery.
type snsNotification struct {
	Type              string
	MessageID         string `json:"MessageId"`
	Token             string
	TopicArn          string
	Subject           *string
	Message           string
	Timestamp         string
	SignatureVersion  string
	Signature         string
	SigningCertURL    string
	SubscribeURL      string
	UnsubscribeURL    string
	MessageAttributes map[string]struct{ Type, Value string }
}

func (n *snsNotification) stringAttrs() map[string]string {
	out := map[string]string{}
	for k, v := range n.MessageAttributes {
		if v.Type == "String" || v.Type == "Number" {
			out[k] = v.Value
		}
	}
	return out
}

// decodeSQS reads a queue message in either SNS envelope or raw delivery
// form.
func (b *Broker) decodeSQS(m sqstypes.Message) (*pubsub.RawMessage, error) {
	body := aws.ToString(m.Body)
	var n snsNotification
	if json.Unmarshal([]byte(body), &n) == nil && n.Type == "Notification" && n.TopicArn != "" {
		return b.decodeMessage(n.Message, n.stringAttrs(), n.MessageID, n.TopicArn, n.Timestamp)
	}
	attrs := map[string]string{}
	for k, v := range m.MessageAttributes {
		if v.StringValue != nil {
			attrs[k] = *v.StringValue
		}
	}
	if _, ok := attrs[EnvelopeAttribute]; !ok {
		return nil, errors.New("sns: queue message is neither an SNS notification nor a raw delivery with an envelope")
	}
	return b.decodeMessage(body, attrs, aws.ToString(m.MessageId), "", "")
}

type subscriber struct {
	ctx    context.Context
	fn     pubsub.Handler
	mu     sync.Mutex
	cond   *sync.Cond
	queue  []*pubsub.RawMessage
	closed bool
}

func newSubscriber(ctx context.Context, fn pubsub.Handler) *subscriber {
	s := &subscriber{ctx: ctx, fn: fn}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *subscriber) push(m *pubsub.RawMessage) {
	s.mu.Lock()
	if !s.closed {
		s.queue = append(s.queue, m)
		s.cond.Signal()
	}
	s.mu.Unlock()
}

func (s *subscriber) close() {
	s.mu.Lock()
	s.closed = true
	s.queue = nil
	s.cond.Broadcast()
	s.mu.Unlock()
}

func (s *subscriber) run() {
	for {
		s.mu.Lock()
		for len(s.queue) == 0 && !s.closed {
			s.cond.Wait()
		}
		if s.closed {
			s.mu.Unlock()
			return
		}
		m := s.queue[0]
		s.queue[0] = nil
		s.queue = s.queue[1:]
		s.mu.Unlock()
		_ = s.fn(s.ctx, m)
	}
}

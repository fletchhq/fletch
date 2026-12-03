// Package sqs is an Amazon SQS quiver.Driver on aws-sdk-go-v2, so the
// quiver core stays stdlib-only.
//
// Each quiver queue maps to an SQS queue URL. Workers long-poll; a running
// job's lease is its message's visibility, renewed by the engine's
// heartbeat with ChangeMessageVisibility (at most 12 hours). A job is the
// message body, a JSON quiver.RawJob, and its attempt is the attempts the
// body carries plus the message's ApproximateReceiveCount, less on FIFO
// queues the receives that only deferred it. EnqueueMany sends
// SendMessageBatch requests of ten.
//
// What SQS cannot do:
//   - Priority and ordering: standard queues deliver in no fixed order and
//     ignore Priority. FIFO queues order within a message group.
//   - Delays past 15 minutes (At, In, Snooze, retries): the message is sent
//     with the longest delay SQS allows and deferred again when received
//     early. On FIFO queues, which have no per-message delay, a deferral
//     extends the visibility; the driver tells deferrals from attempts by
//     ApproximateFirstReceiveTimestamp, so it relies on worker clocks close
//     to SQS's. A snooze sends a fresh copy of the message.
//   - Unique: only on FIFO queues, as SQS's five-minute deduplication of
//     MessageDeduplicationId. A deduplicated enqueue returns a new ID that
//     is never delivered. UniqueFor is ignored.
//   - Transactions, schedules, and admin: pair the queue with
//     quiver.WithOutbox and quiver.WithScheduleDriver.
//
// A queue with a redrive policy moves messages to its dead-letter queue
// after maxReceiveCount receives; set it above the jobs' MaxAttempts. Jobs
// that fail for good, or are discarded, go to WithDeadLetter's queue.
package sqs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awssqs "github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/aws/smithy-go"
	"github.com/fletchhq/fletch/quiver"
)

// API is the part of *sqs.Client the driver uses.
type API interface {
	SendMessage(ctx context.Context, in *awssqs.SendMessageInput, opts ...func(*awssqs.Options)) (*awssqs.SendMessageOutput, error)
	SendMessageBatch(ctx context.Context, in *awssqs.SendMessageBatchInput, opts ...func(*awssqs.Options)) (*awssqs.SendMessageBatchOutput, error)
	ReceiveMessage(ctx context.Context, in *awssqs.ReceiveMessageInput, opts ...func(*awssqs.Options)) (*awssqs.ReceiveMessageOutput, error)
	DeleteMessage(ctx context.Context, in *awssqs.DeleteMessageInput, opts ...func(*awssqs.Options)) (*awssqs.DeleteMessageOutput, error)
	ChangeMessageVisibility(ctx context.Context, in *awssqs.ChangeMessageVisibilityInput, opts ...func(*awssqs.Options)) (*awssqs.ChangeMessageVisibilityOutput, error)
}

// SQS limits.
const (
	MaxDelay      = 15 * time.Minute
	MaxVisibility = 12 * time.Hour
	MaxBatch      = 10
)

type options struct {
	clock      func() time.Time
	wait       time.Duration
	deadLetter string
}

// Option configures New.
type Option func(*options)

// WithClock sets the clock that turns the engine's times into SQS's
// relative seconds; pass the queue's quiver.WithClock.
func WithClock(now func() time.Time) Option { return func(o *options) { o.clock = now } }

// WithWaitTime sets the long-poll wait of a lane's receive, up to 20s.
// Default 20s. Zero polls without waiting.
func WithWaitTime(d time.Duration) Option { return func(o *options) { o.wait = d } }

// WithDeadLetter sends jobs that are buried, after their last attempt or
// a quiver.Discard, to the queue at url, with the error. Without it they
// are deleted.
func WithDeadLetter(url string) Option { return func(o *options) { o.deadLetter = url } }

// Driver is a quiver.Driver on SQS.
type Driver struct {
	api   API
	o     options
	urls  map[string]string
	names []string
	byURL map[string]string
	fifo  bool
}

var (
	_ quiver.Driver       = (*Driver)(nil)
	_ quiver.UniqueDriver = (*Driver)(nil)
)

// New returns a driver that sends each quiver queue named in queues to
// its SQS queue URL. queues must name quiver.DefaultQueue. It does no I/O.
func New(api API, queues map[string]string, opts ...Option) (*Driver, error) {
	if api == nil {
		return nil, errors.New("quiver/sqs: nil API")
	}
	if queues[quiver.DefaultQueue] == "" {
		return nil, fmt.Errorf("quiver/sqs: queues must map %q to a queue URL", quiver.DefaultQueue)
	}
	o := options{clock: time.Now, wait: 20 * time.Second}
	for _, fn := range opts {
		fn(&o)
	}
	if o.wait < 0 || o.wait > 20*time.Second {
		return nil, errors.New("quiver/sqs: wait time must be 0-20s")
	}
	d := &Driver{api: api, o: o, urls: maps.Clone(queues), byURL: map[string]string{}, fifo: true}
	for name, url := range queues {
		if url == "" {
			return nil, fmt.Errorf("quiver/sqs: queue %q has no URL", name)
		}
		d.byURL[url] = name
		d.fifo = d.fifo && isFIFO(url)
	}
	d.names = slices.Sorted(maps.Keys(queues))
	return d, nil
}

func isFIFO(url string) bool { return strings.HasSuffix(url, ".fifo") }

// Describe implements quiver.Describer. Unique is reported when every
// queue is FIFO.
func (d *Driver) Describe() quiver.Description {
	s := map[string]string{"queues": strings.Join(d.names, ","), "wait_time": d.o.wait.String()}
	if d.o.deadLetter != "" {
		s["dead_letter"] = d.o.deadLetter
	}
	caps := []string{}
	if d.fifo {
		caps = append(caps, "unique")
	}
	return quiver.Description{Provider: "quiver.sqs", Settings: s, Capabilities: caps}
}

func (d *Driver) url(queue string) (string, error) {
	if u, ok := d.urls[queue]; ok {
		return u, nil
	}
	return "", fmt.Errorf("quiver/sqs: no SQS queue for quiver queue %q", queue)
}

// seconds rounds d up to whole seconds within [0, limit].
func seconds(d, limit time.Duration) int32 {
	d = min(max(d, 0), limit)
	return int32(math.Ceil(d.Seconds()))
}

func (d *Driver) message(j *quiver.RawJob, base int) (string, error) {
	c := j.Clone()
	c.Attempt, c.State, c.Lease, c.StartedAt = base, quiver.JobPending, "", time.Time{}
	b, err := json.Marshal(c)
	return string(b), err
}

func (d *Driver) sendInput(url string, j *quiver.RawJob, base int, dedup string) (*awssqs.SendMessageInput, error) {
	body, err := d.message(j, base)
	if err != nil {
		return nil, err
	}
	in := &awssqs.SendMessageInput{QueueUrl: aws.String(url), MessageBody: aws.String(body)}
	if isFIFO(url) {
		group := j.UniqueKey
		if group == "" {
			group = j.ID
		}
		if dedup == "" {
			dedup = j.ID + "." + strconv.Itoa(base) + "." + quiver.NewID()[:8]
		}
		in.MessageGroupId, in.MessageDeduplicationId = aws.String(group), aws.String(dedup)
	} else {
		in.DelaySeconds = seconds(j.ScheduledAt.Sub(d.o.clock()), MaxDelay)
	}
	return in, nil
}

// Enqueue implements quiver.Driver.
func (d *Driver) Enqueue(ctx context.Context, j *quiver.RawJob) error {
	url, err := d.url(j.Queue)
	if err != nil {
		return err
	}
	in, err := d.sendInput(url, j, 0, "")
	if err != nil {
		return err
	}
	_, err = d.api.SendMessage(ctx, in)
	return err
}

// EnqueueUnique implements quiver.UniqueDriver on FIFO queues with
// UniqueKey as the deduplication ID. It cannot tell a duplicate apart.
func (d *Driver) EnqueueUnique(ctx context.Context, j *quiver.RawJob) (bool, error) {
	url, err := d.url(j.Queue)
	if err != nil {
		return false, err
	}
	if !isFIFO(url) {
		return false, quiver.ErrNoUnique
	}
	in, err := d.sendInput(url, j, 0, j.UniqueKey)
	if err != nil {
		return false, err
	}
	_, err = d.api.SendMessage(ctx, in)
	return false, err
}

// EnqueueBatch implements quiver.Driver with SendMessageBatch, ten
// messages per request.
func (d *Driver) EnqueueBatch(ctx context.Context, jobs []*quiver.RawJob) error {
	byQueue := map[string][]*quiver.RawJob{}
	var order []string
	for _, j := range jobs {
		if _, ok := byQueue[j.Queue]; !ok {
			order = append(order, j.Queue)
		}
		byQueue[j.Queue] = append(byQueue[j.Queue], j)
	}
	for _, queue := range order {
		url, err := d.url(queue)
		if err != nil {
			return err
		}
		for chunk := range slices.Chunk(byQueue[queue], MaxBatch) {
			if err := d.sendBatch(ctx, url, chunk); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *Driver) sendBatch(ctx context.Context, url string, jobs []*quiver.RawJob) error {
	in := &awssqs.SendMessageBatchInput{QueueUrl: aws.String(url)}
	for i, j := range jobs {
		one, err := d.sendInput(url, j, 0, "")
		if err != nil {
			return err
		}
		in.Entries = append(in.Entries, types.SendMessageBatchRequestEntry{
			Id: aws.String(strconv.Itoa(i)), MessageBody: one.MessageBody, DelaySeconds: one.DelaySeconds,
			MessageGroupId: one.MessageGroupId, MessageDeduplicationId: one.MessageDeduplicationId,
		})
	}
	out, err := d.api.SendMessageBatch(ctx, in)
	if err != nil {
		return err
	}
	if len(out.Failed) > 0 {
		f := out.Failed[0]
		return fmt.Errorf("quiver/sqs: %d of %d batch messages failed: %s: %s", len(out.Failed), len(jobs), aws.ToString(f.Code), aws.ToString(f.Message))
	}
	return nil
}

// maxDefers bounds how many early messages one Claim defers before it
// gives up for this poll.
const maxDefers = 10

// Claim implements quiver.Driver. It receives from the requested queues in
// turn; a lane's single queue is long-polled.
func (d *Driver) Claim(ctx context.Context, req quiver.ClaimRequest) (*quiver.RawJob, error) {
	queues := req.Queues
	if len(queues) == 0 {
		queues = d.names
	}
	visibility := seconds(req.LeaseUntil.Sub(req.Now), MaxVisibility)
	wait := int32(0)
	if len(queues) == 1 {
		wait = int32(d.o.wait.Seconds())
	}
	for _, queue := range queues {
		url, ok := d.urls[queue]
		if !ok {
			continue
		}
		for range maxDefers {
			out, err := d.api.ReceiveMessage(ctx, &awssqs.ReceiveMessageInput{
				QueueUrl: aws.String(url), MaxNumberOfMessages: 1, WaitTimeSeconds: wait, VisibilityTimeout: visibility,
				MessageSystemAttributeNames: []types.MessageSystemAttributeName{
					types.MessageSystemAttributeNameApproximateReceiveCount,
					types.MessageSystemAttributeNameApproximateFirstReceiveTimestamp,
				},
			})
			if err != nil {
				if ctx.Err() != nil {
					return nil, nil
				}
				return nil, err
			}
			if len(out.Messages) == 0 {
				break
			}
			j, err := d.decode(queue, isFIFO(url), out.Messages[0], req.Now)
			if err != nil {
				return nil, err
			}
			if !j.ScheduledAt.After(req.Now) {
				return j, nil
			}
			if err := d.requeue(ctx, url, j, j.Attempt-1, j.ScheduledAt); err != nil {
				return nil, err
			}
		}
	}
	return nil, nil
}

func (d *Driver) decode(queue string, fifo bool, m types.Message, now time.Time) (*quiver.RawJob, error) {
	var j quiver.RawJob
	if err := json.Unmarshal([]byte(aws.ToString(m.Body)), &j); err != nil {
		return nil, fmt.Errorf("quiver/sqs: message %s is not a quiver job: %w", aws.ToString(m.MessageId), err)
	}
	received, _ := strconv.Atoi(m.Attributes[string(types.MessageSystemAttributeNameApproximateReceiveCount)])
	if fifo && !j.ScheduledAt.After(now) {
		received -= fifoDeferrals(m, j.ScheduledAt)
	}
	j.Attempt += max(received, 1)
	j.Queue, j.State, j.StartedAt, j.Lease = queue, quiver.JobRunning, now, aws.ToString(m.ReceiptHandle)
	return &j, nil
}

// fifoDeferrals counts the receives of a FIFO message, due at scheduled,
// that came before it was due: each extended the visibility by at most
// MaxVisibility towards scheduled.
func fifoDeferrals(m types.Message, scheduled time.Time) int {
	ms, err := strconv.ParseInt(m.Attributes[string(types.MessageSystemAttributeNameApproximateFirstReceiveTimestamp)], 10, 64)
	if err != nil {
		return 0
	}
	early := scheduled.Sub(time.UnixMilli(ms))
	if early <= 0 {
		return 0
	}
	return int((early + MaxVisibility - 1) / MaxVisibility)
}

// requeue makes j visible again at at with base attempts used. On a
// standard queue it resends j; on FIFO it extends the delivery's
// visibility.
func (d *Driver) requeue(ctx context.Context, url string, j *quiver.RawJob, base int, at time.Time) error {
	if isFIFO(url) {
		return d.visibility(ctx, url, j, seconds(at.Sub(d.o.clock()), MaxVisibility))
	}
	return d.resend(ctx, url, j, base, at)
}

// resend sends a fresh copy of j due at at with base attempts used, and
// deletes the delivery.
func (d *Driver) resend(ctx context.Context, url string, j *quiver.RawJob, base int, at time.Time) error {
	if err := d.visibility(ctx, url, j, seconds(MaxDelay, MaxVisibility)); err != nil {
		return err
	}
	c := j.Clone()
	c.ScheduledAt = at
	in, err := d.sendInput(url, c, base, "")
	if err != nil {
		return err
	}
	if _, err := d.api.SendMessage(ctx, in); err != nil {
		return err
	}
	return d.remove(ctx, url, j)
}

// stale reports whether err says the receipt handle is no longer the
// message's current one.
func stale(err error) bool {
	var api smithy.APIError
	if !errors.As(err, &api) {
		return false
	}
	switch api.ErrorCode() {
	case "ReceiptHandleIsInvalid", "MessageNotInflight", "InvalidParameterValue":
		return true
	}
	return false
}

var errStale = errors.New("quiver/sqs: stale delivery")

func (d *Driver) visibility(ctx context.Context, url string, j *quiver.RawJob, secs int32) error {
	_, err := d.api.ChangeMessageVisibility(ctx, &awssqs.ChangeMessageVisibilityInput{
		QueueUrl: aws.String(url), ReceiptHandle: aws.String(j.Lease), VisibilityTimeout: secs,
	})
	if stale(err) {
		return errStale
	}
	return err
}

func (d *Driver) remove(ctx context.Context, url string, j *quiver.RawJob) error {
	_, err := d.api.DeleteMessage(ctx, &awssqs.DeleteMessageInput{QueueUrl: aws.String(url), ReceiptHandle: aws.String(j.Lease)})
	if stale(err) {
		return nil
	}
	return err
}

func ignoreStale(err error) error {
	if errors.Is(err, errStale) {
		return nil
	}
	return err
}

// Ack implements quiver.Driver.
func (d *Driver) Ack(ctx context.Context, j *quiver.RawJob, _ time.Time) error {
	url, err := d.url(j.Queue)
	if err != nil {
		return err
	}
	return d.remove(ctx, url, j)
}

// Retry implements quiver.Driver by hiding the message until at, at most
// 12 hours away.
func (d *Driver) Retry(ctx context.Context, j *quiver.RawJob, at time.Time, _ string) error {
	url, err := d.url(j.Queue)
	if err != nil {
		return err
	}
	return ignoreStale(d.visibility(ctx, url, j, seconds(at.Sub(d.o.clock()), MaxVisibility)))
}

// Snooze implements quiver.Driver.
func (d *Driver) Snooze(ctx context.Context, j *quiver.RawJob, at time.Time) error {
	url, err := d.url(j.Queue)
	if err != nil {
		return err
	}
	return ignoreStale(d.resend(ctx, url, j, j.Attempt-1, at))
}

// Bury implements quiver.Driver.
func (d *Driver) Bury(ctx context.Context, j *quiver.RawJob, now time.Time, reason string) error {
	url, err := d.url(j.Queue)
	if err != nil {
		return err
	}
	if d.o.deadLetter != "" {
		if err := d.visibility(ctx, url, j, seconds(MaxDelay, MaxVisibility)); err != nil {
			return ignoreStale(err)
		}
		c := j.Clone()
		c.State, c.Error, c.CompletedAt, c.Lease = quiver.JobFailed, reason, now, ""
		body, err := json.Marshal(c)
		if err != nil {
			return err
		}
		in := &awssqs.SendMessageInput{QueueUrl: aws.String(d.o.deadLetter), MessageBody: aws.String(string(body))}
		if isFIFO(d.o.deadLetter) {
			in.MessageGroupId, in.MessageDeduplicationId = aws.String(j.ID), aws.String(j.ID+".dead")
		}
		if _, err := d.api.SendMessage(ctx, in); err != nil {
			return err
		}
	}
	return d.remove(ctx, url, j)
}

// ExtendLease implements quiver.Driver.
func (d *Driver) ExtendLease(ctx context.Context, j *quiver.RawJob, until time.Time) error {
	url, err := d.url(j.Queue)
	if err != nil {
		return err
	}
	return ignoreStale(d.visibility(ctx, url, j, seconds(until.Sub(d.o.clock()), MaxVisibility)))
}

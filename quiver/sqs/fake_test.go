package sqs_test

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awssqs "github.com/aws/aws-sdk-go-v2/service/sqs"
)

// fakeSQS is an in-memory SQS speaking the AWS JSON 1.0 protocol the SDK
// uses, on a clock the test controls. It models delays (at most 15
// minutes), visibility (at most 12 hours), receive counts, receipt handles
// that change on every receive, first-receive timestamps, FIFO deduplication (5 minutes) and message
// groups, and the MD5 checksums the SDK verifies.
type fakeSQS struct {
	t     *testing.T
	clock func() time.Time
	srv   *httptest.Server

	mu       sync.Mutex
	queues   map[string]*fakeQueue
	receipts map[string]bool
	seq      int
	calls    map[string]int
}

type fakeQueue struct {
	fifo  bool
	msgs  []*fakeMsg
	dedup map[string]fakeDedup
}

type fakeDedup struct {
	id string
	at time.Time
}

type fakeMsg struct {
	id, body, group string
	visibleAt       time.Time
	firstReceived   time.Time
	receipt         string
	received        int
}

func newFakeSQS(t *testing.T, clock func() time.Time, names ...string) *fakeSQS {
	f := &fakeSQS{t: t, clock: clock, queues: map[string]*fakeQueue{}, receipts: map[string]bool{}, calls: map[string]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	for _, n := range names {
		f.queues[f.url(n)] = &fakeQueue{fifo: strings.HasSuffix(n, ".fifo"), dedup: map[string]fakeDedup{}}
	}
	return f
}

func (f *fakeSQS) url(name string) string { return f.srv.URL + "/123456789012/" + name }

func (f *fakeSQS) client() *awssqs.Client {
	return awssqs.New(awssqs.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(f.srv.URL), Credentials: aws.AnonymousCredentials{},
		RetryMaxAttempts: 1,
	})
}

func (f *fakeSQS) count(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[op]
}

// bodies returns the bodies of the messages in a queue.
func (f *fakeSQS) bodies(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, m := range f.queues[f.url(name)].msgs {
		out = append(out, m.body)
	}
	return out
}

func md5hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

type apiError struct{ code, msg string }

func (e apiError) Error() string { return e.code + ": " + e.msg }

func (f *fakeSQS) serve(w http.ResponseWriter, r *http.Request) {
	op := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "AmazonSQS.")
	var in map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		if r.Context().Err() == nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			f.t.Errorf("fake sqs: %s: bad body: %v", op, err)
		}
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	str := func(k string) string {
		var s string
		json.Unmarshal(in[k], &s)
		return s
	}
	num := func(k string) int {
		var n int
		json.Unmarshal(in[k], &n)
		return n
	}
	f.mu.Lock()
	f.calls[op]++
	f.mu.Unlock()
	var out any
	var err error
	switch op {
	case "SendMessage":
		out, err = f.send(str("QueueUrl"), str("MessageBody"), num("DelaySeconds"), str("MessageGroupId"), str("MessageDeduplicationId"))
	case "SendMessageBatch":
		var entries []struct {
			Id, MessageBody, MessageGroupId, MessageDeduplicationId string
			DelaySeconds                                            int
		}
		json.Unmarshal(in["Entries"], &entries)
		if len(entries) == 0 || len(entries) > 10 {
			err = apiError{"TooManyEntriesInBatchRequest", strconv.Itoa(len(entries))}
			break
		}
		var ok []map[string]string
		for _, e := range entries {
			res, serr := f.send(str("QueueUrl"), e.MessageBody, e.DelaySeconds, e.MessageGroupId, e.MessageDeduplicationId)
			if serr != nil {
				err = serr
				break
			}
			res["Id"] = e.Id
			ok = append(ok, res)
		}
		out = map[string]any{"Successful": ok, "Failed": []any{}}
	case "ReceiveMessage":
		out, err = f.receive(r.Context(), str("QueueUrl"), num("VisibilityTimeout"), num("WaitTimeSeconds"))
	case "DeleteMessage":
		err = f.delete(str("QueueUrl"), str("ReceiptHandle"))
		out = map[string]any{}
	case "ChangeMessageVisibility":
		err = f.changeVisibility(str("QueueUrl"), str("ReceiptHandle"), num("VisibilityTimeout"))
		out = map[string]any{}
	default:
		err = apiError{"UnsupportedOperation", op}
	}
	w.Header().Set("Content-Type", "application/x-amz-json-1.0")
	if err != nil {
		e, ok := err.(apiError)
		if !ok {
			e = apiError{"InternalError", err.Error()}
		}
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"__type": e.code, "message": e.msg})
		return
	}
	json.NewEncoder(w).Encode(out)
}

func (f *fakeSQS) queue(url string) (*fakeQueue, error) {
	q, ok := f.queues[url]
	if !ok {
		return nil, apiError{"QueueDoesNotExist", url}
	}
	return q, nil
}

func (f *fakeSQS) send(url, body string, delay int, group, dedup string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q, err := f.queue(url)
	if err != nil {
		return nil, err
	}
	now := f.clock()
	switch {
	case delay < 0 || delay > 900:
		return nil, apiError{"InvalidParameterValue", "DelaySeconds must be 0-900"}
	case q.fifo && (group == "" || dedup == ""):
		return nil, apiError{"MissingParameter", "FIFO queues need MessageGroupId and MessageDeduplicationId"}
	case q.fifo && delay != 0:
		return nil, apiError{"InvalidParameterValue", "FIFO queues do not support per-message delays"}
	case !q.fifo && group != "":
		return nil, apiError{"InvalidParameterValue", "MessageGroupId is for FIFO queues"}
	}
	if d, ok := q.dedup[dedup]; q.fifo && ok && now.Sub(d.at) < 5*time.Minute {
		return map[string]string{"MessageId": d.id, "MD5OfMessageBody": md5hex(body)}, nil
	}
	f.seq++
	id := fmt.Sprintf("msg-%d", f.seq)
	q.msgs = append(q.msgs, &fakeMsg{id: id, body: body, group: group, visibleAt: now.Add(time.Duration(delay) * time.Second)})
	if q.fifo {
		q.dedup[dedup] = fakeDedup{id, now}
	}
	return map[string]string{"MessageId": id, "MD5OfMessageBody": md5hex(body)}, nil
}

func (f *fakeSQS) receive(ctx context.Context, url string, visibility, wait int) (any, error) {
	deadline := time.Now().Add(time.Duration(wait) * time.Second)
	for {
		msg, err := f.receiveOne(url, visibility)
		if err != nil || msg != nil || time.Now().After(deadline) || ctx.Err() != nil {
			msgs := []any{}
			if msg != nil {
				msgs = append(msgs, msg)
			}
			return map[string]any{"Messages": msgs}, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *fakeSQS) receiveOne(url string, visibility int) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q, err := f.queue(url)
	if err != nil {
		return nil, err
	}
	if visibility < 0 || visibility > 43200 {
		return nil, apiError{"InvalidParameterValue", "VisibilityTimeout must be 0-43200"}
	}
	if visibility == 0 {
		visibility = 30
	}
	now := f.clock()
	busy := map[string]bool{}
	for _, m := range q.msgs {
		if q.fifo && busy[m.group] {
			continue
		}
		if m.visibleAt.After(now) {
			if q.fifo && m.received > 0 {
				busy[m.group] = true
			}
			continue
		}
		f.seq++
		m.received++
		if m.received == 1 {
			m.firstReceived = now
		}
		m.receipt = fmt.Sprintf("rh-%s-%d", m.id, f.seq)
		f.receipts[m.receipt] = true
		m.visibleAt = now.Add(time.Duration(visibility) * time.Second)
		return map[string]any{
			"MessageId": m.id, "ReceiptHandle": m.receipt, "Body": m.body, "MD5OfBody": md5hex(m.body),
			"Attributes": map[string]string{
				"ApproximateReceiveCount":          strconv.Itoa(m.received),
				"ApproximateFirstReceiveTimestamp": strconv.FormatInt(m.firstReceived.UnixMilli(), 10),
			},
		}, nil
	}
	return nil, nil
}

func (f *fakeSQS) find(q *fakeQueue, receipt string) (int, error) {
	for i, m := range q.msgs {
		if m.receipt == receipt {
			return i, nil
		}
	}
	if f.receipts[receipt] {
		return -1, nil
	}
	return -1, apiError{"ReceiptHandleIsInvalid", receipt}
}

// delete removes the message whose current receipt is receipt. Like SQS
// it accepts an outdated receipt without deleting anything.
func (f *fakeSQS) delete(url, receipt string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	q, err := f.queue(url)
	if err != nil {
		return err
	}
	i, err := f.find(q, receipt)
	if err != nil || i < 0 {
		return err
	}
	q.msgs = append(q.msgs[:i], q.msgs[i+1:]...)
	return nil
}

func (f *fakeSQS) changeVisibility(url, receipt string, visibility int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	q, err := f.queue(url)
	if err != nil {
		return err
	}
	if visibility < 0 || visibility > 43200 {
		return apiError{"InvalidParameterValue", "VisibilityTimeout must be 0-43200"}
	}
	i, err := f.find(q, receipt)
	if err != nil {
		return err
	}
	now := f.clock()
	if i < 0 || !q.msgs[i].visibleAt.After(now) {
		return apiError{"MessageNotInflight", receipt}
	}
	q.msgs[i].visibleAt = now.Add(time.Duration(visibility) * time.Second)
	return nil
}

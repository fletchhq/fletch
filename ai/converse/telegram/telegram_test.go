package telegram_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/agent"
	"github.com/fletchhq/fletch/ai/aitest"
	"github.com/fletchhq/fletch/ai/converse"
	"github.com/fletchhq/fletch/ai/converse/conversetest"
	"github.com/fletchhq/fletch/ai/converse/telegram"
	"github.com/fletchhq/fletch/quiver"
)

const token = "123:SECRETTOKEN"

type botAPI struct {
	mu    sync.Mutex
	calls []call
	limit bool
}

type call struct {
	Method string
	Body   map[string]any
}

func (b *botAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/file/bot"+token+"/") {
		_, _ = w.Write([]byte("PDFDATA"))
		return
	}
	method := strings.TrimPrefix(r.URL.Path, "/bot"+token+"/")
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	b.mu.Lock()
	b.calls = append(b.calls, call{method, body})
	limit := b.limit
	b.mu.Unlock()
	if limit {
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"parameters":{"retry_after":3}}`))
		return
	}
	switch method {
	case "sendMessage":
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":900}}`))
	case "getFile":
		_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"documents/file_1.pdf"}}`))
	default:
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	}
}

func (b *botAPI) of(method string) []call {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []call
	for _, c := range b.calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

func setup(t *testing.T) (*telegram.Connector, *botAPI) {
	t.Helper()
	api := &botAPI{}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	return telegram.New(telegram.Config{Token: token, SecretToken: "hook-secret", BotUsername: "acme_bot", APIBase: srv.URL, HTTPClient: srv.Client()}), api
}

type sink struct {
	in  []*converse.Incoming
	act []*converse.Action
	err error
}

func (s *sink) Receive(_ context.Context, in *converse.Incoming) error {
	s.in = append(s.in, in)
	return nil
}

func (s *sink) Decide(_ context.Context, a *converse.Action) error {
	s.act = append(s.act, a)
	return s.err
}

func post(h http.Handler, secret, body string) int {
	r := httptest.NewRequest("POST", "/converse/telegram", strings.NewReader(body))
	if secret != "" {
		r.Header.Set("X-Telegram-Bot-Api-Secret-Token", secret)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

func TestUpdates(t *testing.T) {
	c, _ := setup(t)
	s := &sink{}
	h := c.Webhook(s)
	private := `{"message":{"message_id":5,"from":{"id":77,"username":"ann"},"chat":{"id":77,"type":"private"},"text":"hello","document":{"file_id":"F1","file_name":"a.pdf","mime_type":"application/pdf","file_size":7}}}`
	if code := post(h, "", private); code != 401 {
		t.Errorf("no secret = %d", code)
	}
	if code := post(h, "hook-secreT", private); code != 401 {
		t.Errorf("wrong secret = %d", code)
	}
	for _, u := range []string{
		private,
		`{"message":{"message_id":6,"message_thread_id":3,"from":{"id":78},"chat":{"id":-100,"type":"supergroup"},"text":"@Acme_Bot status?"}}`,
		`{"message":{"message_id":7,"from":{"id":78},"chat":{"id":-100,"type":"supergroup"},"text":"just chatting"}}`,
		`{"message":{"message_id":8,"from":{"id":78},"chat":{"id":-100,"type":"supergroup"},"text":"yes","reply_to_message":{"from":{"username":"acme_bot"}}}}`,
		`{"message":{"message_id":9,"from":{"id":99,"is_bot":true},"chat":{"id":77,"type":"private"},"text":"bot"}}`,
	} {
		if code := post(h, "hook-secret", u); code != 200 {
			t.Fatalf("update = %d", code)
		}
	}
	if len(s.in) != 3 {
		t.Fatalf("incoming = %+v", s.in)
	}
	if in := s.in[0]; in.ID != "77:5" || in.Ref.Channel != "77" || in.Ref.Thread != "" || in.User != "77" || in.Text != "hello" || len(in.Files) != 1 || in.Files[0].ID != "F1" {
		t.Errorf("private = %+v", in)
	}
	if in := s.in[1]; in.Ref.Channel != "-100" || in.Ref.Thread != "3" || in.Text != "status?" {
		t.Errorf("group mention = %+v", in)
	}
	if in := s.in[2]; in.ID != "-100:8" || in.Text != "yes" {
		t.Errorf("reply = %+v", in)
	}
}

func TestCallbacks(t *testing.T) {
	c, api := setup(t)
	s := &sink{}
	h := c.Webhook(s)
	cb := func(data string) string {
		return `{"callback_query":{"id":"q1","from":{"id":77},"data":"` + data + `","message":{"message_id":900,"message_thread_id":3,"chat":{"id":-100,"type":"supergroup"}}}}`
	}
	post(h, "hook-secret", cb("cv:a:abc123abc123"))
	s.err = converse.ErrUnknownApproval
	post(h, "hook-secret", cb("cv:r:abc123abc123"))
	post(h, "hook-secret", cb("other"))
	if len(s.act) != 2 {
		t.Fatalf("actions = %+v", s.act)
	}
	if a := s.act[0]; a.Decision != converse.Approve || a.Approval != "abc123abc123" || a.User != "77" || a.Ref.Channel != "-100" || a.Ref.Thread != "3" || a.Ref.ID != "900" {
		t.Errorf("approve = %+v", a)
	}
	if a := s.act[1]; a.Decision != converse.Reject {
		t.Errorf("reject = %+v", a)
	}
	answers := api.of("answerCallbackQuery")
	if len(answers) != 3 || answers[0].Body["text"] != "Recorded." || !strings.Contains(answers[1].Body["text"].(string), "no pending approval") || answers[2].Body["text"] != "Unknown button." {
		t.Errorf("answers = %+v", answers)
	}
}

func TestBotAPI(t *testing.T) {
	c, api := setup(t)
	ctx := context.Background()
	to := converse.Address{Platform: "telegram", Channel: "-100", Thread: "3"}
	ref, err := c.Send(ctx, to, converse.Outgoing{Text: "hi"})
	if err != nil || ref.ID != "900" {
		t.Fatalf("send = %+v %v", ref, err)
	}
	if m := api.of("sendMessage")[0].Body; m["chat_id"] != float64(-100) || m["message_thread_id"] != float64(3) || m["text"] != "hi" {
		t.Errorf("sendMessage = %v", m)
	}
	if _, err := c.SendApproval(ctx, to, converse.ApprovalPrompt{Ref: "abc123abc123", Tool: "pay", Args: json.RawMessage(`{"amount":5}`)}); err != nil {
		t.Fatal(err)
	}
	kb, _ := json.Marshal(api.of("sendMessage")[1].Body["reply_markup"])
	if string(kb) != `{"inline_keyboard":[[{"callback_data":"cv:a:abc123abc123","text":"Approve"},{"callback_data":"cv:r:abc123abc123","text":"Reject"}]]}` {
		t.Errorf("keyboard = %s", kb)
	}
	_ = c.Edit(ctx, ref, converse.Outgoing{Text: "Approved"})
	_ = c.React(ctx, converse.MessageRef{Address: to, ID: "5"}, converse.ReactSeen)
	_ = c.Typing(ctx, to)
	if e := api.of("editMessageText"); len(e) != 1 || e[0].Body["message_id"] != float64(900) {
		t.Errorf("edit = %+v", e)
	}
	if r := api.of("setMessageReaction"); len(r) != 1 {
		t.Errorf("reaction = %+v", r)
	}
	if ty := api.of("sendChatAction"); len(ty) != 1 || ty[0].Body["action"] != "typing" {
		t.Errorf("typing = %+v", ty)
	}
	b, mime, err := c.Download(ctx, converse.File{ID: "F1", MIMEType: "application/pdf"})
	if err != nil || string(b) != "PDFDATA" || mime != "application/pdf" {
		t.Errorf("download = %q %q %v", b, mime, err)
	}

	api.limit = true
	_, err = c.Send(ctx, to, converse.Outgoing{Text: "x"})
	var rl *converse.RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != 3*time.Second {
		t.Errorf("rate limit = %v", err)
	}
	api.limit = false
	dead := telegram.New(telegram.Config{Token: token, SecretToken: "s", APIBase: "http://127.0.0.1:1"})
	if _, err := dead.Send(ctx, to, converse.Outgoing{Text: "x"}); err == nil || strings.Contains(err.Error(), "SECRETTOKEN") {
		t.Errorf("transport error leaks the token: %v", err)
	}
}

func TestTelegramBotApproval(t *testing.T) {
	c, api := setup(t)
	paid := 0
	pay := ai.NewTool("pay", "Pay.", func(_ context.Context, in struct {
		Amount int `json:"amount"`
	}) (string, error) {
		paid = in.Amount
		return "ok", nil
	}, ai.RequireApproval())
	a, _ := agent.New("assistant", aitest.NewModel(aitest.CallTool("pay", `{"amount":4}`), aitest.Text("Paid.")), agent.WithStore(agent.MemoryStore()), agent.WithTools(pay))
	q := quiver.Memory()
	bot, err := converse.New("support", converse.Agent(a), converse.Connect(c), converse.WithQueue(q), converse.WithStore(converse.MemoryLinks()))
	if err != nil {
		t.Fatal(err)
	}
	h := bot.Handler("telegram")
	post(h, "hook-secret", `{"message":{"message_id":5,"from":{"id":77},"chat":{"id":77,"type":"private"},"text":"pay 4"}}`)
	conversetest.Drain(t, q)
	sent := api.of("sendMessage")
	if len(sent) != 1 || sent[0].Body["reply_markup"] == nil {
		t.Fatalf("sent = %+v", sent)
	}
	data := sent[0].Body["reply_markup"].(map[string]any)["inline_keyboard"].([]any)[0].([]any)[0].(map[string]any)["callback_data"].(string)
	post(h, "hook-secret", `{"callback_query":{"id":"q1","from":{"id":77},"data":"`+data+`","message":{"message_id":900,"chat":{"id":77,"type":"private"}}}}`)
	conversetest.Drain(t, q)
	if paid != 4 {
		t.Errorf("paid = %d", paid)
	}
	if sent := api.of("sendMessage"); len(sent) != 2 || sent[1].Body["text"] != "Paid." {
		t.Errorf("reply = %+v", sent)
	}
	if r := api.of("setMessageReaction"); len(r) != 1 {
		t.Errorf("reactions = %+v", r)
	}
}

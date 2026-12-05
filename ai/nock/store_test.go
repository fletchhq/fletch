package ainock_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/agent"
	"github.com/fletchhq/fletch/ai/aitest"
	ainock "github.com/fletchhq/fletch/ai/nock"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/diff"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// openSQLite opens a SQLite file with the settings nock/sqlite uses.
func openSQLite(t *testing.T, path string) *nock.Database {
	t.Helper()
	sdb, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_txlock=immediate&_time_format=sqlite")
	if err != nil {
		t.Fatal(err)
	}
	return nock.Wrap(sdb, nock.SQLite)
}

// backend opens new connections to one test database whose tables exist.
type backend struct {
	name string
	open func(t *testing.T) *nock.Database
}

// backends is SQLite, always, and Postgres when FLETCH_TEST_POSTGRES_URL is
// set; each test gets a database of its own.
func backends(t *testing.T) []backend {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ai.db")
	out := []backend{{"sqlite", func(t *testing.T) *nock.Database {
		t.Helper()
		db := openSQLite(t, path)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}}}
	if base := os.Getenv("FLETCH_TEST_POSTGRES_URL"); base != "" {
		dsn := postgresDB(t, base)
		out = append(out, backend{"postgres", func(t *testing.T) *nock.Database {
			t.Helper()
			sdb, err := sql.Open("pgx", dsn)
			if err != nil {
				t.Fatal(err)
			}
			db := nock.Wrap(sdb, nock.Postgres)
			t.Cleanup(func() { _ = db.Close() })
			return db
		}})
	}
	for _, b := range out {
		if err := ainock.CreateTables(context.Background(), b.open(t)); err != nil {
			t.Fatalf("%s: %v", b.name, err)
		}
	}
	return out
}

// postgresDB creates a database of its own on base and drops it when the
// test ends.
func postgresDB(t *testing.T, base string) string {
	t.Helper()
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "ainock_" + hex.EncodeToString(b)
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)")
		_ = admin.Close()
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

// jsonEqual compares JSON by value: Postgres JSONB does not keep the
// original spacing.
func jsonEqual(got json.RawMessage, want string) bool {
	var a, b any
	return json.Unmarshal(got, &a) == nil && json.Unmarshal([]byte(want), &b) == nil && reflect.DeepEqual(a, b)
}

type payFixture struct {
	calls atomic.Int64
	amt   atomic.Int64
}

func (f *payFixture) tool() ai.Tool {
	return ai.NewTool("pay", "", func(_ context.Context, in struct {
		Amount int `json:"amount"`
	}) (string, error) {
		f.calls.Add(1)
		f.amt.Store(int64(in.Amount))
		return "paid", nil
	}, ai.RequireApproval())
}

// TestApprovalSurvivesRestart: a turn pauses for approval in one process,
// the database file is closed, and a second process (new connection, new
// store, new agent) decides and resumes it.
func TestApprovalSurvivesRestart(t *testing.T) {
	for _, b := range backends(t) {
		t.Run(b.name, func(t *testing.T) { testApprovalSurvivesRestart(t, b) })
	}
}

func testApprovalSurvivesRestart(t *testing.T, b backend) {
	t.Helper()
	ctx := context.Background()
	var f payFixture

	db1 := b.open(t)
	a1, err := agent.New("assistant", aitest.NewModel(aitest.Text("Checking."), aitest.CallTool("pay", `{"amount":7}`)), agent.WithStore(ainock.Store(db1)), agent.WithTools(f.tool()))
	if err != nil {
		t.Fatal(err)
	}
	res, err := a1.Run(ctx, "th_1", ai.User("pay 7"))
	if err != nil || res.Status != agent.StatusAwaitingApproval || len(res.Approvals) != 1 {
		t.Fatalf("run = %+v, %v", res, err)
	}
	approvalID, turn := res.Approvals[0].ID, res.Turn
	if err := db1.Close(); err != nil {
		t.Fatal(err)
	}

	store := ainock.Store(b.open(t))
	pending, err := store.PendingApprovals(ctx, "th_1")
	if err != nil || len(pending) != 1 || pending[0].ID != approvalID || !jsonEqual(pending[0].Args, `{"amount":7}`) {
		t.Fatalf("pending after reopen = %+v, %v", pending, err)
	}
	m2 := aitest.NewModel(aitest.Text("Paid 6."))
	a2, err := agent.New("assistant", m2, agent.WithStore(store), agent.WithTools(f.tool()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a2.Resolve(ctx, approvalID, agent.Edit(json.RawMessage(`{"amount":6}`)).By("user_2")); err != nil {
		t.Fatal(err)
	}
	out, err := a2.Resume(ctx, turn)
	if err != nil || out.Status != agent.StatusCompleted || out.Response.Text() != "Paid 6." {
		t.Fatalf("resume = %+v, %v", out, err)
	}
	if f.calls.Load() != 1 || f.amt.Load() != 6 {
		t.Fatalf("pay ran %d times with %d", f.calls.Load(), f.amt.Load())
	}
	msgs, err := store.Messages(ctx, "th_1", agent.Page{})
	if err != nil || len(msgs) != 4 {
		t.Fatalf("messages = %d, %v", len(msgs), err)
	}
	if msgs[1].Message.ToolCalls()[0].Name != "pay" || msgs[2].Message.Role != ai.RoleTool || msgs[3].Message.Text() != "Paid 6." {
		t.Fatalf("thread = %+v", msgs)
	}
	ap, _ := store.Approval(ctx, approvalID)
	if ap.Status != agent.ApprovalApproved || ap.Actor != "user_2" || !jsonEqual(ap.EditedArgs, `{"amount":6}`) || ap.ResolvedAt.IsZero() {
		t.Fatalf("approval = %+v", ap)
	}
	var kinds []string
	var last int64
	for e, err := range store.Events(ctx, turn, 0) {
		if err != nil {
			t.Fatal(err)
		}
		if e.Seq != last+1 {
			t.Fatalf("event %d after %d", e.Seq, last)
		}
		last = e.Seq
		switch e.Event.(type) {
		case ai.ApprovalRequested:
			kinds = append(kinds, "approval")
		case ai.ToolResult:
			kinds = append(kinds, "result")
		case ai.Finish:
			kinds = append(kinds, "finish")
		}
	}
	if got := strings.Join(kinds, ","); got != "approval,finish,result,finish" {
		t.Fatalf("logged events = %s", got)
	}
	tr, _ := store.Turn(ctx, turn)
	if tr.Status != agent.StatusCompleted || tr.Step != 2 || tr.Usage.Input != 20 {
		t.Fatalf("turn = %+v", tr)
	}
}

func TestSaveTurnVersionCheck(t *testing.T) {
	for _, b := range backends(t) {
		t.Run(b.name, func(t *testing.T) { testSaveTurnVersionCheck(t, b) })
	}
}

func testSaveTurnVersionCheck(t *testing.T, b backend) {
	t.Helper()
	ctx := context.Background()
	s := ainock.Store(b.open(t))
	if err := s.CreateThread(ctx, &agent.Thread{ID: "th", Agent: "a", Meta: map[string]string{"user": "u1"}}); err != nil {
		t.Fatal(err)
	}
	th, err := s.Thread(ctx, "th")
	if err != nil || th.Meta["user"] != "u1" || th.CreatedAt.IsZero() {
		t.Fatalf("thread = %+v, %v", th, err)
	}
	turn := &agent.Turn{ID: "t1", ThreadID: "th", Agent: "a", Status: agent.StatusQueued}
	if err := s.SaveTurn(ctx, turn); err != nil || turn.Version != 1 {
		t.Fatalf("insert: %v, version %d", err, turn.Version)
	}
	if err := s.SaveTurn(ctx, &agent.Turn{ID: "t1", ThreadID: "th", Agent: "a"}); !errors.Is(err, agent.ErrConflict) {
		t.Fatalf("second insert: %v", err)
	}
	stale := *turn
	turn.Status = agent.StatusRunning
	if err := s.SaveTurn(ctx, turn); err != nil || turn.Version != 2 {
		t.Fatalf("update: %v, version %d", err, turn.Version)
	}
	stale.Status = agent.StatusFailed
	if err := s.SaveTurn(ctx, &stale); !errors.Is(err, agent.ErrConflict) {
		t.Fatalf("stale update: %v", err)
	}
	got, _ := s.Turn(ctx, "t1")
	if got.Status != agent.StatusRunning || got.Version != 2 {
		t.Fatalf("turn = %+v", got)
	}
	if _, err := s.Turn(ctx, "nope"); !errors.Is(err, agent.ErrNotFound) {
		t.Fatalf("unknown turn: %v", err)
	}
	if err := s.AppendMessages(ctx, "nope", "t1", agent.StoredMessage{Message: ai.User("x")}); !errors.Is(err, agent.ErrNotFound) {
		t.Fatalf("append to unknown thread: %v", err)
	}
	if err := s.AppendEvent(ctx, "t1", 1, ai.TextDelta{Text: "a"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendEvent(ctx, "t1", 1, ai.TextDelta{Text: "b"}); !errors.Is(err, agent.ErrConflict) {
		t.Fatalf("duplicate event: %v", err)
	}
	if err := s.AppendMessages(ctx, "th", "t1", agent.StoredMessage{Message: ai.User("1")}, agent.StoredMessage{Message: ai.User("2")}, agent.StoredMessage{Message: ai.User("3")}); err != nil {
		t.Fatal(err)
	}
	page, err := s.Messages(ctx, "th", agent.Page{After: 1, Limit: 1})
	if err != nil || len(page) != 1 || page[0].Seq != 2 || page[0].Message.Text() != "2" || page[0].Turn != "t1" {
		t.Fatalf("page = %+v, %v", page, err)
	}
}

// TestConcurrentResolversOneWins: on one database, through separate
// connection pools, exactly one of two racing decisions is recorded.
func TestConcurrentResolversOneWins(t *testing.T) {
	for _, b := range backends(t) {
		t.Run(b.name, func(t *testing.T) { testConcurrentResolversOneWins(t, b) })
	}
}

func testConcurrentResolversOneWins(t *testing.T, b backend) {
	t.Helper()
	ctx := context.Background()
	s := ainock.Store(b.open(t))
	_ = s.CreateThread(ctx, &agent.Thread{ID: "th", Agent: "a"})
	turn := &agent.Turn{ID: "t1", ThreadID: "th", Agent: "a", Status: agent.StatusAwaitingApproval, Approvals: []agent.Approval{{ID: "t1:c1", CallID: "c1", Tool: "pay", Args: json.RawMessage(`{}`)}}}
	if err := s.SaveTurn(ctx, turn); err != nil {
		t.Fatal(err)
	}
	other := ainock.Store(b.open(t))
	var wins, lost atomic.Int64
	var wg sync.WaitGroup
	for i, st := range []*ainock.ThreadStore{s, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d := agent.Approve()
			if i == 1 {
				d = agent.Reject("no")
			}
			_, err := agent.Resolve(ctx, st, "t1:c1", d)
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, agent.ErrAlreadyResolved):
				lost.Add(1)
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 || lost.Load() != 1 {
		t.Fatalf("wins %d, lost %d", wins.Load(), lost.Load())
	}
	if _, err := s.ResolveApproval(ctx, "nope", agent.Approve()); !errors.Is(err, agent.ErrNotFound) {
		t.Fatalf("unknown approval: %v", err)
	}
}

// TestSchemaParsesForGenerate: the shipped schema.go is what `fletch db
// generate` reads, and it yields the tables Store uses.
func TestSchemaParsesForGenerate(t *testing.T) {
	specs, _, err := diff.ParseSource("schema.go", ainock.SchemaSource, "modules/assistant")
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != len(ainock.Tables) {
		t.Fatalf("parsed %d tables, declared %d", len(specs), len(ainock.Tables))
	}
	for i, spec := range specs {
		want := ainock.Tables[i].Spec()
		got, _ := json.Marshal(spec.Columns)
		exp, _ := json.Marshal(want.Columns)
		if spec.Name != want.Name || string(got) != string(exp) {
			t.Errorf("table %s parses as %s", want.Name, got)
		}
	}
	for _, d := range []nock.Dialect{nock.SQLite, nock.Postgres} {
		up, down, err := ainock.SQL(d)
		if err != nil || !strings.Contains(up, `CREATE TABLE "ai_approvals"`) || !strings.Contains(down, `DROP TABLE`) {
			t.Fatalf("%s DDL: %v\n%s", d, err, up)
		}
	}
}

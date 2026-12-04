package admin

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth/rbac"
)

type thing struct {
	ID   int64
	Name string
}

type thingRepo struct{}

func (thingRepo) List(_ context.Context, q ListQuery) (Page[thing], error) {
	return NewPage([]thing{{1, "Anchor"}}, q, 1), nil
}

func (thingRepo) Find(_ context.Context, id int64) (thing, error) {
	if id != 1 {
		return thing{}, ErrNotFound
	}
	return thing{1, "Anchor"}, nil
}

func TestConcurrentSubmitsOfOneRunExecuteOnce(t *testing.T) {
	var calls atomic.Int32
	ping := Action[thing, int64, struct{}]("ping", "Ping").
		Run(func(context.Context, []*thing, struct{}, RunInfo) (Result, error) {
			calls.Add(1)
			time.Sleep(20 * time.Millisecond)
			return Toast("pinged"), nil
		})
	res := NewResource("things", thingRepo{}, Labels("Thing", "Things"), Kind("thing")).
		Key(func(x *thing) int64 { return x.ID }).
		Title(func(x *thing) string { return x.Name }).
		Fields(Text("name", Get(func(x *thing) string { return x.Name }))).
		Actions(ping)
	pol, err := rbac.NewPolicy(rbac.Role{Name: "admin", Permissions: []rbac.Permission{"*"}})
	if err != nil {
		t.Fatal(err)
	}
	p := New("admin", WithPolicy(pol), WithState(MemoryState()))
	if err := p.Register(res); err != nil {
		t.Fatal(err)
	}
	rt := p.bySlug["things"]
	ctx := rbac.WithSubject(context.Background(), rbac.Subject{ID: "ada", Roles: []string{"admin"}})

	for i := range 20 {
		calls.Store(0)
		first, err := rt.openAction(ctx, "ping", actionTarget{row: "1"})
		if err != nil {
			t.Fatal(err)
		}
		second, err := rt.openAction(ctx, "ping", actionTarget{row: "1"})
		if err != nil {
			t.Fatal(err)
		}
		second.run = first.run
		var wg sync.WaitGroup
		outs := make([]actionOutcome, 2)
		errs := make([]error, 2)
		for j, st := range []*actionState{first, second} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				outs[j], errs[j] = st.submit(ctx, st)
			}()
		}
		wg.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("round %d: submit errors %v, %v", i, errs[0], errs[1])
		}
		if n := calls.Load(); n != 1 {
			t.Fatalf("round %d: the run executed %d times, want 1", i, n)
		}
		if outs[0].again == outs[1].again {
			t.Fatalf("round %d: want exactly one submit to report the run already ran, got %v and %v", i, outs[0].again, outs[1].again)
		}
	}
}

package ainock_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	ainock "github.com/fletchhq/fletch/ai/nock"
)

// linkStore is converse.LinkStore, restated so this module need not
// require ai/converse.
type linkStore interface {
	Thread(ctx context.Context, platform, channel, thread string) (string, error)
	LinkThread(ctx context.Context, platform, channel, thread, threadID string) (string, error)
	User(ctx context.Context, platform, platformUser string) (string, error)
	LinkUser(ctx context.Context, platform, platformUser, userID string) error
}

var _ linkStore = (*ainock.LinkStore)(nil)

func TestLinkStore(t *testing.T) {
	for _, b := range backends(t) {
		t.Run(b.name, func(t *testing.T) {
			ctx := context.Background()
			ls := ainock.Links(b.open(t))
			if id, err := ls.Thread(ctx, "slack", "C1", "171.1"); err != nil || id != "" {
				t.Fatalf("unlinked thread = %q, %v", id, err)
			}
			var wg sync.WaitGroup
			got := make([]string, 8)
			for i := range got {
				wg.Go(func() {
					id, err := ls.LinkThread(ctx, "slack", "C1", "171.1", fmt.Sprintf("thr_%d", i))
					if err != nil {
						t.Error(err)
					}
					got[i] = id
				})
			}
			wg.Wait()
			for _, id := range got {
				if id != got[0] || id == "" {
					t.Fatalf("concurrent links = %v, want one winner", got)
				}
			}
			if id, _ := ls.Thread(ctx, "slack", "C1", "171.1"); id != got[0] {
				t.Errorf("thread = %q", id)
			}
			if id, _ := ls.Thread(ctx, "telegram", "C1", "171.1"); id != "" {
				t.Errorf("other platform = %q", id)
			}

			if u, _ := ls.User(ctx, "slack", "U1"); u != "" {
				t.Errorf("unlinked user = %q", u)
			}
			if err := ls.LinkUser(ctx, "slack", "U1", "user_1"); err != nil {
				t.Fatal(err)
			}
			if err := ls.LinkUser(ctx, "slack", "U1", "user_2"); err != nil {
				t.Fatal(err)
			}
			if u, _ := ls.User(ctx, "slack", "U1"); u != "user_2" {
				t.Errorf("relinked user = %q", u)
			}
		})
	}
}

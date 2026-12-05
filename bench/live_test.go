package bench

import (
	"net/http/httptest"
	"runtime"
	"sync"
	"testing"
)

func BenchmarkLiveToggleDiff(b *testing.B) {
	c := newSSEClient(b)
	var total int
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		total += len(c.toggle())
	}
	b.ReportMetric(float64(total)/float64(b.N), "bytes/diff")
}

const idleSessions = 1000

type idleResult struct {
	heap, withStacks, estimate float64
}

var (
	idleOnce sync.Once
	idleRes  idleResult
	idleKeep = newPageHandler()
)

// measureIdle mounts idleSessions sessions once per process and keeps them
// alive, since each one holds a goroutine until its pending TTL runs out.
func measureIdle(tb testing.TB) idleResult {
	tb.Helper()

	idleOnce.Do(func() {
		settle := func() runtime.MemStats {
			var m runtime.MemStats
			runtime.GC()
			runtime.GC()
			runtime.ReadMemStats(&m)
			return m
		}
		before := settle()
		for range idleSessions {
			rec := httptest.NewRecorder()
			idleKeep.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
			if rec.Code != 200 {
				tb.Fatalf("mount = %d", rec.Code)
			}
		}
		after := settle()
		st := idleKeep.Stats()
		if st.Active != idleSessions {
			tb.Fatalf("mounted %d sessions, handler counts %d", idleSessions, st.Active)
		}
		heap := float64(after.HeapAlloc) - float64(before.HeapAlloc)
		stacks := float64(after.StackInuse) - float64(before.StackInuse)
		idleRes = idleResult{
			heap:       heap / idleSessions,
			withStacks: (heap + stacks) / idleSessions,
			estimate:   float64(st.MemoryBytes) / idleSessions,
		}
	})
	return idleRes
}

func BenchmarkIdleLiveSessionMemory(b *testing.B) {
	r := measureIdle(b)
	for b.Loop() {
		idleKeep.Stats()
	}
	b.ReportMetric(r.heap, "heap-bytes/session")
	b.ReportMetric(r.withStacks, "bytes/session")
	b.ReportMetric(r.estimate, "stats-bytes/session")
}

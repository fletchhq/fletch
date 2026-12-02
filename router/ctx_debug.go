//go:build fletchdebug

package router

import (
	"net/http"
	"sync/atomic"
)

var generation atomic.Uint64

// debugState carries the generation stamp. A released Ctx is never reused in
// this build, so a retained pointer stays dead and every access panics.
type debugState struct {
	gen atomic.Uint64
}

func (d *debugState) check() {
	if d.gen.Load() == 0 {
		panic("router: Ctx used after release")
	}
}

func (s *state) acquire(w http.ResponseWriter, r *http.Request) *Ctx {
	c := &Ctx{w: w, r: r}
	c.gen.Store(generation.Add(1))
	return c
}

func (s *state) release(c *Ctx) {
	c.gen.Store(0)
}

func detachedCtx(r *http.Request) *Ctx {
	c := &Ctx{r: r}
	c.gen.Store(generation.Add(1))
	return c
}

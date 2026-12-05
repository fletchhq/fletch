//go:build !fletchdebug

package router

import "net/http"

type debugState struct{}

func (debugState) check() {}

func (s *state) acquire(w http.ResponseWriter, r *http.Request) *Ctx {
	c := s.pool.Get().(*Ctx)
	c.w, c.r = w, r
	return c
}

func (s *state) release(c *Ctx) {
	for i := 0; i < c.nparams; i++ {
		c.params[i] = param{}
	}
	c.nparams = 0
	c.w, c.r, c.query = nil, nil, nil
	c.host, c.hostPattern = "", ""
	c.fx, c.fctx, c.fscope, c.flazy = nil, nil, nil, nil
	c.collectBind, c.bindErrs = false, nil
	s.pool.Put(c)
}

func detachedCtx(r *http.Request) *Ctx {
	return &Ctx{r: r}
}

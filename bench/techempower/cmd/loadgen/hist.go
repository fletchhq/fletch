package main

import (
	"math/bits"
	"time"
)

// histogram counts latencies in nanoseconds with about 1.6% relative
// error: values below 128 have their own bucket, larger values share 64
// buckets per power of two.
type histogram struct {
	counts [128 + 64*57]int64
	total  int64
}

func bucketOf(v uint64) int {
	if v < 128 {
		return int(v)
	}
	e := bits.Len64(v) - 7
	return 128 + (e-1)*64 + int(v>>e) - 64
}

func lowerBound(i int) uint64 {
	if i < 128 {
		return uint64(i)
	}
	e := (i-128)/64 + 1
	return uint64((i-128)%64+64) << e
}

func (h *histogram) record(d time.Duration) {
	if d < 0 {
		d = 0
	}
	h.counts[bucketOf(uint64(d))]++
	h.total++
}

func (h *histogram) merge(o *histogram) {
	for i, n := range o.counts {
		h.counts[i] += n
	}
	h.total += o.total
}

// quantile returns the q quantile in microseconds, 0 when empty.
func (h *histogram) quantile(q float64) float64 {
	if h.total == 0 {
		return 0
	}
	rank := int64(q * float64(h.total))
	if rank >= h.total {
		rank = h.total - 1
	}
	var seen int64
	for i, n := range h.counts {
		seen += n
		if seen > rank {
			return float64(lowerBound(i)) / 1e3
		}
	}
	return 0
}

package metrics

import (
	"sort"
	"sync"

	"gramdav/internal/content"
)

// readBuckets are the upper bounds, in seconds, of the block latency
// histogram. Telegram answers most 1 MiB requests in about 0.3 s, one in ten
// takes over 2 s and the slowest 18-31 s (prototype-results.md).
var readBuckets = []float64{0.1, 0.25, 0.5, 1, 2, 3, 5, 10, 20, 30, 60}

// Reads collects what reads tell about the blocks they fetch
// (content.Options.OnBlockRead). Its methods are safe for concurrent use.
type Reads struct {
	mu                          sync.Mutex
	buckets                     []uint64 // per bucket of readBuckets, then +Inf
	sum                         float64
	resends, switches, failures uint64
}

// NewReads returns an empty Reads.
func NewReads() *Reads {
	return &Reads{buckets: make([]uint64, len(readBuckets)+1)}
}

// Observe records one block: its latency if it was fetched, else a
// failure, and the requests sent again for it.
func (r *Reads) Observe(b content.BlockRead) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resends += uint64(b.Resends)
	r.switches += uint64(b.Switches)
	if b.Err != nil {
		r.failures++
		return
	}
	s := b.Took.Seconds()
	r.buckets[sort.SearchFloat64s(readBuckets, s)]++
	r.sum += s
}

func (r *Reads) families() []*family {
	r.mu.Lock()
	defer r.mu.Unlock()
	return []*family{
		histogram("gramdav_read_block_seconds",
			"Time reads took to fetch a 1 MiB block from Telegram, from its first request to the first answer (requests sent again included).",
			readBuckets, r.buckets, r.sum),
		counter("gramdav_read_block_resends_total",
			"Block requests sent again because no answer came within read.resend_after.").add(float64(r.resends)),
		counter("gramdav_read_block_switches_total",
			"Block requests sent again with another Worker because Telegram told the Worker to wait (flood wait).").add(float64(r.switches)),
		counter("gramdav_read_block_failures_total",
			"Blocks reads could not fetch (lost slice, Telegram error, every Worker waiting too long); the read failed.").add(float64(r.failures)),
	}
}

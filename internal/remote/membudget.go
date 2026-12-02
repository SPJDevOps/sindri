package remote

import (
	"context"
	"fmt"
	"sync"

	"golang.org/x/sync/semaphore"
)

// defaultNPMPackumentBudget is the weight that may be in flight across all
// packument reads at once. With packumentMemoryFactor it admits about 64 MiB of
// documents together, which is two of the largest real ones (SIN-74).
const defaultNPMPackumentBudget = 512 << 20

// packumentMemoryFactor is how many bytes of heap one byte of packument costs
// while it is read, parsed and rewritten: the body, the parsed raw fields and
// per-version maps, the rewritten copy, and the encoded response. SIN-74
// measured about 10 for the whole read and about 8 once the encoded response
// is not counted, since that buffer outlives the budget (it is held only until
// the client has read it). The budget is a bound on this estimate, not on the
// Go heap, which also carries garbage the collector has not reached.
const packumentMemoryFactor = 8

// encodedMemoryFactor is what a byte of encoded response costs while it waits to
// be written: the buffer is sized by doubling, so it can be up to twice its
// length.
const encodedMemoryFactor = 2

// memoryBudget is a weighted semaphore counted in estimated heap bytes.
type memoryBudget struct {
	sem   *semaphore.Weighted
	limit int64
}

func newMemoryBudget(limit int64) *memoryBudget {
	return &memoryBudget{sem: semaphore.NewWeighted(limit), limit: limit}
}

// weight is what a document of size bytes costs. A document larger than the whole
// budget costs the whole budget, so it runs alone rather than never.
func (b *memoryBudget) weight(size int64) int64 {
	return min(max(size, 1)*packumentMemoryFactor, b.limit)
}

// acquire waits for room for a document of size bytes and returns a held share.
// It returns as soon as ctx is done, with an error wrapping the context's.
func (b *memoryBudget) acquire(ctx context.Context, size int64) (*heldBudget, error) {
	w := b.weight(size)
	if err := b.sem.Acquire(ctx, w); err != nil {
		return nil, fmt.Errorf("waiting for packument memory: %w", err)
	}
	return &heldBudget{sem: b.sem, weight: w}, nil
}

// heldBudget is a share of the budget. Release is safe to call more than once,
// and on a nil share.
type heldBudget struct {
	sem    *semaphore.Weighted
	mu     sync.Mutex
	weight int64 // what is still held; zero once released
}

func (h *heldBudget) release() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sem.Release(h.weight)
	h.weight = 0
}

// shrink gives back all of the share but the cost of keeping size bytes of
// encoded output, and returns the function that gives back the rest. A share
// that is already smaller than that is left alone.
func (h *heldBudget) shrink(size int64) (release func()) {
	if h == nil {
		return func() {}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	keep := min(max(size, 1)*encodedMemoryFactor, h.weight)
	h.sem.Release(h.weight - keep)
	h.weight = keep
	return h.release
}

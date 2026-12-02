package remote

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"golang.org/x/sync/semaphore"
)

// defaultNPMPackumentBudget is the weight that may be in flight across all
// packument reads at once. With packumentMemoryFactor it admits about 64 MiB of
// documents together, which is two of the largest real ones (SIN-74).
const defaultNPMPackumentBudget = 512 << 20

// packumentMemoryFactor is how many bytes of heap one byte of packument costs
// while it is read, parsed and rewritten: the body, the parsed raw fields and
// per-version maps, and the rewritten copy. SIN-74 measured about 10 for the
// whole read and about 8 without the encoded response, which is not charged: its
// buffer is held until the client has read it, and a slow client must not hold
// budget meanwhile. The budget is a bound on this estimate, not on the Go heap,
// which also carries garbage the collector has not reached.
const packumentMemoryFactor = 8

// memoryBudget is a weighted semaphore counted in estimated heap bytes.
type memoryBudget struct {
	sem   *semaphore.Weighted
	limit int64
	inUse atomic.Int64 // weight currently held, for tests and diagnosis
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
		return nil, fmt.Errorf("%w: waiting for packument memory: %w", ErrBusy, err)
	}
	b.inUse.Add(w)
	return &heldBudget{budget: b, weight: w}, nil
}

// acquirePackumentMemory waits for a share, for at most the client's timeout and
// never past ctx. Holders are only ever parsing or encoding, so a wait that long
// means the server is overloaded, and the reader is told to retry.
func (c *Client) acquirePackumentMemory(ctx context.Context, size int64) (*heldBudget, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	return c.packumentMemory.acquire(ctx, size)
}

// PackumentBudgetInUse is the packument memory budget currently held, in the
// budget's own weight. It is zero when no read is in flight, so a test can assert
// that every path gave its share back.
func (c *Client) PackumentBudgetInUse() int64 { return c.packumentMemory.inUse.Load() }

// heldBudget is a share of the budget. Release is safe to call more than once,
// and on a nil share.
type heldBudget struct {
	budget *memoryBudget
	mu     sync.Mutex
	weight int64 // what is still held; zero once released
}

func (h *heldBudget) release() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.budget.sem.Release(h.weight)
	h.budget.inUse.Add(-h.weight)
	h.weight = 0
}

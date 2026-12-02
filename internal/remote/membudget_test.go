package remote

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMemoryBudget_ConcurrentHoldersNeverExceedTheBudget(t *testing.T) {
	const (
		limit   = 64 * packumentMemoryFactor
		holders = 200
	)
	b := newMemoryBudget(limit)
	var inFlight, peak atomic.Int64
	var wg sync.WaitGroup
	for i := range holders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			size := int64(1 + i%20) // 1..20 bytes of document
			held, err := b.acquire(t.Context(), size)
			if err != nil {
				t.Errorf("acquire(%d): %v", size, err)
				return
			}
			now := inFlight.Add(b.weight(size))
			for {
				old := peak.Load()
				if now <= old || peak.CompareAndSwap(old, now) {
					break
				}
			}
			time.Sleep(time.Millisecond)
			inFlight.Add(-b.weight(size))
			held.release()
		}()
	}
	wg.Wait()
	if got := peak.Load(); got > limit {
		t.Fatalf("peak weight in flight = %d, want at most %d", got, limit)
	}
	if got := peak.Load(); got < limit/2 {
		t.Fatalf("peak weight in flight = %d: the test never contended, so it proves nothing", got)
	}
}

func TestMemoryBudget_Weight(t *testing.T) {
	b := newMemoryBudget(100 * packumentMemoryFactor)
	for _, tc := range []struct {
		name string
		size int64
		want int64
	}{
		{"SmallDocumentCostsItsSizeTimesTheFactor", 10, 10 * packumentMemoryFactor},
		{"EmptyDocumentStillCostsSomething", 0, packumentMemoryFactor},
		{"DocumentLargerThanTheBudgetCostsTheWholeBudget", 1 << 40, 100 * packumentMemoryFactor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := b.weight(tc.size); got != tc.want {
				t.Fatalf("weight(%d) = %d, want %d", tc.size, got, tc.want)
			}
		})
	}
}

func TestMemoryBudget_OversizeDocumentRunsAloneRatherThanNever(t *testing.T) {
	b := newMemoryBudget(10 * packumentMemoryFactor)
	big, err := b.acquire(t.Context(), 1<<40)
	if err != nil {
		t.Fatalf("acquire of an oversize document: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := b.acquire(ctx, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("acquire beside an oversize document = %v, want a deadline", err)
	}
	big.release()
	held, err := b.acquire(t.Context(), 1)
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	held.release()
}

func TestMemoryBudget_CanceledWaitReturnsPromptlyWithTheContextError(t *testing.T) {
	b := newMemoryBudget(10 * packumentMemoryFactor)
	full, err := b.acquire(t.Context(), 10)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer full.release()

	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() {
		_, err := b.acquire(ctx, 1)
		result <- err
	}()
	select {
	case err := <-result:
		t.Fatalf("acquire returned %v before any room was free", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled wait = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("a canceled wait did not return")
	}
}

func TestHeldBudget_ReleaseIsIdempotentAndNilSafe(t *testing.T) {
	b := newMemoryBudget(2 * packumentMemoryFactor)
	held, err := b.acquire(t.Context(), 1)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	held.release()
	held.release() // a second release must not hand back room it never held
	var none *heldBudget
	none.release()
	NPMPackument{}.Release()

	// Capacity is two units and none is held: two acquisitions fit, a third waits.
	first, err := b.acquire(t.Context(), 1)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	defer first.release()
	second, err := b.acquire(t.Context(), 1)
	if err != nil {
		t.Fatalf("second acquire: %v", err)
	}
	defer second.release()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := b.acquire(ctx, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("third acquire = %v, want a deadline: the double release freed extra room", err)
	}
}

func TestHeldBudget_ShrinkKeepsOnlyWhatTheEncodedBytesCost(t *testing.T) {
	b := newMemoryBudget(100 * packumentMemoryFactor)
	held, err := b.acquire(t.Context(), 50) // 50 * factor
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	release := held.shrink(10) // keeps 10 * encodedMemoryFactor

	free := b.limit - 10*encodedMemoryFactor
	if !b.sem.TryAcquire(free) {
		t.Fatalf("after shrink, %d of the budget should be free", free)
	}
	b.sem.Release(free)
	if b.sem.TryAcquire(free + 1) {
		t.Fatal("after shrink, the encoded bytes' share was given back too")
	}

	release()
	release()
	if !b.sem.TryAcquire(b.limit) {
		t.Fatal("after release, the whole budget should be free")
	}
}

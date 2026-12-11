package lifecycle

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spj/sindri/internal/model"
)

// fakeSink collects batches. When gate is non-nil every write waits for it,
// which holds the writer so the buffer can fill.
type fakeSink struct {
	mu      sync.Mutex
	batches [][]DecisionRecord
	gate    chan struct{}
	err     error
	wrote   chan struct{}
}

func newFakeSink() *fakeSink { return &fakeSink{wrote: make(chan struct{}, 100)} }

func (f *fakeSink) InsertDecisions(ctx context.Context, batch []DecisionRecord) error {
	if f.gate != nil {
		<-f.gate
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	f.batches = append(f.batches, append([]DecisionRecord(nil), batch...))
	f.mu.Unlock()
	f.wrote <- struct{}{}
	return f.err
}

func (f *fakeSink) sizes() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int
	for _, b := range f.batches {
		out = append(out, len(b))
	}
	return out
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func rec(n int) DecisionRecord {
	return DecisionRecord{Digest: "sha256:aa", Environment: "prod", Decision: "approved", Reason: ReasonApproved,
		Caller: DecisionCaller{Subject: "ci", Cluster: string(rune('a' + n%26))}}
}

func TestDecisionLog_WritesABatchOnceItIsFull(t *testing.T) {
	sink := newFakeSink()
	l := NewDecisionLog(t.Context(), sink, DecisionLogOptions{Batch: 3, FlushEvery: time.Hour, Logger: quiet()})
	defer l.Close()
	for i := range 3 {
		l.Record(rec(i))
	}
	select {
	case <-sink.wrote:
	case <-time.After(5 * time.Second):
		t.Fatal("no batch written after Batch records")
	}
	if got := sink.sizes(); len(got) != 1 || got[0] != 3 {
		t.Fatalf("batches = %v, want [3]", got)
	}
}

func TestDecisionLog_WritesAPartialBatchOnTheTimer(t *testing.T) {
	sink := newFakeSink()
	l := NewDecisionLog(t.Context(), sink, DecisionLogOptions{Batch: 100, FlushEvery: 20 * time.Millisecond, Logger: quiet()})
	defer l.Close()
	l.Record(rec(0))
	select {
	case <-sink.wrote:
	case <-time.After(5 * time.Second):
		t.Fatal("a lone record was never flushed")
	}
	if got := sink.sizes(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("batches = %v, want [1]", got)
	}
}

func TestDecisionLog_FlushesWhatIsBufferedOnClose(t *testing.T) {
	sink := newFakeSink()
	l := NewDecisionLog(t.Context(), sink, DecisionLogOptions{Batch: 100, FlushEvery: time.Hour, Logger: quiet()})
	for i := range 5 {
		l.Record(rec(i))
	}
	l.Close()
	l.Close() // idempotent
	if got := sink.sizes(); len(got) != 1 || got[0] != 5 {
		t.Fatalf("batches = %v, want [5]", got)
	}
}

func TestDecisionLog_FlushOnCloseSurvivesACancelledContext(t *testing.T) {
	sink := newFakeSink()
	ctx, cancel := context.WithCancel(t.Context())
	l := NewDecisionLog(ctx, sink, DecisionLogOptions{Batch: 100, FlushEvery: time.Hour, Logger: quiet()})
	l.Record(rec(0))
	cancel()
	l.Close()
	if got := sink.sizes(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("batches = %v, want [1]", got)
	}
}

func TestDecisionLog_DropsWhenTheBufferIsFullAndCountsIt(t *testing.T) {
	sink := newFakeSink()
	sink.gate = make(chan struct{})
	var dropped atomic.Int64
	l := NewDecisionLog(t.Context(), sink, DecisionLogOptions{
		Buffer: 2, Batch: 1, FlushEvery: time.Hour, Logger: quiet(),
		OnDrop: func(n int) { dropped.Add(int64(n)) },
	})
	// The writer takes the first record and blocks in the sink; two more fill
	// the buffer; the rest have nowhere to go.
	l.Record(rec(0))
	deadline := time.Now().Add(5 * time.Second)
	for len(l.ch) != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	for i := 1; i <= 6; i++ {
		l.Record(rec(i))
	}
	if got := dropped.Load(); got != 4 {
		t.Fatalf("dropped = %d, want 4", got)
	}
	close(sink.gate)
	l.Close()
	total := 0
	for _, n := range sink.sizes() {
		total += n
	}
	if total != 3 {
		t.Fatalf("written = %d, want 3 (1 in flight + 2 buffered)", total)
	}
}

// stuckSink blocks every write until its context is done, like a database
// that accepts connections and never answers.
type stuckSink struct{ calls atomic.Int64 }

func (s *stuckSink) InsertDecisions(ctx context.Context, _ []DecisionRecord) error {
	s.calls.Add(1)
	<-ctx.Done()
	return ctx.Err()
}

func TestDecisionLog_CloseInAnOutageIsBoundedByOneDeadline(t *testing.T) {
	old := decisionWriteTimeout
	decisionWriteTimeout = 200 * time.Millisecond
	defer func() { decisionWriteTimeout = old }()

	sink := &stuckSink{}
	var dropped atomic.Int64
	const records = 40
	l := NewDecisionLog(t.Context(), sink, DecisionLogOptions{
		Buffer: records, Batch: 2, FlushEvery: time.Hour, Logger: quiet(),
		OnDrop: func(n int) { dropped.Add(int64(n)) },
	})
	// Hold the writer in its first (stuck) write while the buffer fills, so
	// the drain has ~19 further batches to get through.
	for i := range records {
		l.Record(rec(i))
	}
	start := time.Now()
	l.Close()
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("Close took %s with a stuck database; want about one deadline (%s), not one per batch", took, decisionWriteTimeout)
	}
	if got := dropped.Load(); got != records {
		t.Fatalf("dropped = %d, want %d: every record is written or counted", got, records)
	}
}

func TestDecisionLog_ARecordAfterCloseIsDroppedNotAPanic(t *testing.T) {
	var dropped atomic.Int64
	l := NewDecisionLog(t.Context(), newFakeSink(), DecisionLogOptions{Logger: quiet(), OnDrop: func(n int) { dropped.Add(int64(n)) }})
	l.Close()
	l.Record(rec(0))
	if dropped.Load() != 1 {
		t.Fatalf("dropped = %d, want 1", dropped.Load())
	}
}

func TestDecisionLog_AFailedWriteCountsTheBatchAsDropped(t *testing.T) {
	sink := newFakeSink()
	sink.err = errors.New("database is down")
	var dropped atomic.Int64
	l := NewDecisionLog(t.Context(), sink, DecisionLogOptions{Batch: 100, FlushEvery: time.Hour, Logger: quiet(),
		OnDrop: func(n int) { dropped.Add(int64(n)) }})
	for i := range 4 {
		l.Record(rec(i))
	}
	l.Close()
	if dropped.Load() != 4 {
		t.Fatalf("dropped = %d, want 4", dropped.Load())
	}
}

func TestRefusalMessage_SaysWhyInOneSentence(t *testing.T) {
	d, err := model.ParseDigest("sha256:" + strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		reason string
		want   string
	}{
		{"Approved", ReasonApproved, d.String() + " is approved for prod"},
		{"NotApproved", ReasonNotApproved, d.String() + " is not approved for prod"},
		{"UnknownEnvironment", ReasonUnknownEnvironment, d.String() + " is not approved for prod: there is no such environment"},
		{"UnrecognisedReasonRefuses", "something_new", d.String() + " is not approved for prod"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := RefusalMessage(Decision{Digest: d, Environment: "prod", Reason: tc.reason})
			if got != tc.want {
				t.Fatalf("RefusalMessage = %q, want %q", got, tc.want)
			}
		})
	}
}

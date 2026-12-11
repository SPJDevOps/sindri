package lifecycle

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/spj/sindri/internal/db"
)

// DecisionCaller says who asked for a decision and, when the caller said so,
// where the question came from. An admission webhook names its cluster,
// namespace and workload; CI names none of them.
type DecisionCaller struct {
	// Subject is the authenticated caller.
	Subject   string
	Cluster   string
	Namespace string
	Workload  string
}

// DecisionRecord is one answered decision, as it is logged.
type DecisionRecord struct {
	At          time.Time
	Digest      string
	Environment string
	// Decision is approved or denied; Reason is the Decision's reason.
	Decision string
	Reason   string
	Caller   DecisionCaller
}

// DecisionRecorder takes a record of every decision answered (ADR 40). Record
// must never block: a decision is not allowed to wait on its own log.
type DecisionRecorder interface {
	Record(DecisionRecord)
}

// DecisionSink persists a batch of decision records.
type DecisionSink interface {
	InsertDecisions(ctx context.Context, batch []DecisionRecord) error
}

// NewDecisionSink writes batches into admission_decisions with COPY.
func NewDecisionSink(database *db.DB) DecisionSink {
	return dbSink{q: database.Queries()}
}

type dbSink struct{ q *db.Queries }

func (s dbSink) InsertDecisions(ctx context.Context, batch []DecisionRecord) error {
	rows := make([]db.InsertAdmissionDecisionsParams, len(batch))
	for i, r := range batch {
		rows[i] = db.InsertAdmissionDecisionsParams{
			At:          r.At,
			Digest:      r.Digest,
			Environment: r.Environment,
			Decision:    r.Decision,
			Reason:      r.Reason,
			Subject:     r.Caller.Subject,
			Cluster:     optionalText(r.Caller.Cluster),
			Namespace:   optionalText(r.Caller.Namespace),
			Workload:    optionalText(r.Caller.Workload),
		}
	}
	if _, err := s.q.InsertAdmissionDecisions(ctx, rows); err != nil {
		return fmt.Errorf("inserting %d admission decisions: %w", len(rows), err)
	}
	return nil
}

// Defaults for DecisionLogOptions.
const (
	DefaultDecisionBuffer     = 4096
	DefaultDecisionBatch      = 200
	DefaultDecisionFlushEvery = time.Second
	// decisionWriteTimeout bounds one batch insert, including the last one on
	// shutdown, which runs after the process was told to stop.
	decisionWriteTimeout = 10 * time.Second
)

// DecisionLogOptions tunes a DecisionLog. Zero values take the defaults.
type DecisionLogOptions struct {
	// Buffer is how many records may wait for the writer.
	Buffer int
	// Batch is how many records trigger an immediate write.
	Batch int
	// FlushEvery is the longest a record waits for company.
	FlushEvery time.Duration
	Logger     *slog.Logger
	// OnDrop is called with the number of records lost, whether the buffer
	// was full or a write failed. It must not block.
	OnDrop func(n int)
}

// DecisionLog is a DecisionRecorder that buffers records in a bounded channel
// and has one goroutine write them in batches. The buffer is per-process cache
// by design: it is observation, it is lost on a crash, and a full buffer drops
// the record rather than slowing the decision (ADR 40).
type DecisionLog struct {
	sink   DecisionSink
	batch  int
	every  time.Duration
	logger *slog.Logger
	onDrop func(int)

	mu     sync.RWMutex
	closed bool
	ch     chan DecisionRecord
	done   chan struct{}
	// writeCtx carries ctx's values but not its cancellation, so the final
	// flush survives the shutdown that triggered it.
	writeCtx context.Context
}

// NewDecisionLog starts the writer goroutine. Close stops it after flushing.
func NewDecisionLog(ctx context.Context, sink DecisionSink, opts DecisionLogOptions) *DecisionLog {
	if opts.Buffer <= 0 {
		opts.Buffer = DefaultDecisionBuffer
	}
	if opts.Batch <= 0 {
		opts.Batch = DefaultDecisionBatch
	}
	if opts.FlushEvery <= 0 {
		opts.FlushEvery = DefaultDecisionFlushEvery
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.OnDrop == nil {
		opts.OnDrop = func(int) {}
	}
	l := &DecisionLog{
		sink:     sink,
		batch:    opts.Batch,
		every:    opts.FlushEvery,
		logger:   opts.Logger,
		onDrop:   opts.OnDrop,
		ch:       make(chan DecisionRecord, opts.Buffer),
		done:     make(chan struct{}),
		writeCtx: context.WithoutCancel(ctx),
	}
	go l.run()
	return l
}

// Record queues r, or drops it when the buffer is full or the log is closed.
// It never blocks.
func (l *DecisionLog) Record(r DecisionRecord) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.closed {
		l.onDrop(1)
		return
	}
	select {
	case l.ch <- r:
	default:
		l.onDrop(1)
	}
}

// Close stops accepting records, writes what is buffered, and returns when the
// writer is done. It must run before the database pool closes. Safe to call
// more than once.
func (l *DecisionLog) Close() {
	l.mu.Lock()
	if !l.closed {
		l.closed = true
		close(l.ch)
	}
	l.mu.Unlock()
	<-l.done
}

func (l *DecisionLog) run() {
	defer close(l.done)
	t := time.NewTicker(l.every)
	defer t.Stop()
	pending := make([]DecisionRecord, 0, l.batch)
	flush := func() {
		if len(pending) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(l.writeCtx, decisionWriteTimeout)
		defer cancel()
		if err := l.sink.InsertDecisions(ctx, pending); err != nil {
			l.logger.WarnContext(ctx, "recording admission decisions failed; the batch is dropped", "records", len(pending), "error", err)
			l.onDrop(len(pending))
		}
		pending = pending[:0]
	}
	for {
		select {
		case r, ok := <-l.ch:
			if !ok {
				flush()
				return
			}
			pending = append(pending, r)
			if len(pending) >= l.batch {
				flush()
			}
		case <-t.C:
			flush()
		}
	}
}

package lifecycle

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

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

// NewDecisionSink writes batches into admission_decisions with COPY, with the
// repositories that place each digest at flush time (placed_in), so a reader
// who later loses sight of one of them still cannot see who asked. A nil
// logger discards.
func NewDecisionSink(database *db.DB, logger *slog.Logger) DecisionSink {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return dbSink{q: database.Queries(), logger: logger}
}

type dbSink struct {
	q      *db.Queries
	logger *slog.Logger
}

// placements resolves every placing repository of the batch's digests in one
// query. It returns nil when the lookup fails: those rows are written with an
// unknown placement, which readers treat as unreadable, rather than dropped.
func (s dbSink) placements(ctx context.Context, batch []DecisionRecord) map[string][]uuid.UUID {
	seen := map[string]bool{}
	digests := make([]string, 0, len(batch))
	for _, r := range batch {
		if !seen[r.Digest] {
			seen[r.Digest] = true
			digests = append(digests, r.Digest)
		}
	}
	rows, err := s.q.PlacingRepositoryIDsForDigests(ctx, digests)
	if err != nil {
		s.logger.WarnContext(ctx, "resolving where decided digests are placed failed; the batch is written with unknown placement", "digests", len(digests), "error", err)
		return nil
	}
	out := make(map[string][]uuid.UUID, len(digests))
	for _, d := range digests {
		out[d] = []uuid.UUID{}
	}
	for _, r := range rows {
		id, err := uuid.Parse(r.RepoID)
		if err != nil {
			s.logger.WarnContext(ctx, "placement lookup returned a malformed repository id; the batch is written with unknown placement", "error", err)
			return nil
		}
		out[r.Digest] = append(out[r.Digest], id)
	}
	return out
}

func (s dbSink) InsertDecisions(ctx context.Context, batch []DecisionRecord) error {
	placed := s.placements(ctx, batch)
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
			PlacedIn:    placed[r.Digest], // nil (unknown) when the lookup failed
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
)

// decisionWriteTimeout bounds one batch insert while running, and the whole
// drain on shutdown. A variable so a test can shorten it.
var decisionWriteTimeout = 10 * time.Second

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
	// draining is set by Close before the channel closes, so the writer
	// knows the process is stopping and bounds the rest of its work.
	draining atomic.Bool
	ch       chan DecisionRecord
	done     chan struct{}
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
		l.draining.Store(true)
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
	// Once Close has been called, every remaining write shares one deadline,
	// and after the first failure the rest is counted as dropped unwritten:
	// a database that is down must not hold shutdown for one timeout per batch.
	var drainCtx context.Context
	var drainCancel context.CancelFunc
	defer func() {
		if drainCancel != nil {
			drainCancel()
		}
	}()
	var drainFailed bool
	flush := func() {
		if len(pending) == 0 {
			return
		}
		defer func() { pending = pending[:0] }()
		var ctx context.Context
		if l.draining.Load() {
			if drainFailed {
				l.onDrop(len(pending))
				return
			}
			if drainCtx == nil {
				drainCtx, drainCancel = context.WithTimeout(l.writeCtx, decisionWriteTimeout) //nolint:gosec // G118: drainCancel is deferred in run, so it outlives every flush of the drain
			}
			ctx = drainCtx
		} else {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(l.writeCtx, decisionWriteTimeout)
			defer cancel()
		}
		if err := l.sink.InsertDecisions(ctx, pending); err != nil {
			l.logger.WarnContext(ctx, "recording admission decisions failed; the batch is dropped", "records", len(pending), "error", err)
			l.onDrop(len(pending))
			drainFailed = l.draining.Load()
		}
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

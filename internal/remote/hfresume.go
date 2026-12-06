package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

// The defaults of a Hugging Face fill's reconnect rule (SIN-142). They are fixed,
// not operator settings: they describe what the Hub's CDN does, not a deployment.
const (
	defaultHFStallFloor       = 1 << 20 // bytes per second
	defaultHFStallWindow      = 30 * time.Second
	defaultHFMaxReconnects    = 8
	defaultHFReconnectBackoff = time.Second
	maxHFReconnectBackoff     = 30 * time.Second
)

// Reasons a fill reconnects, as logged.
const (
	hfReasonStall   = "stall"
	hfReasonTimeout = "timeout"
	hfReasonError   = "error"
	hfReasonShort   = "ended early"
)

// hfFinalError marks a failure that another connection would not cure: upstream
// refused the file, or answered for other bytes than the ones being filled.
type hfFinalError struct{ error }

func (e hfFinalError) Unwrap() error { return e.error }

// hfAttempt is one upstream connection of a fill.
type hfAttempt struct {
	body   io.ReadCloser
	ctx    context.Context // the attempt's own, which its idle timer cancels
	cancel context.CancelFunc
	idle   *time.Timer
	// skip is how many bytes to discard first: an upstream that ignored the range
	// started again at byte zero.
	skip int64
}

func (a *hfAttempt) close() {
	a.idle.Stop()
	a.cancel()
	_ = a.body.Close()
}

// hfResumingBody is the bytes of one file from upstream as one unbroken stream,
// over as many connections as it takes (SIN-142, the ADR 37 amendment to decision
// 13). A connection that stalls under the floor, goes silent, breaks, or ends
// early is dropped, and the file is asked for again from the byte received, with
// a fresh resolve because signed CDN URLs expire. The reader above it hashes,
// stages and verifies what this delivers, so the whole-file check still decides
// whether anything is cached, and a client streaming the fill sees no break.
//
// The throughput measured is bytes over the time spent blocked inside the
// upstream's Read: time the consumer spends elsewhere is its own backpressure and
// never counts as a stall.
type hfResumingBody struct {
	ctx  context.Context // the fill's; it outlives every attempt
	log  *slog.Logger
	repo string
	path string
	size int64
	open func(ctx context.Context, offset int64) (*hfAttempt, error)
	now  func() time.Time

	floor         int64
	window        time.Duration
	maxReconnects int
	backoff       time.Duration
	idleTimeout   time.Duration

	cur        *hfAttempt
	received   int64
	reconnects int
	// stallsOff is set once the reconnects are spent on stalls: a slow upstream
	// that keeps moving is then let finish, since a stall is never a failure.
	stallsOff bool
	// pending is why the current attempt was dropped, and rate what was measured.
	pending string
	rate    int64
	// lastErr is the last failure, for the error a spent budget returns.
	lastErr error

	meterBytes   int64
	meterBlocked time.Duration

	err    error // sticky
	closed bool
}

func (b *hfResumingBody) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	for {
		if b.received >= b.size {
			b.err = io.EOF
			return 0, io.EOF
		}
		if b.cur == nil {
			if err := b.reconnect(); err != nil {
				b.err = err
				return 0, err
			}
		}
		if b.cur.skip > 0 {
			if err := b.discard(); err != nil {
				b.drop(b.reasonFor(err), err)
				continue
			}
		}
		q := p
		if rem := b.size - b.received; int64(len(q)) > rem {
			q = q[:rem]
		}
		start := b.now()
		n, err := b.cur.body.Read(q)
		b.meterBlocked += b.now().Sub(start)
		if n > 0 {
			b.cur.idle.Reset(b.idleTimeout)
			b.received += int64(n)
			b.meterBytes += int64(n)
		}
		switch {
		case b.received >= b.size:
			// The tree's size is reached; nothing more is read from this answer.
			return n, nil
		case errors.Is(err, io.EOF):
			b.drop(hfReasonShort, errors.New("upstream ended before the file did"))
		case err != nil:
			b.drop(b.reasonFor(err), err)
		default:
			b.checkStall()
		}
		if n > 0 {
			return n, nil
		}
	}
}

// discard reads past the bytes an upstream that ignored Range sends again.
func (b *hfResumingBody) discard() error {
	for b.cur.skip > 0 {
		n, err := io.CopyN(io.Discard, b.cur.body, min(b.cur.skip, 1<<20))
		b.cur.skip -= n
		if n > 0 {
			b.cur.idle.Reset(b.idleTimeout)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("upstream ended before the byte to resume from")
			}
			return err
		}
	}
	return nil
}

// checkStall drops the attempt when a full window of waiting on upstream brought
// less than the floor.
func (b *hfResumingBody) checkStall() {
	if b.stallsOff || b.meterBlocked < b.window {
		return
	}
	rate := int64(float64(b.meterBytes) / b.meterBlocked.Seconds())
	b.meterBytes, b.meterBlocked = 0, 0
	if rate >= b.floor {
		return
	}
	if b.reconnects >= b.maxReconnects {
		b.stallsOff = true
		b.log.InfoContext(b.ctx, "huggingface fill keeps a slow upstream: reconnects spent",
			slog.String("repository", b.repo), slog.String("file", truncate(b.path, 120)),
			slog.Int64("offset", b.received), slog.Int64("bytes_per_second", rate))
		return
	}
	b.rate = rate
	b.drop(hfReasonStall, nil)
}

// reasonFor names why a read failed: the attempt's own idle timer, or anything
// else.
func (b *hfResumingBody) reasonFor(err error) string {
	if b.cur != nil && errors.Is(withCause(b.cur.ctx, err), errUpstreamTimeout) {
		return hfReasonTimeout
	}
	return hfReasonError
}

// drop ends the current attempt; the next Read reconnects. cause is kept for the
// error a spent reconnect budget returns.
func (b *hfResumingBody) drop(reason string, cause error) {
	if b.cur != nil {
		if cause != nil {
			cause = withCause(b.cur.ctx, cause)
		}
		b.cur.close()
		b.cur = nil
	}
	if reason != hfReasonStall {
		b.rate = b.measured()
	}
	b.pending = reason
	if cause != nil {
		b.lastErr = cause
	}
}

func (b *hfResumingBody) measured() int64 {
	if b.meterBlocked <= 0 {
		return 0
	}
	return int64(float64(b.meterBytes) / b.meterBlocked.Seconds())
}

// reconnect opens the next attempt at the byte received. A failed open waits and
// tries again within the budget; a refusal ends the fill.
func (b *hfResumingBody) reconnect() error {
	wait := b.backoff
	for {
		if err := b.ctx.Err(); err != nil {
			return fmt.Errorf("%w: %w", ErrUpstreamUnavailable, truncatedError{context.Cause(b.ctx)})
		}
		if b.reconnects >= b.maxReconnects {
			cause := b.lastErr
			if cause == nil {
				cause = errors.New("upstream stopped sending")
			}
			return fmt.Errorf("%w: %w", ErrUpstreamUnavailable,
				truncatedError{fmt.Errorf("after %d reconnects at byte %d of %d: %w", b.reconnects, b.received, b.size, cause)})
		}
		b.reconnects++
		b.log.WarnContext(b.ctx, "huggingface fill reconnecting",
			slog.String("repository", b.repo), slog.String("file", truncate(b.path, 120)),
			slog.Int64("offset", b.received), slog.String("reason", b.pending),
			slog.Int64("bytes_per_second", b.rate), slog.Int("attempt", b.reconnects))
		att, err := b.open(b.ctx, b.received)
		b.meterBytes, b.meterBlocked = 0, 0
		if err == nil {
			b.cur = att
			return nil
		}
		var final hfFinalError
		if errors.As(err, &final) || !errors.Is(err, ErrUpstreamUnavailable) || errors.Is(err, ErrUpstreamDenied) {
			return fmt.Errorf("%w: resuming at byte %d: %w", ErrUpstreamUnavailable, b.received, truncatedError{err})
		}
		b.lastErr = err
		b.pending = "reconnect failed"
		b.rate = 0
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-b.ctx.Done():
			t.Stop()
		}
		wait = min(wait*2, maxHFReconnectBackoff)
	}
}

// Close ends the current attempt.
func (b *hfResumingBody) Close() error {
	if b.closed {
		return nil
	}
	b.closed = true
	if b.err == nil {
		b.err = errClosedEarly
	}
	if b.cur != nil {
		b.cur.close()
		b.cur = nil
	}
	return nil
}

// openHFFill opens the first connection of a fill of entry from resolveURL and
// returns the stream that resumes it.
func (c *Client) openHFFill(ctx context.Context, repoName string, remote registry.Remote, resolveURL, commit string, entry model.HFEntry) (*hfResumingBody, error) {
	open := func(ctx context.Context, offset int64) (*hfAttempt, error) {
		return c.openHFAttempt(ctx, repoName, remote, resolveURL, commit, entry, offset)
	}
	first, err := open(ctx, 0)
	if err != nil {
		var final hfFinalError
		if errors.As(err, &final) {
			return nil, final.error
		}
		return nil, err
	}
	return &hfResumingBody{
		ctx: ctx, log: c.log, repo: repoName, path: entry.Path, size: entry.Size,
		open: open, now: time.Now,
		floor: c.hfStallFloor, window: c.hfStallWindow, maxReconnects: c.hfMaxReconnects,
		backoff: c.hfReconnectBackoff, idleTimeout: c.timeout,
		cur: first,
	}, nil
}

// openHFAttempt asks for entry from offset on: a fresh request to the resolve
// URL, so the Hub signs a new CDN URL, with Range when offset is past zero. The
// answer is held to the tree as the first one is; a 206 must also be the range
// asked for, and a 200 is the whole file again, which the attempt skips into.
func (c *Client) openHFAttempt(ctx context.Context, repoName string, remote registry.Remote, resolveURL, commit string, entry model.HFEntry, offset int64) (*hfAttempt, error) {
	header := http.Header{"Accept-Encoding": {"identity"}}
	if offset > 0 {
		header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	var hops hfHops
	resp, streamCtx, cancel, idle, err := c.openStream(ctx, upstreamRequest{
		method: http.MethodGet,
		url:    resolveURL,
		remote: remote, repo: repoName,
		client: c.hfClient(remote, &hops),
		header: header,
	})
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*hfAttempt, error) {
		_ = resp.Body.Close()
		idle.Stop()
		cancel()
		return nil, err
	}
	var skip int64
	want := entry.Size
	switch {
	case resp.StatusCode == http.StatusOK:
		skip = offset
	case resp.StatusCode == http.StatusPartialContent && offset > 0:
		want = entry.Size - offset
		if cr, exp := resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-%d/%d", offset, entry.Size-1, entry.Size); cr != exp {
			return fail(hfFinalError{fmt.Errorf("%w: upstream answered the range %q, want %q", ErrUpstreamUnavailable, cr, exp)})
		}
	default:
		herr := c.refusal(ctx, repoName, resp.StatusCode, hfStatusError(resp))
		if resp.StatusCode < http.StatusInternalServerError && resp.StatusCode != http.StatusTooManyRequests &&
			resp.StatusCode != http.StatusRequestTimeout {
			herr = hfFinalError{herr}
		}
		return fail(herr)
	}
	if err := checkHFResponse(resp, commit, entry, hops, want); err != nil {
		c.log.WarnContext(ctx, "huggingface file response refused", slog.String("repository", repoName),
			slog.Int64("offset", offset), slog.Any("error", err))
		return fail(hfFinalError{err})
	}
	return &hfAttempt{body: resp.Body, ctx: streamCtx, cancel: cancel, idle: idle, skip: skip}, nil
}

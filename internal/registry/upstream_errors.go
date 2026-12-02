package registry

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/spj/sindri/internal/db"
)

// UpstreamErrorKind is how an upstream request failed, as an operator would
// name it.
type UpstreamErrorKind string

const (
	// UpstreamErrorStatus means the upstream answered with an error status.
	UpstreamErrorStatus UpstreamErrorKind = "status"
	// UpstreamErrorTimeout means no answer, or no more bytes, in time.
	UpstreamErrorTimeout UpstreamErrorKind = "timeout"
	// UpstreamErrorTLS means the TLS handshake or certificate check failed.
	UpstreamErrorTLS UpstreamErrorKind = "tls"
	// UpstreamErrorTruncated means the body ended or broke before it was complete.
	UpstreamErrorTruncated UpstreamErrorKind = "truncated"
	// UpstreamErrorInvalid means a complete body that failed verification.
	UpstreamErrorInvalid UpstreamErrorKind = "invalid"
	// UpstreamErrorNetwork means the connection failed (refused, reset, DNS).
	UpstreamErrorNetwork UpstreamErrorKind = "network"
)

// UpstreamError is the last failure of a proxy repository's upstream. It holds
// the host only: never a URL, a header or a body.
type UpstreamError struct {
	OccurredAt time.Time
	Kind       UpstreamErrorKind
	// Status is the HTTP status for UpstreamErrorStatus, and zero otherwise.
	Status int
	Host   string
}

// RecordUpstreamError stores e as repo's last upstream failure unless a failure
// was stored less than a minute before e: the database throttles, so a burst
// costs one write across every replica. It reports whether a row was written.
func (r *Registry) RecordUpstreamError(ctx context.Context, repo string, e UpstreamError) (bool, error) {
	if r.q == nil {
		// A Registry without a database, as unit tests of the proxy client
		// build, has nowhere to record to. The record is best effort anyway.
		return false, nil
	}
	status := pgtype.Int4{}
	if e.Kind == UpstreamErrorStatus {
		status = pgtype.Int4{Int32: int32(e.Status), Valid: true} //nolint:gosec // an HTTP status fits
	}
	n, err := r.q.RecordProxyUpstreamError(ctx, db.RecordProxyUpstreamErrorParams{
		OccurredAt:   e.OccurredAt,
		Kind:         string(e.Kind),
		StatusCode:   status,
		UpstreamHost: e.Host,
		Repo:         repo,
	})
	if err != nil {
		return false, fmt.Errorf("recording upstream error of %s: %w", repo, err)
	}
	return n > 0, nil
}

// LastUpstreamError returns repo's last recorded upstream failure, or
// ErrNotFound when none was recorded. It says nothing about whether a later
// fetch succeeded: compare OccurredAt with RemoteCacheStats.LastFetched.
func (r *Registry) LastUpstreamError(ctx context.Context, repo string) (UpstreamError, error) {
	row, err := r.q.GetProxyUpstreamError(ctx, repo)
	if errors.Is(err, pgx.ErrNoRows) {
		return UpstreamError{}, ErrNotFound
	}
	if err != nil {
		return UpstreamError{}, fmt.Errorf("reading upstream error of %s: %w", repo, err)
	}
	return UpstreamError{
		OccurredAt: row.OccurredAt,
		Kind:       UpstreamErrorKind(row.Kind),
		Status:     int(row.StatusCode.Int32),
		Host:       row.UpstreamHost,
	}, nil
}

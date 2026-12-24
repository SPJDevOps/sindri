package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/model"
)

// TimelineKind is what one timeline entry records. The ledger contributes
// approve and revoke; the other entries are derived from the subject, its
// evidence, and Sindri's scans so the artifact page shows one story without a
// second event table.
type TimelineKind string

// The timeline kinds, in the order the database ranks them for tie-breaking.
const (
	TimelinePublished TimelineKind = "published"
	TimelineEvidence  TimelineKind = "evidence"
	TimelineScan      TimelineKind = "scan"
	TimelineApprove   TimelineKind = "approve"
	TimelineRevoke    TimelineKind = "revoke"
)

// MaxTimelinePage bounds one page of the artifact timeline.
const MaxTimelinePage = 100

// TimelineEvent is one entry of a subject's read-only timeline.
type TimelineEvent struct {
	Kind       TimelineKind
	At         time.Time
	Rank       int32
	SortID     string
	Repository string
	Stage      string
	Actor      string
	Reason     string
	// EvidenceType is the subject kind for a publish, else the evidence type
	// (scan for a Sindri scan).
	EvidenceType string
	MediaType    string
	Metadata     json.RawMessage
}

// TimelineCursor is where the next page starts: the last entry of the
// previous page. The tuple matches the query's ORDER BY.
type TimelineCursor struct {
	At   time.Time
	Rank int32
	ID   string
}

// TimelineParams asks for one page of a subject's timeline. Repositories is
// the names the caller may read: ledger events and repository-scoped evidence
// from any other repository are omitted. Subject-wide evidence is shown with
// the subject.
type TimelineParams struct {
	Digest       model.Digest
	Repositories []string
	Before       *TimelineCursor
	Limit        int
}

// Timeline returns one page of a subject's timeline newest first. It reads
// the ledger, evidence, and subject rows; it writes nothing.
func (s *Service) Timeline(ctx context.Context, p TimelineParams) ([]TimelineEvent, error) {
	if !p.Digest.Valid() {
		return nil, fmt.Errorf("%w: digest is required", ErrInvalidInput)
	}
	limit := p.Limit
	if limit <= 0 || limit > MaxTimelinePage {
		limit = MaxTimelinePage
	}
	repos := p.Repositories
	if repos == nil {
		repos = []string{}
	}
	params := db.ListSubjectTimelineParams{
		Digest:    p.Digest.String(),
		Repos:     repos,
		PageLimit: int32(limit), //nolint:gosec // G115: bounded by MaxTimelinePage
	}
	if p.Before != nil {
		params.BeforeAt = pgtype.Timestamptz{Time: p.Before.At, Valid: true}
		params.BeforeRank = pgtype.Int4{Int32: p.Before.Rank, Valid: true}
		params.BeforeID = pgtype.Text{String: p.Before.ID, Valid: true}
	}
	rows, err := s.q.ListSubjectTimeline(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("reading timeline of %s: %w", p.Digest, err)
	}
	out := make([]TimelineEvent, 0, len(rows))
	for _, row := range rows {
		out = append(out, TimelineEvent{
			Kind:         TimelineKind(row.Kind),
			At:           row.At,
			Rank:         row.SortRank,
			SortID:       row.SortID,
			Repository:   row.RepoName,
			Stage:        row.StageName,
			Actor:        row.Actor,
			Reason:       row.Reason,
			EvidenceType: row.EvidenceType,
			MediaType:    row.MediaType,
			Metadata:     json.RawMessage(row.Metadata),
		})
	}
	return out, nil
}

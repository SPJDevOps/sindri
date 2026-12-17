package registry

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/model"
)

// hfHistoryBatch is how many events one walk reads. A history that holds many
// branch creations takes more than one walk to fill a page.
const hfHistoryBatch = 100

// HFHistoryEntry is one commit in the history of a revision: a branch move that
// changed the tree. The same commit id appears again after a revert.
type HFHistoryEntry struct {
	Commit  string
	Actor   string
	Message string
	At      time.Time
}

// HFHistoryParams names a revision of a hosted repository id and a page of its
// history.
type HFHistoryParams struct {
	Repo string
	Kind model.HFKind
	ID   string
	Rev  string
	// Cursor is the Next of the page before, or zero for the first page.
	Cursor int64
	// Limit is the most entries to return.
	Limit int
}

// HFHistoryPage is a page of history, newest first. Next is zero on the last page.
type HFHistoryPage struct {
	Entries []HFHistoryEntry
	Next    int64
}

// HFHistory lists the commits that led to a revision, newest first, from the
// append-only record of ref moves. It shows nothing of an earlier repository or id
// of the same name. A cursor that is not an event of this id is ErrInvalidInput.
func (r *Registry) HFHistory(ctx context.Context, p HFHistoryParams) (HFHistoryPage, error) {
	repo, pkg, err := r.hfPackage(ctx, r.q, p.Repo, p.Kind, p.ID)
	if err != nil {
		return HFHistoryPage{}, err
	}
	rev, err := r.resolveHFRevision(ctx, r.q, pkg, p.Rev)
	if err != nil {
		return HFHistoryPage{}, err
	}
	// Events carry the id as their writer spelled it, so they are matched on the
	// normalized name, like the package itself.
	floor, err := r.q.HFHistoryFloor(ctx, db.HFHistoryFloorParams{Repository: repo.Name, Package: pkg.NormalizedName})
	if err != nil {
		return HFHistoryPage{}, fmt.Errorf("finding where the history of %s begins: %w", p.ID, err)
	}

	start := p.Cursor
	if start == 0 {
		arg := db.HFHistoryStartParams{Repository: repo.Name, Package: pkg.NormalizedName, FloorID: floor, Commit: rev.Commit}
		switch rev.RefKind {
		case "branch":
			arg.Branch = rev.Ref
		case "tag":
			arg.Tag = rev.Ref
		}
		start, err = r.q.HFHistoryStart(ctx, arg)
		if errors.Is(err, pgx.ErrNoRows) {
			return HFHistoryPage{}, nil
		}
		if err != nil {
			return HFHistoryPage{}, fmt.Errorf("finding commit %s in the history of %s: %w", rev.Commit, p.ID, err)
		}
	}

	var page HFHistoryPage
	for {
		rows, err := r.q.WalkHFHistory(ctx, db.WalkHFHistoryParams{
			StartID: start, Repository: repo.Name, Package: pkg.NormalizedName, FloorID: floor, MaxRows: hfHistoryBatch,
		})
		if err != nil {
			return HFHistoryPage{}, fmt.Errorf("reading the history of %s: %w", p.ID, err)
		}
		if len(rows) == 0 {
			return HFHistoryPage{}, fmt.Errorf("%w: the history cursor is not one of this repository", ErrInvalidInput)
		}
		full := len(rows) == hfHistoryBatch
		for i, row := range rows {
			last := i == len(rows)-1
			if last && full {
				// Whether anything precedes this event is not known yet: the next
				// walk starts at it.
				break
			}
			if !row.FromCommit.Valid && !last {
				// A branch created at a commit that was already there is a ref
				// operation. The move that follows here is the commit itself.
				continue
			}
			if len(page.Entries) == p.Limit {
				page.Next = row.ID
				return page, nil
			}
			page.Entries = append(page.Entries, HFHistoryEntry{
				Commit: row.ToCommit.String, Actor: row.Actor, Message: row.Message.String, At: row.At,
			})
		}
		if !full {
			return page, nil
		}
		start = rows[len(rows)-1].ID
	}
}

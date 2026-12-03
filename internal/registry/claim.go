package registry

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/model"
)

// ClaimRelease is the audit record of one name or scope claim an operator
// released from a hosted repository (SIN-56, ADR 24).
type ClaimRelease struct {
	// Name is what the operator asked to release: a package name or an npm @scope.
	Name string
	// Released is every package name whose row was deleted, sorted.
	Released   []string
	ReleasedBy string
	Reason     string
	ReleasedAt time.Time
}

// ReleaseClaim deletes the package rows that hold a name claim in a hosted npm
// or PyPI repository, so the name is unclaimed again and a virtual repository
// stops answering 404 for it. A claim outlives its last file (SIN-49), and a
// repository with promotion events cannot be deleted, so this is the only way
// to free a name published by mistake.
//
// name is a package name, or for npm a bare @scope, which releases every name
// in the scope. It refuses with ErrClaimInUse when any of those names still
// holds a version: delete the files first. It is ErrNotFound when no row holds
// the claim. The rows are locked in the same transaction that deletes them and
// records the audit row, so a publish racing the release either lands first and
// is refused here, or waits and recreates the claim.
func (r *Registry) ReleaseClaim(ctx context.Context, repoName, name, actor, reason string) (ClaimRelease, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return ClaimRelease{}, fmt.Errorf("%w: a name or @scope is required", ErrInvalidInput)
	}
	repo, err := r.q.GetRepositoryByName(ctx, repoName)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ClaimRelease{}, ErrNotFound
		}
		return ClaimRelease{}, fmt.Errorf("looking up repository %s: %w", repoName, err)
	}
	protocol := model.Protocol(repo.Protocol)
	if repo.Type != string(model.RepoTypeHosted) || (protocol != model.ProtocolNPM && protocol != model.ProtocolPyPI) {
		return ClaimRelease{}, fmt.Errorf("%w: %s is not a hosted npm or PyPI repository, the only kinds that hold name claims", ErrInvalidInput, repoName)
	}

	exact, scopePrefix := model.LowerASCII(name), ""
	if protocol == model.ProtocolNPM {
		if strings.HasPrefix(name, "@") && !strings.Contains(name, "/") {
			if len(name) < 2 {
				return ClaimRelease{}, fmt.Errorf("%w: %q is not a scope", ErrInvalidInput, name)
			}
			scopePrefix = exact + "/"
		}
	} else {
		exact = NormalizeName(protocol, name)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return ClaimRelease{}, fmt.Errorf("beginning release of %s: %w", name, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := r.q.WithTx(tx)

	rows, err := q.LockClaimRows(ctx, db.LockClaimRowsParams{
		RepoID: repo.ID, NormalizedName: exact, ScopePrefix: scopePrefix,
	})
	if err != nil {
		return ClaimRelease{}, fmt.Errorf("locking the claim on %s in %s: %w", name, repoName, err)
	}
	if len(rows) == 0 {
		return ClaimRelease{}, ErrNotFound
	}
	released := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.HasVersions {
			return ClaimRelease{}, fmt.Errorf("%w: %s in %s", ErrClaimInUse, row.NormalizedName, repoName)
		}
		released = append(released, row.NormalizedName)
	}
	for _, row := range rows {
		n, err := q.DeletePackageIfEmpty(ctx, row.ID)
		if err != nil {
			return ClaimRelease{}, fmt.Errorf("deleting the claim on %s: %w", row.NormalizedName, err)
		}
		if n == 0 {
			return ClaimRelease{}, fmt.Errorf("%w: %s in %s", ErrClaimInUse, row.NormalizedName, repoName)
		}
	}
	rec, err := q.InsertClaimRelease(ctx, db.InsertClaimReleaseParams{
		RepoID: repo.ID, Name: name, Released: released, ReleasedBy: actor, Reason: reason,
	})
	if err != nil {
		return ClaimRelease{}, fmt.Errorf("recording the release of %s: %w", name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return ClaimRelease{}, fmt.Errorf("committing release of %s: %w", name, err)
	}
	return claimReleaseFromRow(rec), nil
}

// ListClaimReleases lists the claim releases recorded for one repository,
// oldest first.
func (r *Registry) ListClaimReleases(ctx context.Context, repoName string) ([]ClaimRelease, error) {
	repo, err := r.q.GetRepositoryByName(ctx, repoName)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("looking up repository %s: %w", repoName, err)
	}
	rows, err := r.q.ListClaimReleases(ctx, repo.ID)
	if err != nil {
		return nil, fmt.Errorf("listing claim releases of %s: %w", repoName, err)
	}
	out := make([]ClaimRelease, 0, len(rows))
	for _, row := range rows {
		out = append(out, claimReleaseFromRow(row))
	}
	return out, nil
}

func claimReleaseFromRow(row db.RepositoryClaimRelease) ClaimRelease {
	return ClaimRelease{
		Name: row.Name, Released: row.Released, ReleasedBy: row.ReleasedBy,
		Reason: row.Reason, ReleasedAt: row.ReleasedAt,
	}
}

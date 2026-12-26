package registry

import (
	"context"
	"fmt"
	"strings"

	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/model"
)

// SearchHit is one row of global search (SIN-101). Kind says which query found
// it ("package", "tag", "version", "digest"); the other fields are the ones
// that kind has. Every row comes from a repository the caller may read, because
// the caller passes the readable names in and the queries are scoped to them.
type SearchHit struct {
	Kind       string
	Repository string
	Protocol   model.Protocol
	Package    string
	Display    string
	Name       string
	Digest     string
}

// SearchText returns packages, tags, and versions whose name or version matches
// q, by prefix and by substring, from the repositories named in repoNames. A
// name match is case-insensitive; the pattern is escaped so a typed % or _ is
// a character, not a wildcard.
func (r *Registry) SearchText(ctx context.Context, repoNames []string, q string, limit int32) ([]SearchHit, error) {
	if len(repoNames) == 0 || q == "" {
		return nil, nil
	}
	pattern, prefix := searchPatterns(q)
	// Planned per call: the generic plan Postgres would cache after five calls
	// misjudges both the readable set and the pattern (db.CustomPlans).
	rows, err := r.q.CustomPlans().SearchText(ctx, db.SearchTextParams{
		RepoNames: repoNames,
		Pattern:   pattern,
		Prefix:    prefix,
		PageLimit: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("searching names: %w", err)
	}
	hits := make([]SearchHit, 0, len(rows))
	for _, row := range rows {
		hits = append(hits, SearchHit{
			Kind:       row.Kind,
			Repository: row.Repository,
			Protocol:   model.Protocol(row.Protocol),
			Package:    row.Package,
			Display:    row.Display,
			Name:       row.Name,
			Digest:     row.Digest,
		})
	}
	return hits, nil
}

// SearchDigestPlacements returns the readable repositories that place a digest
// whose text starts with prefix. It reads placements only, so an absent digest
// and one placed solely in a repository the caller may not read give the same
// empty answer (invariant I2).
func (r *Registry) SearchDigestPlacements(ctx context.Context, repoNames []string, prefix string, limit int32) ([]SearchHit, error) {
	if len(repoNames) == 0 || prefix == "" {
		return nil, nil
	}
	rows, err := r.q.SearchDigestPlacements(ctx, db.SearchDigestPlacementsParams{
		RepoNames: repoNames,
		Prefix:    prefix,
		PageLimit: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("searching digests: %w", err)
	}
	hits := make([]SearchHit, 0, len(rows))
	for _, row := range rows {
		hits = append(hits, SearchHit{
			Kind:       "digest",
			Repository: row.Repository,
			Protocol:   model.Protocol(row.Protocol),
			Digest:     row.Digest,
		})
	}
	return hits, nil
}

// FindVersion returns an exact package version of a protocol in the readable
// repositories. A version whose every file is gone is not a hit, because it has
// nothing left to show (SIN-65).
func (r *Registry) FindVersion(ctx context.Context, repoNames []string, protocol model.Protocol, normalizedName, version string, limit int32) ([]SearchHit, error) {
	if len(repoNames) == 0 || normalizedName == "" || version == "" {
		return nil, nil
	}
	rows, err := r.q.FindVersion(ctx, db.FindVersionParams{
		RepoNames:      repoNames,
		Protocol:       string(protocol),
		NormalizedName: normalizedName,
		Version:        version,
		PageLimit:      limit,
	})
	if err != nil {
		return nil, fmt.Errorf("finding version: %w", err)
	}
	hits := make([]SearchHit, 0, len(rows))
	for _, row := range rows {
		hits = append(hits, SearchHit{
			Kind:       "version",
			Repository: row.Repository,
			Protocol:   model.Protocol(row.Protocol),
			Package:    row.Package,
			Display:    row.Display,
			Name:       row.Version,
		})
	}
	return hits, nil
}

// FindTag returns an exact image tag in the readable repositories. The tag row
// is itself the placement check: a tag that only an unreadable repository holds
// is not in repoNames and cannot be returned.
func (r *Registry) FindTag(ctx context.Context, repoNames []string, normalizedName, tag string, limit int32) ([]SearchHit, error) {
	if len(repoNames) == 0 || normalizedName == "" || tag == "" {
		return nil, nil
	}
	rows, err := r.q.FindTag(ctx, db.FindTagParams{
		RepoNames:      repoNames,
		NormalizedName: normalizedName,
		TagName:        tag,
		PageLimit:      limit,
	})
	if err != nil {
		return nil, fmt.Errorf("finding tag: %w", err)
	}
	hits := make([]SearchHit, 0, len(rows))
	for _, row := range rows {
		hits = append(hits, SearchHit{
			Kind:       "tag",
			Repository: row.Repository,
			Protocol:   model.Protocol(row.Protocol),
			Package:    row.Package,
			Display:    row.Display,
			Name:       row.Name,
			Digest:     row.Digest,
		})
	}
	return hits, nil
}

// searchPatterns builds the ILIKE patterns for q. The queries escape with "!",
// so a literal !, %, or _ is doubled or prefixed and a typed wildcard stays a
// character.
func searchPatterns(q string) (pattern, prefix string) {
	q = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(q)
	return "%" + q + "%", q + "%"
}

//go:build integration

package db_test

import (
	"testing"

	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/testsupport"
)

// Postgres plans a named prepared statement with its parameters for the first
// five executions, then may switch to one generic plan for every later call.
// For global search that plan assumes a ten-row readable set and a selective
// pattern, and a broad query such as "pkg-00" then runs several times slower
// (the search dropdown missed its budget on main this way). CustomPlans keeps
// such a query off the named-statement cache, so no generic plan can exist.
func TestCustomPlans_SearchTextLeavesNoPreparedStatement(t *testing.T) {
	for _, tc := range []struct {
		name   string
		custom bool
		want   int
	}{
		// The control shows the check can see a cached statement at all.
		{name: "default queries prepare and cache the statement", custom: false, want: 1},
		{name: "custom plans prepare nothing", custom: true, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := testsupport.MigratedDB(t)
			conn, err := database.Pool().Acquire(t.Context())
			if err != nil {
				t.Fatalf("acquiring a connection: %v", err)
			}
			defer conn.Release()

			q := db.New(conn)
			if tc.custom {
				q = q.CustomPlans()
			}
			// Past the five custom plans after which Postgres may go generic.
			for i := range 7 {
				if _, err := q.SearchText(t.Context(), db.SearchTextParams{
					RepoNames: []string{"a", "b"}, Pattern: "%x%", Prefix: "x%", PageLimit: 8,
				}); err != nil {
					t.Fatalf("SearchText call %d: %v", i+1, err)
				}
			}

			var cached int
			if err := conn.QueryRow(t.Context(),
				`SELECT count(*) FROM pg_prepared_statements WHERE statement LIKE '-- name: SearchText %'`,
			).Scan(&cached); err != nil {
				t.Fatalf("reading pg_prepared_statements: %v", err)
			}
			if cached != tc.want {
				t.Errorf("prepared SearchText statements on the connection = %d, want %d", cached, tc.want)
			}
		})
	}
}

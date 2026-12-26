package db

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// CustomPlans returns Queries whose statements Postgres plans with their
// actual parameters on every call.
//
// By default pgx prepares and caches each statement by name. Postgres plans a
// named statement with its parameters for the first five executions, then may
// switch to a generic plan that knows nothing of them. For most queries that
// is fine. For a query whose best plan depends on the parameters, it is not:
// global search's generic plan assumes the readable set holds ten
// repositories and the pattern is selective, so a broad pattern over hundreds
// of repositories runs per-repository index lookups instead of one scan, and
// takes several times as long. Use CustomPlans for such a query only. It
// sends the statement unnamed, which Postgres never caches, at the cost of
// planning it each time.
func (q *Queries) CustomPlans() *Queries {
	return &Queries{db: customPlans{q.db}}
}

// customPlans runs every statement in pgx's exec mode: the extended protocol
// with the unnamed statement, so no named statement and no generic plan.
type customPlans struct{ DBTX }

func (c customPlans) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return c.DBTX.Exec(ctx, sql, withExecMode(args)...)
}

func (c customPlans) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return c.DBTX.Query(ctx, sql, withExecMode(args)...)
}

func (c customPlans) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return c.DBTX.QueryRow(ctx, sql, withExecMode(args)...)
}

// withExecMode puts the mode first, where pgx reads per-query options.
func withExecMode(args []any) []any {
	return append([]any{pgx.QueryExecModeExec}, args...)
}

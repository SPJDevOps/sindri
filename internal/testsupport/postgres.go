//go:build integration

package testsupport

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/spj/sindri/internal/db"
)

// postgresImage matches the version deploy/compose/docker-compose.yml runs, so
// that a test passing here means the same thing in development.
const postgresImage = "postgres:18-alpine"

// StartPostgres starts Postgres and returns its connection URL, stopping the
// container when the test finishes.
func StartPostgres(t *testing.T) string {
	t.Helper()

	container, err := startContainer(t, t.Context(), runPostgres)
	testcontainers.CleanupContainer(t, container)
	if err != nil {
		t.Fatalf("starting Postgres: %v", err)
	}

	url, err := container.ConnectionString(t.Context(), "sslmode=disable")
	if err != nil {
		t.Fatalf("resolving the Postgres URL: %v", err)
	}
	return url
}

// runPostgres starts the Postgres every helper here uses.
func runPostgres(ctx context.Context) (*tcpostgres.PostgresContainer, error) {
	return tcpostgres.Run(ctx, postgresImage,
		tcpostgres.WithDatabase("sindri"),
		tcpostgres.WithUsername("sindri"),
		tcpostgres.WithPassword("sindri"),
		// The log line says Postgres is ready; the port wait says Docker
		// has published the mapping. Docker Desktop can report the first
		// before the second, which surfaced as an intermittent
		// `port "5432/tcp" not found` once several suites ran at once.
		testcontainers.WithWaitStrategy(
			wait.ForAll(
				wait.ForLog("database system is ready to accept connections").WithOccurrence(2),
				wait.ForListeningPort("5432/tcp"),
			).WithDeadline(2*time.Minute),
		),
	)
}

// DBOptions returns pool options pointed at url.
func DBOptions(url string) db.Options {
	return db.Options{URL: url, MaxConns: 4, ConnectTimeout: 10 * time.Second}
}

// shared is one Postgres container per test binary, from which every
// MigratedDB call carves a database of its own. A container per test is the
// isolation StartPostgres gives; a database per test is the same isolation for
// the suites that need dozens of them, without a container start each.
var shared struct {
	once sync.Once
	url  string
	err  error
	n    atomic.Int64
}

// MigratedDB returns a pool on a new, fully migrated database of its own,
// closed when the test finishes. The container behind it is shared by the test
// binary and reaped by testcontainers when the process exits.
func MigratedDB(t *testing.T) *db.DB {
	t.Helper()
	return MigratedDBTraced(t, nil)
}

// MigratedDBTraced is MigratedDB with tracer seeing every query on the
// returned pool, for tests that count queries. Migrations run untraced.
func MigratedDBTraced(t *testing.T, tracer pgx.QueryTracer) *db.DB {
	t.Helper()
	return TemplateDB(t, "migrated", tracer, nil)
}

// templates holds one template database per name, built once per test
// binary. Cloning a template is a file copy inside Postgres, about a tenth
// of the cost of running every migration again, and the clone is a database
// of its own: a test still cannot see another test's rows.
var templates struct {
	mu   sync.Mutex
	urls map[string]string
	errs map[string]error
}

// TemplateDB returns a pool on a new database of its own, cloned from the
// template called name. The first call for a name builds the template: a
// fully migrated database that build, when not nil, then fills. Every later
// call for that name clones it. build must leave the same rows whichever test
// calls first, since only the first call runs it.
func TemplateDB(t *testing.T, name string, tracer pgx.QueryTracer, build func(context.Context, *db.DB) error) *db.DB {
	t.Helper()
	opts := DBOptions(templateClone(t, name, build))
	// The concurrency suites hold a transaction open while another writer
	// runs, so they need more than the default handful of connections.
	opts.MaxConns = 12
	opts.Tracer = tracer
	database, err := db.Open(t.Context(), opts)
	if err != nil {
		t.Fatalf("opening the test database: %v", err)
	}
	t.Cleanup(database.Close)
	return database
}

// templateClone returns the URL of a new clone of the template called name,
// building the template first if this is the first call for name.
func templateClone(t *testing.T, name string, build func(context.Context, *db.DB) error) string {
	t.Helper()
	templates.mu.Lock()
	// Held across the clone as well as the build: CREATE DATABASE refuses a
	// template that another session is connected to, so no clone may overlap
	// the build, and serial clones keep that true without a retry.
	defer templates.mu.Unlock()
	if templates.urls == nil {
		templates.urls = map[string]string{}
		templates.errs = map[string]error{}
	}
	if err, ok := templates.errs[name]; ok {
		t.Fatalf("template database %q: %v", name, err)
	}
	if _, ok := templates.urls[name]; !ok {
		// The template outlives the test that builds it, so the build must
		// not stop with that test's context.
		ctx := context.WithoutCancel(t.Context())
		u, err := buildTemplate(ctx, DatabaseURL(t), build)
		if err != nil {
			templates.errs[name] = err
			t.Fatalf("template database %q: %v", name, err)
		}
		templates.urls[name] = u
	}
	return createDatabase(t, templates.urls[name])
}

// buildTemplate migrates the empty database at url, runs build on it, and
// closes every connection to it so that it can serve as a template.
func buildTemplate(ctx context.Context, url string, build func(context.Context, *db.DB) error) (string, error) {
	opts := DBOptions(url)
	if err := db.Migrate(ctx, opts, nil); err != nil {
		return "", fmt.Errorf("migrating: %w", err)
	}
	if build == nil {
		return url, nil
	}
	database, err := db.Open(ctx, opts)
	if err != nil {
		return "", fmt.Errorf("opening: %w", err)
	}
	defer database.Close()
	if err := build(ctx, database); err != nil {
		return "", fmt.Errorf("building: %w", err)
	}
	return url, nil
}

// DatabaseURL returns the URL of a new, empty database of its own on the
// shared container, for a test that runs migrations itself, as serve does.
func DatabaseURL(t *testing.T) string {
	t.Helper()
	return createDatabase(t, "")
}

// createDatabase creates a new database of its own on the shared container
// and returns its URL. With template set to another database's URL, the new
// database is a copy of that one; with template empty, it is empty.
func createDatabase(t *testing.T, template string) string {
	t.Helper()
	shared.once.Do(func() {
		// The container outlives any one test, so it cannot take a test's
		// context; testcontainers' reaper stops it with the process.
		ctx := context.Background()
		container, err := startContainer(t, ctx, runPostgres)
		if err != nil {
			shared.err = fmt.Errorf("starting shared Postgres: %w", err)
			return
		}
		shared.url, shared.err = container.ConnectionString(ctx, "sslmode=disable")
	})
	if shared.err != nil {
		t.Fatalf("%v", shared.err)
	}

	admin, err := pgx.Connect(t.Context(), shared.url)
	if err != nil {
		t.Fatalf("connecting to shared Postgres: %v", err)
	}
	defer func() { _ = admin.Close(context.WithoutCancel(t.Context())) }()

	name := fmt.Sprintf("t%d_%d", os.Getpid(), shared.n.Add(1))
	stmt := "CREATE DATABASE " + name
	if template != "" {
		tu, err := url.Parse(template)
		if err != nil {
			t.Fatalf("parsing the template URL: %v", err)
		}
		// Names here are only ever ones createDatabase generated.
		stmt += " TEMPLATE " + strings.TrimPrefix(tu.Path, "/")
	}
	if _, err := admin.Exec(t.Context(), stmt); err != nil {
		t.Fatalf("creating database %s: %v", name, err)
	}

	u, err := url.Parse(shared.url)
	if err != nil {
		t.Fatalf("parsing the shared Postgres URL: %v", err)
	}
	u.Path = "/" + name
	return u.String()
}

# Working agreement for Sindri

Read this first. It records decisions that are **already made**, so that sessions spend
their effort on the problem rather than re-deciding the stack.

- **What we are building and why:** [pitch.md](pitch.md)
- **How it is designed:** [ARCHITECTURE.md](ARCHITECTURE.md) — the source of truth for
  schema, package boundaries, and the five invariants
- **What to build next:** [roadmap.md](roadmap.md) — work one milestone at a time
- **Why a decision was made:** [docs/adr/](docs/adr/)

## Starting a session

1. Read the milestone in `roadmap.md`. Build only that milestone.
2. Work on a branch named for it, for example `m3-oci-adapter`.
3. Read the invariants in `ARCHITECTURE.md` section 2 before touching a read path.
4. Finish with the milestone's gate commands actually run, not described.

## Locked technical choices

Do not substitute these without an ADR.

| Concern | Choice | Why |
|---|---|---|
| Language | Go, latest stable | Single binary, no runtime deps, Kubernetes-adjacent |
| Router | `chi` | Stdlib `ServeMux` cannot express OCI paths whose name segment contains slashes mid-path |
| Database | Postgres via `pgx/v5` | Only supported store; jsonb and views carry real weight here |
| Queries | `sqlc` | Typed, reviewable SQL; no ORM |
| Migrations | `goose`, embedded via `embed.FS` | Upgrade is replacing one binary |
| Object storage | `aws-sdk-go-v2` | S3-compatible covers MinIO, Ceph, and the clouds |
| CLI | `cobra` | Subcommand tree; config through `yaml.v3`, **not** viper |
| Logging | `log/slog` | Stdlib, structured, no dependency |
| Metrics | `prometheus/client_golang` | Expected by the target audience |
| OCI types | `opencontainers/image-spec` | Never hand-roll manifest JSON |
| Signature verification | `sigstore/sigstore-go` | The verification half of Sigstore, bundles and TUF included; ADR 36 |
| Xet hashing | `zeebo/blake3` | Keyed BLAKE3 for Xet upload verification; ADR 37 |
| Xet decompression | `pierrec/lz4/v4` | LZ4 frames inside Xet xorbs; ADR 37 |
| Auth | `coreos/go-oidc` + `x/oauth2` | Correct token and JWKS handling |
| Tests | `testcontainers-go` | Real Postgres and MinIO, not fakes |
| UI | Go templates + htmx, embedded | A Node build would break the single-binary promise |

## Code conventions

**Dependency direction is inward, always.** `proto/*` and `api` depend on `registry`,
`lifecycle`, `auth`. Those depend on `cas`, `db`, `model`. `cas` depends on `storage`.
Nothing in `storage`, `cas`, or `model` may import an adapter. This one-way rule is what
makes a third protocol cheap, so a cycle is a design error, not a lint warning.

**Context first.** Every function doing I/O takes `ctx context.Context` first. No
`context.Background()` below `main` and tests.

**Errors wrap.** `fmt.Errorf("reading manifest %s: %w", digest, err)`. Compare with
`errors.Is` and `errors.As`, never `==`. Sentinel errors in the package that owns the
concept.

**No naked returns**, no `interface{}`/`any` where a type works, no panics outside
`main` and impossible-state assertions. One sanctioned exception: an adapter whose
streamed response fails after headers are sent calls `panic(http.ErrAbortHandler)`,
net/http's way to cut the connection so the client cannot mistake a bad body for a
complete one. The server's recoverer passes that value through (ADR 14).

**Digests are a type**, not a `string`. Parse and validate at the edge so that internal
code cannot receive a malformed digest.

**Table-driven tests** with named cases. Test names state the behaviour:
`TestResolve_HostedMemberWinsOverProxy`.

**Every backend passes the same suite.** When there are two implementations of an
interface, there is one test suite parameterised over them, not two suites that drift. The
storage suite lives in `internal/storage/storagetest` and is run per backend by
`internal/storage/conformance_integration_test.go`. Test fakes run it too, so a fake cannot
behave differently from the thing it fakes.

**Full-stack integration tests live in `cmd/sindri`** and run `serve` through the same
wiring as the binary (`wire.go`), with seams for reload signals, the bound address, the
blob store, and the identity provider. The stub provider is `internal/auth/oidctest`.

**Integration tests get their dependencies from `internal/testsupport`**, which is built
only under the `integration` tag and starts real Postgres and real MinIO through
testcontainers. Prefer `testsupport.MigratedDB(t)`, a fresh migrated database on one
container shared by the test binary, or `DatabaseURL(t)` when `serve` migrates;
`StartPostgres` costs a container per test. `MigratedDB` clones a template migrated
once per binary; `TemplateDB(t, name, tracer, build)` does the same for a template
that `build` fills, for fixtures too slow to write per test (the UI's large seed).
CI splits the integration packages across four jobs (`scripts/integration_shard.py`,
ADR 38); every package lands in one, so a new one needs no listing. Container images are pinned there; MinIO
comes from `bitnamilegacy/minio` because neither Docker Hub nor `quay.io` serves MinIO's
own images to anonymous pulls any more. See ADR 11 before changing that pin.

## Configuration rules

There is **one** configuration file and one loader, extended by section over time: M1 adds
server settings, M7 adds `repos:`, `lifecycle:`, and `defaults:`, M8a adds `worker:`. Never a second
configuration system, and never a separate simplified file for small deployments.

The short form desugars into the long form **one-way and totally**. Loading produces long
form; nothing downstream may branch on which spelling was written. A golden test asserts
both spellings of one setup produce identical internal trees, and that test is the only
thing keeping two spellings from becoming two parsers.

Sugar may make hosted, proxy, and virtual repositories cheap to declare. It may never make
them invisible: that separation is the dependency-confusion defence. See
ARCHITECTURE.md section 8 and ADR 7.

There are two golden tests. `TestManifests_ShortAndLongFormsAreIdentical` compares the
loaded trees. `TestReconcile_ShortAndLongFormsProduceIdenticalDatabaseState` compares the
database each form produces. A new configuration field is not done until
`testdata/config/sindri.yaml` and `testdata/manifests/` both use it. The exception is
server-level settings (`listen`, `storage`, `database`, `log`, `auth`, `worker`,
`scanning`, `notifications`, `signatures`, `ui`, `admission`, `publicUrl`): manifests describe repositories and lifecycle, so these have
no manifest form and appear in `testdata/config/sindri.yaml` only.

The reconciler owns rows with `managed_by = config`, and records which trigger owns
each (`serve --config` or `sindri apply`). The API, the reconciler, and the two
triggers never change a row another owns, except that an administrator may delete
through the API a repository `sindri.yaml` no longer lists. The reconciler never
deletes without `--prune` (ADR 17).

## Security rules

This is a registry. Supply-chain security is the product, so these are not style points.

1. **Never serve bytes by digest alone.** Check placement first, every time. See invariant
   I2. This is the easiest severe bug to introduce here, because deduplication makes every
   tenant's blobs physically present for every other tenant.
2. **Never trust a client-supplied digest.** Hash the bytes, compare, and only then commit
   to the content-addressed key.
3. **Never let a proxy shadow a hosted name.** See the name-claim rule. The regression test
   guarding it does not get deleted or relaxed.
4. **Never log credentials, tokens, or full request bodies.** Log a request id.
5. **Validate at write time**, not on the download path.
6. `gosec` findings are bugs. Fix them or annotate with a written justification.
7. **Every route authorizes through `auth.Authorize`.** There is no anonymous path in
   v1, and a new route that skips the check is a security bug, not an omission
   (ADR 18). Group membership comes from the caller's token on each request; never
   store or cache it. One sanctioned exception: npm's two login routes, which npm
   calls with no credential header. They expose no repository data, and a named
   route-walk case guards them (ADR 24). A second: the Hugging Face upload byte
   routes (LFS `PUT`s and completion, and the Xet CAS routes). They bypass the OIDC
   and machine-token verifier and are authorized by a Sindri-signed URL or token
   minted after `auth.Authorize`. They only stage hash-checked bytes and place
   nothing; only the authorized commit places (ADR 37).
   `TestRouteWalk_OnlyHuggingFaceUploadBytesSkipBearerAuth` guards the list.
8. **The UI is read-only and shows only what the caller may read.** Every page
   authorizes like the API and answers 404 for a repository the caller cannot
   read. Artifact pages check placement first. Templates carry no inline
   script, style, or event handlers: the Content-Security-Policy is `'self'`
   only, and a test enforces it (ADR 21). One sanctioned exception: the
   "sign-in is not configured" page, which `internal/auth` serves before
   sign-in and so cannot load the UI's stylesheet. It carries one inline
   stylesheet, admitted by a sha256 hash in its own `default-src 'none'`
   policy, and a test recomputes the hash.

## Operational rules

- Background work goes through a **queue table**, even while the worker runs in the same
  process. That is what keeps the split serve modes (`serve --api-only` / `--worker-only`, a flag, not config) honest (ADR 20, ADR 39).
- **Record write intent before touching bytes.** Every write goes through `cas`, whose
  `Reserver` touches `blobs.last_seen_at` before bytes are written or a dedup check relies
  on them. A new write path that bypasses it races the garbage collector and loses data
  (ADR 19). Delete bytes only in `internal/gc`.
- **Per-process state is cache only.** Anything a second replica must see goes to
  Postgres: upload sessions live in `upload_sessions`, running processes in `instances`,
  the job queue in `jobs`. Browser sign-in state lives in cookies, never in a replica.
  A new field on a struct that holds request state across requests is a bug until proven
  a cache (ADR 39).
- Protocol adapters translate errors to their own specified shapes at the edge. An OCI
  client needs the OCI error body; a generic JSON error breaks real clients.
- Migrations apply on startup and must be backward compatible for one version, so a
  rollback does not need a database restore.

## Commands

```bash
make help              # list targets
make build             # ./bin/sindri
make test              # unit tests, race detector
make test-integration  # needs Docker
make lint              # gofmt check, go vet, golangci-lint
make docs              # build the docs site into ./site; fails on a broken link
make reference         # regenerate docs/configuration.md's server tables from internal/config
make ui-seed           # seed the make-up database with 500 repos, 50,000 packages
make up / make down    # local Postgres, MinIO, and Dex
make run               # build and serve against them, UI sign-in included
make ha-gate           # three API pods and a worker on kind (needs Docker, kind, kubectl, helm)
make ci                # what CI runs
make tools             # install golangci-lint v2, sqlc, goreleaser, mdbook, lychee
```

## Local development ports

Compose binds high host ports so it never fights whatever else you are running.

| Service | Host port | Override |
|---|---|---|
| Postgres | 55432 | `SINDRI_PG_PORT` |
| MinIO S3 API | 59000 | `SINDRI_S3_PORT` |
| MinIO console | 59001 | `SINDRI_S3_CONSOLE_PORT` |
| Dex (UI sign-in) | 5556 | fixed: the port is part of the token issuer |

Credentials are `sindri` / `sindri` for Postgres and `sindri` /
`sindri-dev-secret` for MinIO, which creates the `sindri-blobs` bucket on startup. These
are development-only values and must never appear in a deployment manifest.

`make run` serves `deploy/compose/sindri.yaml` against that stack. Dex signs every browser
in as an example user in `authors`, who administers the server; that is what makes the
UI usable from source. `TestDevelopmentStacks_SindriAndDexAgreeOnSignIn` keeps the dev
and quickstart configurations in step with their Dex.

`make lint` runs with the `integration` build tag set in `.golangci.yml`, so the suites
that touch real infrastructure are linted with everything else.

**golangci-lint must be v2.** The v2 configuration format is incompatible with v1, so a v1
binary on your `PATH` will reject `.golangci.yml`. Install v2 into its own `GOBIN` if you
need v1 for another project.

## Writing an ADR

Any decision a future session might reopen gets one. Copy the numbering, keep it to a
page, and state what was rejected and why. Rejected alternatives are the part that saves
the next session's time.

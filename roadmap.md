# Sindri Roadmap

This is the build plan. It turns [pitch.md](pitch.md) into ordered milestones, each small
enough for one focused working session and each ending in a gate you can **run** rather
than eyeball.

Design lives in [ARCHITECTURE.md](ARCHITECTURE.md). Conventions live in
[CLAUDE.md](CLAUDE.md). Decisions live in [docs/adr/](docs/adr/).

---

## How to use this document

**One milestone per session, one branch per milestone.** Start a session by naming the
milestone: "implement M3 from roadmap.md". Do not start M4 in the same branch as M3.

**The gate is the definition of done.** Every milestone ends with commands. If the
commands do not pass, the milestone is not finished, regardless of how complete the code
looks.

**Milestones are ordered by dependency, not by preference.** M3 needs M2's spine. M5 needs
two working adapters to have anything to resolve between. Do not reorder without reading
what the later gate actually requires.

**Vertical slices.** Each milestone from M1 onward leaves the system runnable and
demonstrable. There is no milestone whose output is only internal plumbing you cannot
exercise.

### Definition of done, every milestone

- [ ] The milestone's gate commands pass locally
- [ ] `make ci` is green, and CI is green on the pull request
- [ ] New decisions are written up as an ADR in `docs/adr/`
- [ ] `ARCHITECTURE.md` updated if the schema or a component boundary changed
- [ ] `CLAUDE.md` updated if a convention changed
- [ ] This file's milestone checklist is ticked

---

## Scope of v1

| Area | In v1 | Deferred |
|---|---|---|
| Protocols | OCI, PyPI | npm, Maven, Helm |
| Repository types | hosted, proxy, virtual | — |
| Storage | filesystem, S3-compatible | GCS, Azure |
| Deployment | single binary, Docker Compose | `--api-only`/`--worker-only`, Helm chart |
| Identity | subjects, ownership, provenance | — |
| Lifecycle | stages, promotion, gates | time-based auto-promotion |
| Evidence | attach and list SBOMs, signatures | running scanners, verifying signatures |
| Config | YAML kinds, reconciler, drift report | Git-polling operator, webhooks |
| Auth | OIDC login, basic RBAC | SAML, LDAP, fine-grained per-path ACLs |
| UI | read-only browse | administration in the browser |

**Why these deferrals.** npm, Maven, and Helm are deferred because the point of the shared
core is that a third adapter is cheap; two adapters prove the abstraction and a fifth only
proves it again at four times the cost. The split serve modes are deferred because the
queue-table design in M8 is what makes them trivial, and shipping them earlier means
maintaining a scaling story nobody is using yet. Scanning is deferred because attaching
and gating on evidence is the hard, differentiating half; running Trivy is an integration
anyone can add later.

---

## Milestones

### M0 — Repository bootstrap ✅

**Goal.** Empty folder to green CI, with the design written down before the first line of
product code.

- [x] `git init`, `main` branch, Go module
- [x] `cmd/sindri` skeleton with `version` and `help`
- [x] `Makefile`: `build`, `test`, `lint`, `fmt`, `cover`, `tidy`, `up`, `down`, `ci`
- [x] `.golangci.yml` with a security-leaning linter set
- [x] GitHub Actions: lint, unit tests, cross-platform build
- [x] Apache 2.0 licence, README
- [x] `roadmap.md`, `ARCHITECTURE.md`, `CLAUDE.md`, first ADRs
- [x] Compose file with Postgres and MinIO for local development

**Gate.** Verified on 2026-09-21 with Go 1.27.1, Docker 29.8, Compose v5.5.1.
```bash
make ci                # gofmt, go vet, golangci-lint, race tests, build
./bin/sindri version   # prints build metadata
make up                # Postgres 18 and MinIO
docker compose -f deploy/compose/docker-compose.yml ps   # both healthy
make down
```

**Local ports.** Host ports default high so they do not collide with anything you already
run: Postgres on **55432**, the MinIO S3 API on **59000**, its console on **59001**.
Override with `SINDRI_PG_PORT`, `SINDRI_S3_PORT`, `SINDRI_S3_CONSOLE_PORT`. The MinIO
bucket `sindri-blobs` is created automatically by the `minio-init` one-shot service.

**Install the linter** with `make tools`. Sindri pins golangci-lint v2, whose config
format is not compatible with v1. If you already have v1 on your `PATH` it will reject
`.golangci.yml`, so install v2 into a separate `GOBIN` if you need to keep v1 for another
project.

**Before anything else:** the module path is currently `github.com/spj/sindri`. If the
repository will live somewhere else, change it now, while it costs one command:
```bash
go mod edit -module github.com/YOUR_ORG/sindri
grep -rl 'github.com/spj/sindri' --include='*.go' --include='Makefile' --include='*.yml' . \
  | xargs sed -i '' 's|github.com/spj/sindri|github.com/YOUR_ORG/sindri|g'
```

---

### M1 — Storage, CAS, and a process that boots ✅

**Goal.** `sindri serve` runs, connects to Postgres, and can store and retrieve a verified
blob on two different backends.

**Scope.**
- [x] Command tree with `cobra`; `serve` reads `sindri.yaml` with `${VAR:-default}`
  environment substitution
- [x] `storage.BlobStore` interface per ARCHITECTURE.md section 6
- [x] `fsstore`: content-addressed directory fan-out (`ab/cd/abcd...`) to avoid
  million-entry directories
- [x] `s3store` on `aws-sdk-go-v2`, tested against MinIO, path-style addressing
  configurable
- [x] `cas`: streaming digest computation, staged uploads, digest verification before
  commit, dedup on put
- [x] `db`: `pgx/v5` pool, `goose` migrations embedded via `embed.FS`, applied on startup
  under an advisory lock
- [x] `/healthz`, `/readyz` (readiness checks the database, and storage where the backend
  can be probed), `/metrics`, structured `slog` logging with a request id
- [x] Graceful shutdown on SIGTERM

Sindri's own default listen address is `:8080`, overridable, and the default development
database URL is `postgres://sindri:sindri@127.0.0.1:55432/sindri?sslmode=disable` to match
the Compose stack.

**Out of scope.** Any protocol adapter. Any notion of a repository.

**One config file, for the whole project's life.** M1 needs only `listen`, `storage`, and
`database`, but this is the same file and the same loader that M7 extends with `repos:`,
`lifecycle:`, and `defaults:`. Build it as a section-based schema with an unknown-key
error from the start. The alternative is that M7 arrives to find a throwaway format in
place and Sindri ships with two configuration systems, which is the most likely
self-inflicted wound in this roadmap. See ARCHITECTURE.md section 8.

**Watch out for.** Write staged bytes to a staging key and only rename to the
content-addressed key after the digest matches. A partially uploaded blob committed under
its claimed digest is corruption that every later integrity check will trust.

**Gate.** Verified on 2026-09-21 with Go 1.27.1, Docker 29.8, golangci-lint v2.13.2.
```bash
make up
make test                      # unit tests pass
make test-integration          # storage conformance suite passes on BOTH backends
./bin/sindri serve &           # starts, applies migrations
curl -fsS localhost:8080/healthz && curl -fsS localhost:8080/readyz
curl -fsS localhost:8080/metrics | head
```
The conformance suite is one table-driven test run twice, once per backend, via
testcontainers. Two suites that drifted apart would defeat the purpose.

It is `TestBlobStore_Conformance` in `internal/storage/conformance_integration_test.go`,
over a suite that lives in `internal/storage/storagetest`. The in-memory store that stands
in for a backend in higher-level tests runs the same suite, so a fake cannot drift from
the thing it fakes.

**What M1 decided.** Staged uploads became part of `storage.BlobStore` rather than a local
temporary file inside `cas` ([ADR 8](docs/adr/0008-staged-uploads-belong-to-the-blobstore.md)),
and the configuration loader was built in full rather than as a throwaway
([ADR 9](docs/adr/0009-one-configuration-loader-from-m1.md)). `cas` does not touch
Postgres: dedup is a `Stat` against the backend, and the `blobs` table stays in M2 where
this document puts it. The first migration is a documented baseline whose job is to prove
that embedded migrations apply on startup.

Two things changed outside the milestone's scope because they were broken: MinIO's images
are pinned rather than floating, and `make lint` now covers the `integration` build tag.
That pin has since moved twice as upstream closed anonymous pulls, first to `quay.io` and
then to `bitnamilegacy/minio` ([ADR 11](docs/adr/0011-minio-test-image-source.md)).

The `integration` job in `.github/workflows/ci.yml` is enabled from here.

---

### M2 — Domain spine and management API ✅

**Goal.** Repositories, packages, versions, and files are real rows, manageable over HTTP.

**Scope.**
- [x] Migrations for the placement layer: `repositories`, `repository_members`, `remotes`,
  `packages`, `versions`, `files`, `blobs`, `tags`, `manifest_children`
- [x] `sqlc` wired into `make generate`, typed queries in `internal/db`
- [x] `internal/registry`: publish, resolve, list, delete, enforcing invariant I1
- [x] `/api/v1` with repository CRUD, package and version listing, cursor pagination
- [x] One error model: stable machine-readable code, human message, request id
- [x] Static bearer-token auth as an explicit placeholder for M7, and a middleware seam that
  M7 fills rather than replaces
- [x] Placement check helper that every read path must call, per invariant I2

**Out of scope.** Protocols, proxying, lifecycle.

**Watch out for.** Introduce the placement check now, as the only way to reach a blob, even
though with one repository type it looks like pointless indirection. Adding it after two
adapters exist means auditing every handler instead of writing one function.

**Gate.** Verified on 2026-09-24 with Go 1.27.1, Docker 29.1, golangci-lint v2.13.2.
```bash
make generate
make test
make test-integration
make ci
```
An end-to-end test that, over HTTP only: creates a hosted repository, uploads a blob,
lists it, reads it back byte-identical, fails to read it via a *different* repository's
path with 404, and deletes it. That fourth assertion is invariant I2 and it is the
important one. See `TestAPI_PlacementGatesCrossRepoReads`.

---

### M3 — OCI adapter, hosted ✅

**Goal.** `docker push` and `docker pull` work against Sindri.

**Scope.**
- [x] `GET /v2/` version check
- [x] Blob upload: monolithic `POST`, chunked `PATCH`/`PUT` with correct `Range` and
  `Location` handling, `DELETE` of an upload session
- [x] Blob `GET`/`HEAD` with range support
- [x] Manifest `GET`/`HEAD`/`PUT`/`DELETE`, including image indexes and multi-arch
- [x] Tag listing with pagination and `Link` headers
- [x] `manifest_children` populated on every manifest push, covering index-to-manifest and
  manifest-to-layer edges
- [x] OCI-shaped error bodies with the specification's error codes
- [x] Struct types from `opencontainers/image-spec`; no hand-rolled manifest JSON

**Out of scope.** Proxying Docker Hub, referrers API, cross-repository blob mounts.

**Watch out for.** Chunked upload is where naive implementations fail conformance: offsets
must be tracked server-side, and the `Range` response header is inclusive of both bounds,
which is off by one from every Go slice you will write next to it.

**Gate.** Verified on 2026-09-24 with Go 1.27.1, Docker 29.8, golangci-lint v2.13.2.
Upstream distribution-spec conformance (`OCI_TEST_PUSH/PULL/CONTENT_MANAGEMENT`)
passed 60/60 (20 skipped: referrers and related). Docker Desktop needs
`host.docker.internal:8080` in `insecure-registries` for `docker push`; use
[`scripts/oci-docker-gate.sh`](scripts/oci-docker-gate.sh). Round-trip is also
covered by `TestOCI_PushPullAndPlacementGate`.
```bash
# create demo/app via /api/v1 (see scripts/oci-docker-gate.sh), then:
docker build -t host.docker.internal:8080/demo/app:1.0 testdata/demo
docker push  host.docker.internal:8080/demo/app:1.0
docker rmi   host.docker.internal:8080/demo/app:1.0
docker pull  host.docker.internal:8080/demo/app:1.0          # round-trips

# Upstream conformance, push + pull + content management workflows
./scripts/oci-conformance.sh
```
Check in the conformance invocation as a script so the next session does not reconstruct
it.

---

### M4 — PyPI adapter, hosted ✅

**Goal.** `twine upload` and `pip install` work against Sindri.

**Scope.**
- [x] PEP 503 HTML simple index, both the root listing and per-project pages
- [x] PEP 691 JSON index with correct content negotiation
- [x] PEP 503 name normalization, enforced as the uniqueness key
- [x] Upload via twine's multipart `POST`, including the `:action` field and hash fields
- [x] File download with correct content type and `Content-Length`
- [x] Metadata extraction from wheel `METADATA` and sdist `PKG-INFO`
- [x] `data-requires-python` and hash fragments on index links, since pip relies on both

**Out of scope.** Proxying pypi.org, which is M5. Yanking. Per-file GPG signatures.

**Watch out for.** Normalize on write and on read, and store the normalized form as the
key. Accepting `Foo.Bar` and `foo_bar` as two projects is the bug that makes the
name-claim rule in M5 unenforceable, and by then it is a data migration.

**Gate.** Verified on 2026-09-26. Create `internal` via `/api/v1` (see
[`scripts/pypi-twine-gate.sh`](scripts/pypi-twine-gate.sh)); PyPI repositories
are not auto-created (ADR 12). Round-trip is also covered by
`TestPyPI_UploadInstallAndPlacementGate`.
```bash
# create internal via /api/v1 (see scripts/pypi-twine-gate.sh), then:
python -m twine upload --repository-url http://localhost:8080/pypi/internal/upload \
  -u token -p "$SINDRI_TOKEN" dist/*

python -m venv /tmp/v && /tmp/v/bin/pip install \
  --index-url http://localhost:8080/pypi/internal/simple/ demo-package
/tmp/v/bin/python -c 'import demo_package; print(demo_package.__version__)'

curl -fsS -H 'Accept: application/vnd.pypi.simple.v1+json' \
  http://localhost:8080/pypi/internal/simple/demo-package/ | jq .
```
Or run the checked-in gate script:
```bash
./scripts/pypi-twine-gate.sh
```

**What M4 decided.** Hosted PyPI uses `files` placement (no `repository_blobs`),
does not auto-create repositories, keeps simple/download anonymous, and accepts
Basic on upload without validating identity until M7
([ADR 12](docs/adr/0012-pypi-hosted-adapter.md)). Downloads are served at
`/pypi/{repo}/packages/{project}/{filename}`.

An upload must prove what it is before it is placed: the wheel `METADATA` or
sdist `PKG-INFO`, the filename, and the form fields must agree on project and
version, and a claimed `sha256_digest` is checked against the received bytes.
A published file is immutable, so a re-upload of identical bytes is idempotent
and one with different bytes is 409 (a deleted file's name is later refused too, even with
identical bytes; see [ADR 13](docs/adr/0013-pypi-write-time-validation-and-immutable-files.md)). Adapter path markers (`simple`, `packages`,
`upload`, `blobs`, `manifests`, `tags`, `uploads`) are reserved repository name
segments, which is what makes a slash-containing repository name unambiguous to
route ([ADR 13](docs/adr/0013-pypi-write-time-validation-and-immutable-files.md)).
The gate script stamps a fresh version per run, because immutability plus
non-reproducible wheels would otherwise make it single-use.

The index describes itself and never the request: download links are
root-relative, so no `Host` header reaches a link. Index URLs are canonical
(a 301 onto the trailing-slash, normalized form), the root listing walks every
page rather than stopping at the first, content negotiation follows `q=` values,
and the JSON API declares api-version 1.1 (it carries PEP 700's `versions` and
`size`) while the HTML API carries a PEP 629 meta tag saying 1.0.

---

### M5 — Proxy and virtual repositories ✅

**Goal.** The three repository types work together, and dependency confusion is
structurally impossible.

**Scope.**
- [x] `remotes` configuration: upstream URL, positive and negative TTL. A credentials
  reference is stored and applied only to the upstream's own origin, but nothing supplies
  secrets yet, so the API rejects one: M5 proxies public upstreams only. The secret source
  is decided and lands in M7 ([ADR 15](docs/adr/0015-upstream-credentials-source-deferred-to-m7.md))
- [x] On-miss upstream fetch that streams to the client while caching into the CAS, so a
  large first pull is not serialised behind the write
- [x] Negative caching, upstream timeouts, and graceful behaviour when upstream is down but
  content is cached
- [x] `internal/resolve`: ordered member walk, first hit wins, invariant I5
- [x] The **name-claim rule** from ARCHITECTURE.md section 4
- [x] Reconciler-time rejection of lifecycle configuration on a proxy repository, invariant I4
- [x] Proxy support for both adapters: pypi.org and Docker Hub

**Out of scope.** Eager background mirroring. Cache eviction policy beyond TTL.

**Watch out for.** Upstream failure must not poison the cache, and a 404 must be cached
separately from a 503. Treating them alike either hammers a healthy upstream or hides a
package that appeared five minutes ago.

**Gate.** Verified on 2026-09-30. Decisions in
[ADR 14](docs/adr/0014-proxy-cache-and-virtual-resolution.md).
```bash
make test-integration
```
Integration tests that assert:
1. `pip install` through `proxy/pypi-public` succeeds against a stubbed upstream
2. The second install serves from cache with **zero** upstream requests, asserted on the
   stub's request count
3. A virtual repository with `[hosted/internal, proxy/pypi-public]` serves the hosted
   package when both members offer the same name
4. `TestDependencyConfusion_HostedNameIsNeverServedFromProxy`: upstream offers version
   `99.0.0` of a name the hosted member claims at `1.0.0`; resolution returns the hosted
   artifact and never contacts upstream
5. Applying a manifest that puts a lifecycle stage on a proxy repository fails validation

Test 4 is a permanent regression guard. It is named explicitly so that nobody deletes it
while "simplifying tests". Its OCI half is
`TestDependencyConfusion_OCIHostedImageIsNeverServedFromProxy`, guarded the same way.

The five items above were not enough on their own: the first M5 draft passed them while
hiding every uncached version of a proxied PyPI project, pinning proxied OCI tags forever,
and buffering whole layers in memory. The integration suite in `internal/resolve` also
covers, and each test was checked to fail with its bug reintroduced:
- refresh after TTL expiry (`TestProxyOCI_TagRefreshesAfterTTL`,
  `TestProxyPyPI_IndexListsUpstreamFilesAfterOneIsCached`)
- a 5xx never replacing a hit, and stale content served while upstream is down
  (`TestProxy_StaleIndexServedWhenUpstreamDown`)
- streaming, verification, HEAD and Range (`TestProxyOCI_BlobStreamsBeforeUpstreamFinishes`,
  `TestProxyOCI_BadBlobAbortsAndIsNotCached`, `TestProxy_BadDigestNotPlaced`,
  `TestProxyOCI_HeadAndRangeOnUncachedBlob`)
- the Docker Hub auth shape and credential scoping (`TestProxyOCI_BearerChallenge`,
  `TestProxyPyPI_CredentialsStayOnUpstreamOrigin`)

A stub cannot prove the real upstreams work, so the gate also includes a live check against
Docker Hub and pypi.org, with `make up`, `make build`, and `./bin/sindri serve` running:
```bash
curl -fsS -X POST localhost:8080/api/v1/repositories -H "Authorization: Bearer $SINDRI_TOKEN" \
  -d '{"name":"dockerhub","type":"proxy","protocol":"oci","upstream_url":"https://registry-1.docker.io","ttl_seconds":3600,"negative_ttl_seconds":300}'
curl -fsS -X POST localhost:8080/api/v1/repositories -H "Authorization: Bearer $SINDRI_TOKEN" \
  -d '{"name":"pypi-public","type":"proxy","protocol":"pypi","upstream_url":"https://pypi.org/simple","ttl_seconds":3600,"negative_ttl_seconds":300}'
docker pull host.docker.internal:8080/dockerhub/alpine:latest          # library/ added
docker pull host.docker.internal:8080/dockerhub/library/alpine:latest
pip install --index-url http://localhost:8080/pypi/pypi-public/simple/ requests
pip install --index-url http://localhost:8080/pypi/pypi-public/simple/ 'requests==2.31.0'  # other versions still listed
```

---

### M6 — Identity, lifecycle, and evidence ✅

**Goal.** The differentiating feature. Artifacts carry trust status, and promotion moves
no bytes.

**Scope.**
- [x] Migrations for the identity layer: `subjects`, `subject_owners`, `provenance`,
  `evidence`, `lifecycle_stages`, `promotion_gates`, `lifecycle_events`
- [x] `subjects` rows created on publish, with ownership and provenance capture from
  push-time metadata and headers
- [x] Stage definitions, ordered, organisation-configurable
- [x] `POST /api/v1/subjects/{digest}/promote` writing one append-only event
- [x] Gate evaluation before promotion: for example, no promotion to `prod` without an
  attached SBOM and signature
- [x] Evidence attach and list; evidence bodies stored as blobs in the CAS like anything else
- [x] Revocation as an event, never a delete
- [x] `GET /api/v1/decisions?digest=&environment=` returning an approval answer from the
  current-state view, on one indexed query
- [x] Invariant I4 enforced on the promotion path as well as at reconcile time

**Out of scope.** Running scanners. Cryptographic signature verification, which is
post-v1; v1 stores and gates on evidence presence and type.

**Watch out for.** Resist adding an `UPDATE` to `lifecycle_events` when a "current status"
query feels slow. The view plus an index is the answer. A mutable status column destroys
the audit trail that makes this feature worth building.

**Gate.** Verified on 2026-10-01 with Go 1.27.1, golangci-lint v2.13.2. Also smoke-tested
against `./bin/sindri serve` on the Compose stack.
```bash
make test-integration
```
An integration test that walks the whole story:
1. Push an image, confirm a `subjects` row with owner and provenance
2. Attach an SBOM as evidence
3. Attempt promotion to `prod`, which requires SBOM **and** signature: expect refusal
   naming the missing gate
4. Attach a signature, promote to `prod`: expect success
5. `GET /api/v1/decisions` for that digest and `prod`: approved; for an unrelated digest:
   denied
6. Revoke, then query again: denied, and the original approval event still present
7. **Assert the blob count in storage is unchanged across all of the above.** Invariant I3
   is only real if a test enforces it.

**What M6 decided.** Stages and gates are set through `PUT /api/v1/lifecycle/stages` until
M7's reconciler writes the same rows through the same call. The owner is the hosted
repository (`repository:<name>`), the only owner verifiable while pushes are anonymous.
A gate is "evidence of this type is present"; stage order is for display only. An
unknown environment is denied, not 404. The ledger is append-only in the database itself
(a trigger), and its foreign keys do not cascade, so a repository with promotion history
cannot be deleted ([ADR 16](docs/adr/0016-lifecycle-gates-and-evidence-in-v1.md)).

The gate is `TestLifecycle_PromotionStory` in `internal/api`. Step 7 is asserted in its
honest form: attaching evidence necessarily stores the document, so each attach must add
exactly one blob, and the refused promotion, the promotion, the decisions, and the
revocation must add zero, counted both in storage and in the `blobs` table. The
surrounding suite covers append-only enforcement, placement on the promotion path,
stage removal with history, repository deletion with history, the decision query's use of
the index, and, in `internal/resolve`, that proxy-cached content gets no subject and a
proxy repository cannot promote. Those two and the gate test were each checked to fail
with their bug reintroduced.

---

### M7 — Config as code, reconciler, OIDC and RBAC ✅

**Goal.** Governance as code, in a form a one-person team will actually write. Real
authentication. Guardrails teams cannot route around.

Read ARCHITECTURE.md section 8 in full before starting. This milestone is where the
project either stays light for small teams or acquires the ceremony it was built to avoid.

**Scope, configuration.**
- [x] Extend `sindri.yaml` from M1 with `repos:`, `lifecycle:`, and `defaults:` sections
- [x] **Short form** with type inference: `members` means virtual, `upstream` means proxy,
    neither means hosted, both is a named error
- [x] Virtual protocol inferred from members, with all members required to share one protocol
- [x] Named upstream presets: `pypi`, `dockerhub`, `ghcr`, `npm`, `maven-central`, pinned in
    the binary, each overridable by an explicit object
- [x] **Long form** `Repository` and `OrgPolicy` kinds, multi-document manifest directories
- [x] **One-way, total desugaring** into the long form; nothing downstream may branch on which
    form was written
- [x] `defaults:` keyed by repository type. No `extends:`, per ADR 7
- [x] Bare member names resolve locally; a prefix is required to cross a namespace boundary
- [x] `sindri config check`: static validation, no database, no server, errors naming file,
    line, and field
- [x] `sindri config show --expanded`: prints the desugared long form
- [x] `credentials:` section for proxy upstream secrets, with `${VAR}` substitution, per
    [ADR 15](docs/adr/0015-upstream-credentials-source-deferred-to-m7.md): a config-backed
    `remote.Credentials` wired into `serve`, an unknown reference rejected at reconcile time
    (replacing M5's blanket rejection), secrets redacted by `config show`, and no anonymous
    read access to a proxy that holds credentials

**Scope, reconciliation.**
- [x] One reconciler, two triggers: `serve --config` converges on boot and on `SIGHUP`, and
    `sindri apply -f <dir>` converges from CI against a running server
- [x] `sindri diff -f <dir>` reports drift without changing anything
- [x] Config-managed and API-managed repositories distinguished so the two never fight over a
    row
- [x] `OrgPolicy` modes `centralized`, `delegated`, `hybrid`; an absent `OrgPolicy` means
    `delegated` with no mandatory repositories
- [x] `locked: true` repositories: referenceable, never overridable
- [x] Invariant I4 enforced here: lifecycle configuration on a proxy repository is rejected at
    reconcile time

**Scope, identity.**
- [x] OIDC authorization code flow, token validation, JWKS caching with refresh
- [x] Group-to-role mapping; group membership resolved live at request time, never stored
- [x] RBAC enforced on every route: both adapters, the management API, and the UI
- [x] Machine tokens for CI, scoped to a repository and a role

**Out of scope.** Git polling; v1 reconciles on boot or from CI, and an operator can come
later without changing the format. SAML and LDAP are not built in; an OIDC bridge covers them
([ADR 33](docs/adr/0033-open-source-boundary-and-cncf.md)).

**Watch out for.**

*Two syntaxes becoming two parsers.* The guard is a golden test asserting that the short
and long spellings of the same setup produce byte-identical internal trees. Without it
they drift, and then every feature costs twice.

*Sugar that hides the three repository types.* Do not add `python: {hosted: ..., proxy:
...}`, however much shorter it looks. That separation is the dependency-confusion defence
of invariant I5, and hiding it teaches people to stop reasoning about it.

*Validation drifting onto the request path.* It belongs at reconcile time. Downloads and
installs must stay a lookup.

*Caching group membership.* A revoked team membership would keep granting access until
something re-applied, which recreates exactly the invisible-admin problem
config-as-code exists to remove.

**Gate.** Verified on 2026-10-02 with Go 1.27.1, golangci-lint v2.13.2, by
`scripts/m7-config-gate.sh` against the Compose stack, which includes a real
`docker login`, push, and pull. The twine and pip gate (`scripts/pypi-twine-gate.sh`)
was re-run with credentials.
```bash
# Short form: a complete setup in one file, no apply step
./bin/sindri config check  -f testdata/config/sindri.yaml
./bin/sindri config show --expanded -f testdata/config/sindri.yaml
./bin/sindri serve --config testdata/config/sindri.yaml &   # reconciles on boot
docker push localhost:8080/docker/demo/app:1.0              # repos exist, unprompted
kill -HUP $!                                                # re-reconciles

# Long form: a manifest directory from CI
./bin/sindri apply -f testdata/manifests/    # converges, reports what changed
./bin/sindri diff  -f testdata/manifests/    # clean on the second run

make test-integration
```
Integration tests, against a stub OIDC provider, that assert:
1. The short-form file and the equivalent manifest directory produce **identical**
   database state, which is the desugaring guarantee made executable
2. `config check` rejects a repository with both `members` and `upstream`, and rejects a
   virtual repository whose members disagree on protocol, each with a message naming the
   file and field
3. `serve --config` creates repositories on boot with no apply step, and `SIGHUP`
   re-reconciles
4. Re-applying is a no-op, and manual drift is reported
5. A team manifest that overrides a `locked: true` org repository is **rejected**
6. Lifecycle configuration on a proxy repository is rejected, invariant I4
7. A user in `team:payments` can pull and cannot push
8. An anonymous `docker pull` and an anonymous `pip install` are both refused
9. Adding a user to a group in the identity provider grants access with **no** re-apply

Test 1 is the one that keeps the two forms honest for the life of the project.

The tests that cover each gate item:

| # | Test |
|---|---|
| 1 | `TestReconcile_ShortAndLongFormsProduceIdenticalDatabaseState` (`internal/reconcile`) and the tree-level `TestManifests_ShortAndLongFormsAreIdentical` (`internal/config`) |
| 2 | `TestDesugar_Rejects/MembersAndUpstream` and `.../VirtualMembersDisagreeOnProtocol`, plus `TestValidateSet_Rejects/VirtualMixesProtocols` for the long form |
| 3 | `TestServe_ReconcilesOnBootAndOnSIGHUP` (`cmd/sindri`) |
| 4 | `TestReconcile_SecondRunIsNoOp`, `TestReconcile_DiffReportsManualDrift` |
| 5 | `TestReconcile_TeamCannotOverrideLockedOrgRepository` |
| 6 | `TestReconcile_RejectsLifecycleOnProxy` |
| 7 | `TestRBAC_TeamPaymentsCanPullCannotPush` (`cmd/sindri`, stub OIDC provider) |
| 8 | `TestRBAC_AnonymousPullAndInstallRefused` |
| 9 | `TestRBAC_GroupChangeAtIdPGrantsAccessWithoutReapply` |

Tests 1, 8, and 9 were each checked to fail with their bug reintroduced:

- **Test 1:** a desugarer that drops `defaults.proxy.ttl`.
- **Test 8:** an OCI adapter that lets an anonymous GET through.
- **Test 9:** an OIDC verifier that caches groups by user.

**What M7 decided.** The configuration decisions are in
[ADR 17](docs/adr/0017-config-kinds-namespaces-and-reconciliation.md) and the identity
decisions in [ADR 18](docs/adr/0018-authentication-and-rbac-in-v1.md).

Configuration:
- A namespace prefixes the repository name.
- Long-form members are type-qualified (`hosted/internal-py`), and a bare ref never
  leaves its namespace.
- There are three kinds: `Repository`, `OrgPolicy`, and `Lifecycle`. `defaults:` is
  short-form sugar only.
- A config row records which trigger owns it, and neither trigger changes the other's.
  The gate therefore runs the long form against a second, empty database.
- Pruning needs `--prune`, and `serve --config` never deletes.

Identity:
- People use an identity-provider ID token as the Basic password.
- Groups are read from each request's token and stored nowhere.
- Machine tokens are scoped to a repository, a namespace, or the server.
- There is no anonymous access at all.
- A virtual repository answers only from members the caller can read.

Two things this milestone could not finish:
- The UI is guarded (`auth.GuardUI`, `server.Options.UI`) but not built; that is M8.
- Owners beyond `repository:<name>` (ADR 16) were not added, since authorization works
  through the owning repository.

---

### M8a — Background worker, garbage collection, retention, audit ✅

**Goal.** Sindri reclaims what nobody references and never what somebody does. M8 was split
in two because this half can lose data and deserves a gate of its own.

**Scope.**
- [x] A `jobs` queue table and a worker, with the API and the worker linked only through the
  database, so the post-v1 split modes are configuration rather than a rewrite
- [x] Write intent: every writer touches a `blobs` row (`last_seen_at`) before writing or
  relying on bytes, which closes the in-flight push race and ADR 13's orphaned bytes
- [x] Garbage collection: roots are tags, PyPI files, proxy cache hits, evidence, and subjects
  with lifecycle events or evidence; reachability over `manifest_children`; a grace period on
  `last_seen_at`; a per-candidate sweep that re-checks under a row lock and deletes bytes
  before it commits
- [x] `sindri gc --dry-run` and `sindri gc` against a running server (`/api/v1/gc`,
  `/api/v1/jobs/{id}`), admin only
- [x] Retention: stale proxy cache eviction (`ttl` plus `proxyStaleAfter`), upload session
  cleanup in storage (`BlobStore.PurgeUploads`) and in process memory
- [x] `GET /api/v1/audit` over `lifecycle_events`, filtered to readable repositories, and the
  same filter applied to `/subjects/{digest}/events`
- [x] `worker:` section in the one configuration loader

**Out of scope.** The UI and release work, which are M8b. A storage listing to find bytes
written by pre-M8 binaries without a row: a documented leak, never a safety problem.

**Watch out for.** Garbage collection deleting a blob that an in-flight push already
referenced is the classic registry data-loss bug. The grace period alone does not prevent
it; the write intent, the row lock, and the bytes-before-commit order do. Each has a test
that was checked to fail with its guard removed.

**Gate.** Verified on 2026-10-11 with Go 1.27.2 (lint under Go 1.27.1, the toolchain
`make tools` builds golangci-lint v2.13.2 with), Docker 29.8, against the Compose stack.
```bash
make generate && git diff --exit-code internal/db
make ci && make test-integration
make up && make build && ./scripts/m8-gc-gate.sh
# gc --dry-run lists an untagged, unpromoted image (manifest, config, layer);
# gc deletes it; a tagged and a promoted image both survive, pull by digest,
# and docker pull still works; a second dry run lists nothing
```

The tests that guard each part, and the bug each was shown to catch when it was put
back in (★):

| Concern | Test | ★ Reintroduced bug |
|---|---|---|
| In-flight push | `TestGC_InFlightPushSurvivesConcurrentCollection` | reserve after `CommitUpload`: row kept, bytes lost |
| Dedup write | `TestGC_PushThatDedupsAgainstACollectedBlobRewritesItsBytes` | no touch before the dedup `Stat`; bytes deleted after commit |
| Sweep re-check | `TestGC_SweepSkipsABlobReferencedAfterTheMarkSnapshot` | re-check removed |
| Grace re-check | `TestGC_SweepRechecksTheGracePeriod` | sweep ignores `last_seen_at` |
| Byte delete order | `TestGC_FailedByteDeleteRollsBackRows` | bytes deleted after the commit |
| Roots | `TestGC_PromotedUntaggedManifestSurvives`, `TestGC_EvidenceBlobAndItsSubjectSurvive` | ledger, evidence dropped from the roots |
| Closure | `TestGC_LayersOfATaggedIndexSurviveThroughEveryLevel`, `TestGCMark_MatchesReferenceReachabilityOnRandomGraphs` | non-recursive walk |
| Queue | `TestQueue_ClaimIsExclusiveUnderConcurrency`, `TestQueue_SingletonEnqueueReturnsTheActiveJob` | no `SKIP LOCKED`; dedupe key ignored |
| Worker | `TestWorker_LostLeaseCancelsTheHandler`, `TestServe_WorkerStopsBeforeTheDatabaseCloses` | lost lease ignored; pool closed before the worker |
| Retention | `TestEvictProxyCache_HostedRepositoriesAreNeverTouched` | proxy-type filter removed |
| Audit | `TestAudit_NonAdminSeesOnlyEventsOfReadableRepositories`, `TestEvents_HidesEventsInUnreadableRepositories` | repository filter removed, on `/audit`, `/events`, and subject states |
| OCI edge | `TestOCI_PushPullAndPlacementGate` (dangling layer) | `MANIFEST_BLOB_UNKNOWN` mapping removed: a 500 |
| Config | `TestLoad_ShortAndLongFormsAreIdentical` (now with `worker:`) | `worker: false` desugars differently |

The storage conformance suite gained four `PurgeUploads` cases, run on the filesystem,
S3 (MinIO), and memstore backends, including purging what a crashed process left behind.
Two mutations first survived and the tests were strengthened until they did not: a grace
mutation that broke the query rather than the behaviour, and a shutdown-order mutation the
first version of the worker test could not see.

**What M8a decided.** [ADR 19](docs/adr/0019-garbage-collection-roots-write-intent-and-sweep.md)
and [ADR 20](docs/adr/0020-queue-table-and-background-worker.md).

- Subjects are roots only with ledger history or evidence (refining ADR 16).
- Every proxy cache hit is a root. Retention, not the collector, decides when a cached
  copy goes: after `ttl` plus `proxyStaleAfter`, and never with `ttl: 0`.
- Scheduled collection is off by default.
- Audit is open to any caller, filtered per event. That filter now also applies to
  `/subjects/{digest}/events` and the subject view, which used to name repositories the
  caller could not read.
- Upload sessions in process memory expire on a ticker, the one background task outside
  the queue.

Two things this milestone left:

- Bytes written by a pre-M8 binary whose placement failed have no row and are never
  collected. That is a storage leak, and reclaiming it would need a storage listing.
- Running an M7 binary beside an M8 collector is unsafe; upgrade every server first.

---

### M8b — Read-only UI and release ✅

**Goal.** Sindri is something a stranger can run, see, and operate.

**Scope.**
- [x] Embedded read-only UI: repository list, package and version browse, artifact detail with
  digest, owner, provenance, evidence, and per-environment lifecycle status. Go templates
  plus htmx, no Node build. Every route authorizes; artifact pages check placement (I2)
- [x] `goreleaser` for multi-architecture binaries and a container image, a Compose file that
  runs Sindri itself with a development identity provider, quickstart documentation
- [x] `SECURITY.md`, `CONTRIBUTING.md`

**Out of scope.** Administration in the UI. Dashboards. Metrics UI.

**Gate.** Verified on 2026-10-12 with Go 1.27.2 (lint under 1.27.1), goreleaser v2.18.3,
Docker 29.8.
```bash
make ci && make test-integration
goreleaser release --snapshot --clean                  # 4 archives, linux/amd64 and arm64 images
docker run --rm ghcr.io/spjdevops/sindri:<snapshot>-arm64 version   # ldflags stamped, user 65532
./scripts/m8-quickstart-gate.sh        # docs/quickstart.md, verbatim, in a fresh docker:dind
```
The quickstart gate means what it says: run it in a clean VM or a fresh container, with no
Go toolchain and no warm caches. Quickstarts that only work on the author's machine are
the most common first impression a project gets wrong.

The gate starts a `docker:dind` daemon with no images and loads only the Sindri image built
from the checkout, since no release exists yet. It then:

- reads the Compose file and the commands out of `docs/quickstart.md`
- fails if that Compose file differs from `deploy/quickstart/compose.yaml`
- runs the commands as written
- signs in through Dex the way a browser does, and checks that the signed-in page lists
  the pushed image

The UI was also checked by eye: screenshots in light and dark mode, at desktop and phone
width, from the golden renders with the real stylesheet and fonts. That check found a
filler cell in the repository grid and a digest title set in the display font. Both were
fixed.

The tests that guard the UI, each shown to catch its bug when it was put back in (★):

| Concern | Test | ★ Reintroduced bug |
|---|---|---|
| List | `TestUI_RepositoryListShowsOnlyReadable` | unreadable repositories listed |
| Pages | `TestUI_UnreadableRepositoryPagesAre404` | repository authorization removed |
| I2 | `TestUI_ArtifactPageRequiresPlacementInTheRepository` | placement check removed |
| Other teams | `TestUI_ArtifactPageHidesOwnersAndStatesInUnreadableRepositories`, `TestUI_VirtualRepositoryListsOnlyReadableMembers` | foreign states and members shown |
| New routes | `TestUI_EveryRouteHasAnAuthorizationCase` | a route added without a case |
| CSP | `TestTemplates_NoInlineScriptOrStyleOrHandlers` | an inline `style=` |
| Vendored files | `TestVendoredAssets_MatchRecordedChecksums` | a checksum that does not match |

End to end, `TestServe_UIBrowserSignInShowsOnlyReadableRepos` signs in through the stub
identity provider and checks that the UI never changes anything, with a token or with the
session cookie. `TestServe_UIWithoutSignInExplains` covers a server without OIDC.

**What M8b decided.** [ADR 21](docs/adr/0021-read-only-ui-and-quickstart.md).

- The UI is rendered on the server from the API's services. Pages within a repository
  follow `/-/`, and `-` is now a reserved name segment.
- Evidence is shown as metadata only.
- Without OIDC the UI explains how to configure it, and never sends a Basic challenge.
- The quickstart runs Dex with a mock connector, sharing a network namespace with Sindri.
- Releases ship on distroless `nonroot`, with `sindri probe` as the healthcheck.

---

## v1 release checklist

Run on 2026-10-13 against `03fb446` (`make test`, `make test-integration`, `make lint`, each
gate script below, and `goreleaser release --snapshot --clean`).

- [x] `docker push`/`pull` round-trip passes; distribution-spec conformance green for
      push, pull, and content management (`scripts/oci-docker-gate.sh`;
      `scripts/oci-conformance.sh` 60/60, 20 skipped: referrers and related)
- [x] `twine upload` and `pip install` round-trip passes (`scripts/pypi-twine-gate.sh`)
- [x] `TestDependencyConfusion_HostedNameIsNeverServedFromProxy` passes, and its OCI
      twin `TestDependencyConfusion_OCIHostedImageIsNeverServedFromProxy`
- [x] Storage conformance suite green on filesystem **and** S3
      (`TestBlobStore_Conformance/Filesystem`, `/S3`)
- [x] Promotion asserted to copy zero bytes (`TestLifecycle_PromotionStory`)
- [x] Invariant I2 asserted: no blob reachable through a repository it is not placed in
      (`TestAPI_PlacementGatesCrossRepoReads`, `TestOCI_PushPullAndPlacementGate`,
      `TestPyPI_UploadInstallAndPlacementGate`,
      `TestUI_ArtifactPageRequiresPlacementInTheRepository`)
- [x] RBAC enforced on every route, with an anonymous-access test per adapter
      (`TestRBAC_AnonymousPullAndInstallRefused`, `TestUI_EveryRouteHasAnAuthorizationCase`)
- [x] Quickstart verified on a clean machine with only Docker
- [x] A single-team setup works from one short-form `sindri.yaml` with no apply step
      (`scripts/m7-config-gate.sh`, `TestServe_ReconcilesOnBootAndOnSIGHUP`)
- [x] Short form and long form asserted to produce identical database state
      (`TestReconcile_ShortAndLongFormsProduceIdenticalDatabaseState`)
- [x] Upgrade path documented: replace the binary, migrations self-apply
      ([docs/upgrading.md](docs/upgrading.md))
- [x] Every deferred item listed as deferred, so nothing is silently missing
      ([README, Not in v1](README.md#not-in-v1))
- [x] `SECURITY.md` published with a disclosure contact (private vulnerability
      reporting enabled)
- [x] Repository and the `ghcr.io/spjdevops/sindri` package made public, and private
      vulnerability reporting enabled, at the `v1.0.0` tag
- [x] `v1.0.0` tagged, and the release workflow green; `ghcr.io/spjdevops/sindri:1.0.0`
      pulls anonymously for linux/amd64 and linux/arm64

---

## After v1: replacing all three tools

v1 shipped on 2026-10-13. The next phase serves one audience first: **polyglot app
teams**, who run Python services and a JavaScript frontend on Harbor, Verdaccio, and a
homegrown PyPI server. The goal is that such a team can retire all three. Kubernetes
platform teams and security-first buyers come later.
[ADR 22](docs/adr/0022-post-v1-direction-polyglot-teams-first.md) records why, and
[ADR 23](docs/adr/0023-scanning-as-a-queue-job-and-the-open-core-line.md) records how
scanning works. [ADR 33](docs/adr/0033-open-source-boundary-and-cncf.md) replaces its
open-core line: what is open stays open.

The order is v1.0.1, M9 npm, v1.1.1 hardening, M10 adoptable, M11a scan and gate, the public
announcement, then M11b. npm comes before the docs site because without npm this audience
cannot drop Verdaccio, and docs would sell something they cannot fully use yet. On
2026-11-12 M11b was started without waiting for the announcement. Since 2026-11-16 the
announcement waits for the person-run M10 migration walkthrough and for Sprints 14 and 15.

**The announcement** follows v1.3.0 (M11a), and [ADR 25](docs/adr/0025-what-the-announcement-requires.md)
records why. It requires OCI, PyPI, and npm, with other formats promised for later; the docs;
Compose and Helm deployment guides; and this claim: with scanning enabled, every hosted
publish is scanned, and promotion is refused above a severity.

| Sprint (Mon–Sun) | Milestone | Tickets | Release |
|---|---|---|---|
| 5, Nov 5–15 | v1.1.1 ✅ | SIN-57, 59, 60, 61, 62, 63, 64, 66, 67 | v1.1.1 |
| 6, Nov 6–15 | M10 docs site | SIN-22, 23, 29 | |
| 7, Nov 6–22 | M10 migration | SIN-24, 25, 26, 53 | |
| 8, Nov 9–15 | M10 deploy | SIN-27, 28, 70 | v1.2.0 |
| 9, Nov 10–22 | M11a scan | SIN-30, 31, 32, 36 | |
| 10, Nov 11–29 | M11a gate | SIN-34, 38, 39, 72, 80 | v1.3.0 ✅ |
| 11, Nov 12 | M11b re-scan ✅ | SIN-33, 35 | v1.4.0 |
| 12, Nov 13–29 | M11b referrers ✅ | SIN-37, 83, 86 | v1.5.0 |
| 13, Nov 16–22 | Pre-announcement hardening ✅ | SIN-116, 73, 75, 81, 82, 84, 85 | v1.5.1 ✅ |
| 14, Nov 16–22 | Notifications ✅ | SIN-117, 112 | v1.6.0 ✅ |
| 15, Nov 17–29 | UI first look ✅ | SIN-90, 91, 100, 98, 92, 96, 119; 97, 93, 99 | v1.7.0, v1.7.1, v1.8.0 ✅ |
| 16, Dec 2 (closed early) | Tidy-up and signature verification ✅ | SIN-42, 56, 65, 74, 76, 120, 121, 122 | v1.9.0 ✅ |
| 17, Dec 3–6 (closed early) | M15 Hugging Face ✅ | SIN-129, 47, 130, 131, 132, 111, 137; 139, 142 | v1.10.0, v1.10.1 ✅ |
| 18, Dec 8 (closed early) | M15 Xet upload ✅ | SIN-136; 143 follow-up | v1.11.0 ✅ |
| 19, Dec 10–27 | M13 high availability ✅ | SIN-71, 133, 134, 113 (UI for replicas); SIN-148 split out | v1.12.0 |
| 20, Dec 11–15 (closed early) | M14 admission webhook ✅ | SIN-40, 148, 110 | v1.13.0 ✅ |
| 21, Dec 16–17 (closed early) | Release hardening ✅ | SIN-146, 145, 147, 156, 143, 58; 158, 159, 160, 162 | v1.13.1, v1.14.0 ✅ |
| 22, Dec 28–Jan 3 | UI views | SIN-102, 101, 104, 95 | v1.15.0 |
| 23, Jan 4–10 | Install story | SIN-150, 151, 152, 153, 154, 155 (138 shipped early) | v1.16.0 |

Sprint 5 closed early on Nov 5. Sprint 6 started on Friday, Nov 6, so it is longer than a
week. Sprint 7 closed early on Nov 6, so Sprint 8 started on Nov 9 and Sprints 9 and 10
moved up two weeks. Sprint 9 started early on Nov 10, and Sprint 10 on Nov 11. Sprint 11
started and closed on Nov 12. Its work shipped as v1.4.0, a minor release because it adds a
setting, a route, and a metric, so the referrers API moved to v1.5.0. Sprint 12 started
early on Nov 13 and took two hardening tickets with it, SIN-83 and SIN-86. It shipped as
v1.5.0 on Nov 13, which completes M11b. Sprint 16 started and closed early on Dec 2, so it does
not overlap Sprint 17, which started on Dec 3.

Sprints 13 to 17 were planned on 2026-11-14. Sprint 13 takes every hardening ticket a
stranger could hit in the first week: credentials in a proxy's upstream URL shown by the API
and the UI (SIN-116), a cached OCI digest that cannot be evicted (SIN-73), a retired PyPI
filename still placed under another version (SIN-75), and a scan worker that can stall or
retry forever (SIN-81, 84, 85), plus `--offline-scan` for the air-gapped audience (SIN-82).
Sprint 14 pulls notifications forward from M12, because a re-scan that finds a CVE in
something approved for prod and tells nobody is the weakest point of the security claim, and
because doing it now keeps the feedback window free for what strangers report. Sprint 15
finishes the pages a newcomer meets first, with the three foundation tickets the UI section
below names first. The announcement was at first not tied to a sprint. **Since 2026-11-16 it
waits for Sprints 14 and 15** as well as the person-run M10 walkthrough: the aim of the
announcement is users, and the pages a newcomer meets first and a re-scan that tells
somebody are what they will judge. Both sprints were pulled forward to start on Nov 17, and
the M12 window starts with the announcement.

Sprint 13 shipped all seven tickets as v1.5.1 on 2026-11-16, recorded under
[v1.5.1 — Hardening](#v151--hardening-) below. Sprint 14 started the same day, Nov 16–22,
and Sprint 15 moved to Nov 23–29. Its work is recorded under
[v1.6.0 — Notifications](#v160--notifications-) below.

Sprint 15 started early on Nov 17 and still ends on Nov 29. Decisions made at its start:
screenshots stay a person's job, reviewed in Safari against `make ui-preview` and a seeded
`make run`, with no headless browser in CI. A new server-level setting, `ui.docsUrl`, points
the footer's docs link at a self-hosted copy for air-gapped sites. The mark is a Tektur "S"
on the accent. The component reference page is rendered only in tests. SIN-96, the
repository list at scale, was pulled in on Nov 17 after a review of the seeded UI. Its work
is recorded under [v1.7.0 — UI first look](#v170--ui-first-look-) below.

v1.7.0 and v1.7.1 shipped on Nov 18 with eleven days of the sprint left. On Nov 18 three
more tickets from epic SIN-89 were pulled in, each building on what had just shipped:
repository and package rows (SIN-97), the artifact verdict header (SIN-93), and the
accessibility pass (SIN-99), last so that it audits the final pages. They add features, so
they ship as v1.8.0 rather than v1.7.2, recorded under
[v1.8.0 — UI pages that answer](#v180--ui-pages-that-answer-) below.

Planned on 2026-12-02, after the announcement went out. Sprint 16 is the M12 window: no
outside issue had been opened, so it takes the hardening filler, the two UI leftovers, and
signature verification (SIN-42), which pulls M14's first half forward so the `signature`
gate verifies instead of only checking presence. SIN-122 had already merged in PR #89 and is
closed with it. Hugging Face (M15) then moves ahead of high availability (M13): the order is
v1.9.0, v1.10.0 Hugging Face, v1.11.0 HA, then the admission webhook (SIN-40, M14's second
half). SIN-40's split serve modes moved to SIN-133 in M13. The air-gapped import API
(SIN-123, ADR 35, proposed) is not scheduled. If hosted Hugging Face upload (SIN-130) runs
long, it takes its own sprint and HA moves back a week.

Planned on 2026-12-11, the day after v1.12.0. Sprint 20 started the same day and finishes
M14: the admission webhook (SIN-40), the decisions view it feeds (SIN-148), and referrers
and signature state on the artifact page (SIN-110), so that a refused deployment can be
explained from the UI. Sprint 21 hardens Sindri's own releases: a registry that sells
supply-chain security signs and attests what it ships (SIN-146, with a Windows client
build), and SIN-145 shows how to drive Sindri from CI and ArgoCD. SIN-147 is the CRD
decision only, written beside that guide, and SIN-58 runs on Windows once SIN-146 builds
there; SIN-143 is filler. SIN-156, a client certificate for the admission webhook's
caller, joined it on Dec 15. Sprint 22 takes four views from the UI epic that answer the first
questions people bring: home (SIN-102), search (SIN-101), environments (SIN-104), and the
lifecycle timeline with what blocks the next stage (SIN-95).

Sprint 20 closed early on Dec 15, with v1.13.0 released the same day, recorded under
[v1.13.0 — Admission webhook](#v1130--admission-webhook-) below.

Sprint 21 started early, on Dec 16 instead of Dec 21, so that the signing could be tried
with a release candidate before the sprint ends. It closed early on Dec 17 with v1.14.0.
Four tickets found on the way joined it: SIN-158, 159, 160 and 162. SIN-58 found a security
hole, which shipped first as v1.13.1. Both are recorded below, under
[v1.13.1](#v1131--npm-manifest-names-on-windows-) and
[v1.14.0 — Release hardening](#v1140--release-hardening-).

Sprint 23 was added on 2026-12-14 from an outside installer's feedback on the v1.12.0
quickstart (GitHub issue #134). The quickstart moves its configuration into files beside
`compose.yaml` (SIN-150), pins the image to its release (SIN-151), ships lifecycle stages
(SIN-152), shows an image going from denied to approved (SIN-153), and runs on a port
other than 8080 (SIN-155). An `unknown_environment` decision says what to do about it
(SIN-154). The README's grid of supported protocols and tools (SIN-138) was done
ahead of the sprint, on 2026-12-18, with a gate for the podman, crane, uv and Poetry
commands the UI already offered (`scripts/clients-gate.sh`).

Not scheduled: SIN-118, an optional `format: slack` on a webhook so a notification can post
straight to a Slack incoming webhook, waits for what adopters ask for in that window; it
needs its own ADR, because ADR 34 left Slack formatting out. SIN-80 shipped in Sprint 10, SIN-83 and SIN-86 (the gate scripts' leaked
Docker volumes) in Sprint 12, and SIN-73, 75, 81, 82, 84, 85 and 116 shipped in Sprint 13 as v1.5.1.
SIN-122, from the v1.8.0 review, joined the hardening epic and shipped in PR #89: a proxy's
artifact page never shows a hosted subject's state.

---

### v1.0.1 — Hardening ✅

**Goal.** Close the gaps the v1 checklist pass found, and ship them as a patch release.

**Scope.**
- [x] `/api/v1` gets a route-walk test like `TestUI_EveryRouteHasAnAuthorizationCase`:
  every route has a named authorization case, and a new route without one fails the test.
  Security rule 7 makes a route that skips the check a bug, and today only review catches
  it
- [x] A Helm-over-OCI round-trip test: `helm push`, `helm pull`, and `helm template`
  against a hosted repository. The README claims it works; it was verified once by hand
- [x] The testcontainers reaper flake: `TestMigrate_AppliesAndIsIdempotent` failed once
  with `wait for reaper: unexpected container status "created"` while many packages
  started containers at once. Make reaper startup reliable, or retry it, in
  `internal/testsupport`

**Out of scope.** Anything that changes behaviour. This is a patch release.

One exception was made, for security. The route-walk test found that `GET /decisions`
named the approving repository, actor, and reason to any authenticated caller, which
ADR 18 forbids. Approvals are now listed only from repositories the caller may read;
the approved or denied answer itself is unchanged. ADR 16 is amended.

**Gate.**
```bash
make ci && make test-integration   # three runs in a row, all green
go test -tags integration -run 'TestAPI_EveryRouteHasAnAuthorizationCase|TestHelm_' ./...
git tag v1.0.1 && git push origin v1.0.1   # the release workflow is green
```

**Gate.** Verified on 2026-10-16 with Go 1.27.1, Docker 29.8, golangci-lint v2.13.2, and
helm v4.3.1. Three integration runs in a row passed, and so did CI on #19 and on main.
v1.0.1 is published, with binaries and `ghcr.io/spjdevops/sindri:1.0.1` for amd64 and arm64.

---

### M9 — npm adapter ✅

**Goal.** `npm publish` and `npm install` work against hosted, proxy, and virtual npm
repositories, so a team can retire Verdaccio. This is the third adapter, and the test of
the claim that a third protocol is cheap.

**Scope.**
- [x] ADR before code ([ADR 24](docs/adr/0024-npm-packument-and-dist-tags.md)): npm's per-package metadata document (the packument) changes on every
  publish, and dist-tags move. OCI and PyPI have nothing like it. Decide whether the
  packument is stored or derived from rows on each read (derived is the default
  expectation, as PyPI's index is), and how dist-tags fit the identity model
- [x] Hosted: publish, install, scoped packages (`@acme/ui`), `dist-tags`
  (`npm dist-tag add/rm`), and `npm deprecate`. Published versions are immutable, like
  PyPI files; re-publishing a version is refused
- [x] Integrity checked at write time: the tarball's `sha512` matches the `integrity` the
  client sent, and the packument's `dist.integrity` is computed by Sindri, never copied
  from the client
- [x] Proxy to registry.npmjs.org (preset `npm`), with the cached tarball keyed by its
  digest and the packument cached under the existing `ttl`
- [x] Virtual npm repositories, where the first member with the package supplies the whole
  packument. ADR 24 rejects merging across members
- [x] Name claims for npm: a hosted package, **and a hosted scope**, is never served from a
  proxy. A hosted `@acme/*` claims every name in that scope.
  `TestDependencyConfusion_HostedNpmScopeIsNeverServedFromProxy` joins the guard tests
- [x] Auth: `npm login` and `_authToken`, through `auth.Authorize` like every other route
- [x] `npm` in `repos:` short form, `testdata/config/sindri.yaml`, and `testdata/manifests/`,
  so both golden tests cover it
- [x] npm added to the anonymous-access test, the I2 placement tests, and the UI
- [x] Docs: a configuration reference page listing every field, the README "Not in v1"
  list updated, and an npm example in the quickstart, which its gate script runs

**Out of scope.** `npm unpublish` beyond the management API delete, the npm audit
endpoint, npm's search API, and npm provenance attestations (later, with signature
verification).

**Watch out for.** The packument is a mutable document listing every version. If a
proxy's packument is merged naively into a virtual view, a proxy version can appear
under a hosted name, which is exactly the dependency-confusion bug. The name-claim check
has to run on the merged document, not only on tarball downloads.

**Gate.**
```bash
make ci && make test-integration
make up && make build && ./scripts/npm-gate.sh
# npm publish @acme/demo into hosted; npm install it from a clean directory through
# a virtual repo; pnpm and yarn install the same lockfile; a proxy-only package
# installs through the virtual repo; @acme/demo is never served from the proxy
# even when registry.npmjs.org has a package of that name
```

**Gate run, 2026-11-04.** `make build && ./scripts/npm-gate.sh` printed `M9 npm gate passed`
against the Compose stack, with node 22.23.4, npm 10.9.9, pnpm 10.34.9, yarn 1.22.22 and
yarn 4.18.1. Hosted publish, install through the virtual repository, identical installed
bytes across all four clients, a proxy-only package, and the shadow guard
(`is-number` and the `@types` scope through a proxy-first virtual) all held. yarn 4 needs
`npmMinimalAgeGate: 0` in `.yarnrc.yml`: its 4.18 default gate wants the packument's `time`
map, which Sindri does not serve yet (SIN-60), and the setting turns off yarn's age
safeguard. The gate asserts the default still fails (YN0016) so it notices when SIN-60 lands.

**Gate.** Verified on 2026-11-05 on main at 5bc324d, with Go 1.27.1: `make ci`,
`make test-integration`, and `./scripts/npm-gate.sh` all passed, and so did CI on main.
CI on #32 needed one rerun of its integration job for a flaky test (SIN-67). v1.1.0 is
published, with binaries and `ghcr.io/spjdevops/sindri:1.1.0` for amd64 and arm64.

---

### v1.1.1 — Hardening ✅

**Goal.** Close what an adopter or a security reader would hit first, before M10 invites
anyone in, and ship it as a patch release.

**Scope.**
- [x] yarn 4 installs on its default settings, because packuments carry real publish times
  (SIN-60). This amends ADR 24
- [x] A NUL in an OCI provenance annotation is a 400, not a 500 (SIN-63)
- [x] The delete-and-publish race on hosted files is closed, with tests that force the
  interleaving (SIN-64)
- [x] The npm tarball differential check compares the whole sanitized manifest, and the
  gate's clients are pinned (SIN-66)
- [x] An upstream outage does not stall every read past its TTL, and a fresh placed read does
  not parse the document (SIN-61)
- [x] The S3 `PurgeUploads` flake is explained and the test is stable (SIN-67)
- [x] `internal/resolve` tests share one Postgres container (SIN-57)
- [x] Decided and recorded: stray zero bytes after a tarball's end marker (SIN-59, in ADR 24),
  and whether an OCI proxy stops serving a digest upstream removed (SIN-62, in ADR 14)

**Out of scope.** SIN-56, SIN-58, and SIN-65 stay unscheduled. SIN-53 runs with the migration
guides in M10, once they show what a real private upstream needs.

**Gate.**
```bash
make ci && make test-integration
make up && make build && ./scripts/npm-gate.sh   # yarn 4 passes on default settings
git tag v1.1.1 && git push origin v1.1.1         # the release workflow is green
```

**Gate run, 2026-11-05.** On main at e77c032, with Go 1.27.1: `make ci`, `make test-integration`,
and `./scripts/npm-gate.sh` all passed, and so did CI on main and the release workflow.
`./scripts/npm-tarball-differential.sh` passed at fb7ccc1, the same content. The gate ran node
22.23.4, npm 10.9.9, pnpm 10.34.9, yarn 1.22.22 and yarn 4.18.1. yarn 4 on default settings
refuses a version published seconds earlier (YN0016), installs it once it is older than the gate,
and installs a proxied package. v1.1.1 is published, with binaries and
`ghcr.io/spjdevops/sindri:1.1.1` for amd64 and arm64.

**What the release did not prove.**
- SIN-67: the harness returned while MinIO's throwaway setup instance was still up. Waiting for the
  real server is proved to end the dropped connections, and full integration runs went from 6 of 20
  failing to 10 of 10 passing. The missing upload coincided with that stop, but why a stop loses an
  upload was not established, and restarts against `s3store` were not tested.
- SIN-64: the 40P01 deadlock was never reproduced, so its test is a guard. The race tests cover one
  pause point and don't show which lock prevents the race.
- SIN-61: tests cut the connection quickly. A blackholed upstream was not reproduced end to end, and
  the 500-package figure in ADR 24 is derived, not measured.

**One change from the plan.** A 5xx does not start a backoff, because one package's 5xx would
otherwise fail cold reads across its repository. Only connection failures and timeouts do.

**Follow-ups.** SIN-73 (evict one digest from an OCI proxy) and SIN-75 (a PyPI filename retired
under one version and placed under another) shipped in v1.5.1. SIN-74 (memory when parsing whole
packuments) and SIN-76 (the Compose stack and MinIO's setup instance) stay unscheduled.

---

### M10 — Adoptable

**Goal.** A team that has never heard of Sindri can find the docs, migrate from what they
run today, and deploy and operate it in production, on Compose or Kubernetes, without
reading the source.

**Scope.**
- [x] A docs site built from `docs/` and published to GitHub Pages on every release. The
  generator is chosen by ADR ([ADR 26](docs/adr/0026-docs-site-generator.md): mdBook, with lychee checking links). It is build tooling, so it does not touch the single-binary
  promise, which is about the runtime
- [x] A configuration reference **generated from the config structs**, with a test that
  fails when the page and the code disagree, in the same spirit as the golden tests
- [x] Migration guides from **Verdaccio, devpi, and Harbor**. The method: put a Sindri
  proxy in front of the old registry, switch clients over, and let the cache fill, then
  publish new versions to hosted. No import tool yet; build one if users ask for it
- [x] A deployment and operations guide: Docker Compose and Helm deployments, TLS behind a
  reverse proxy, Postgres backup and restore, the blob store, metrics and suggested alerts,
  and sizing
- [x] A Helm chart, chosen by ADR for its location and publishing
  ([ADR 28](docs/adr/0028-helm-chart-location-and-publishing.md)), running **one replica**:
  upload sessions live in process memory, so a chunked push would break across replicas
  (SIN-71). Moved here from Later by [ADR 25](docs/adr/0025-what-the-announcement-requires.md)
- [x] Private npm upstreams, if the Verdaccio guide needs them: Bearer credentials and a real
  private registry tried end to end (SIN-53)
- [x] A README rewritten for the polyglot team: what it replaces, a two-minute start, and
  links into the docs site
- [x] Every page's commands run in CI or in a gate script, as the quickstart's already do

**Out of scope.** A GitHub wiki: docs live in the repository so they are versioned and
reviewed with the code. Video, a website beyond the docs site, and the announcement itself,
which waits for M11a. Split API and worker modes, the admission webhook, and several replicas.

**Gate.**
```bash
make ci && make docs            # the site builds with no broken links
go test ./internal/config/ -run TestReference_   # the reference matches the structs
./scripts/m8-quickstart-gate.sh # still green
./scripts/helm-gate.sh          # the chart installs, serves, and upgrades in kind
# a person who has not used Sindri follows one migration guide end to end
```

**Docs slice, Sprint 6, 2026-11-06.** `make ci`, `make test-integration`, and
`./scripts/m10-docs-gate.sh` passed on `m10-docs-site`, with Go 1.27.3 (lint under 1.27.1),
Docker 29.8.0, mdBook v0.5.4, and lychee v0.24.2. The docs gate builds the site with no
broken internal link or anchor, runs the `TestReference_` and `TestDocs_` tests, and runs
every check the pages name: the quickstart gate, which now also runs the stop step, the new
upgrade gate, which upgrades 1.1.1 to the checkout by the page's own commands, and the
configuration page's commands. The server settings tables are generated from the structs.
The repository, lifecycle, and manifest tables are hand-written, because the loader reads
them node by node, and a test checks that they list exactly the keys the loader accepts.
The Pages deploy runs on the next release tag.

**Migration slice, Sprint 7, 2026-11-06.** `make test`, `make lint`, `make test-integration`,
`make docs`, and `./scripts/m10-docs-gate.sh` passed on `m10-migration`, with Go 1.27.3 (lint
under 1.27.1), Docker 29.8.0, npm 10.9.9 on Node 22, Verdaccio 6.11.1, devpi-server 6.21.0
with pip 26.3 and twine 7.0.0, the Distribution registry 2.8.3 with `cesanta/docker_auth`
1.14.0 behind nginx 1.28, and `crane` v0.21.0. SIN-53 gave an upstream credential a `token:`
form that Sindri sends as a Bearer token ([ADR 27](docs/adr/0027-upstream-credentials-may-be-a-bearer-token.md)),
and an OCI proxy refuses one before sending anything. SIN-24, SIN-25, and SIN-26 are the
Verdaccio, devpi, and Harbor guides. Each has a gate that runs the page's own blocks, and each
page imports a scope, project, or image's whole history before any client is switched or
anything is published to hosted, so the name claim never hides an unimported name from a
client. The Verdaccio import orders versions by semver, publishes them under a throwaway tag,
and copies Verdaccio's dist-tags afterwards, so `latest` matches. The gates found three bugs
in Sindri, all fixed: SIN-77 (a PyPI file URL relative to the project page), SIN-78 (an OCI
manifest read honoured only the first `Accept` line), and SIN-79 (a tags list refused a large
`n` instead of capping the page). **The Harbor gate runs against a stand-in**, a Distribution
registry with a token server that reproduces Harbor's robot-account flow, not against Harbor
itself, and the page says so. **Still open, for a person:** the gate line "a person who has not
used Sindri follows one migration guide end to end" has not been done.

**Deploy slice, Sprint 8, 2026-11-09.** `make lint`, `make test`, `make docs`,
`make test-integration`, and `./scripts/m10-docs-gate.sh` passed on `m10-deploy`, with Go
1.27.3 (lint under 1.27.1), Docker 29.8.0, Helm v4.3.1, kind v0.33.0 on node v1.37.0, nginx
1.28, Caddy 2.10, Traefik v3.5, and Prometheus v3.5.0. The docs gate now runs all 11 checks
the pages name. SIN-70 is the chart ([ADR 28](docs/adr/0028-helm-chart-location-and-publishing.md)):
`scripts/helm-gate.sh` installs it in kind by the guide's commands, pushes and pulls an
image, upgrades, and confirms the pod was replaced and the image still serves. It then runs
the guide's Ingress on ingress-nginx v1.15.1, the last release of a project now archived, and
pushes and pulls through it with TLS; removing the body-size annotation must make a push
fail. By hand, a real Docker client (a 400 MB layer), twine and pip, and npm with a scoped
package also worked through that Ingress. SIN-27 is the
deployment and operations guide: `scripts/deploy-compose-gate.sh` pushes and pulls through
nginx, Caddy, and Traefik, then destroys the deployment with its volumes and restores it
from the page's backup. The ticket's alerts needed a metric that did not exist, so
`sindri_queue_jobs` reports the queue, read at scrape time; storage failures alert through
5xx responses and `/readyz`, with no metric of their own. SIN-28 is the README, now 112
lines; the pip and npm detail moved to `docs/clients/`, and their gates check those pages.
**The sizing section gives no numbers,** because no load test has been run, and the page
says so. **Still open, for a person:** the migration walkthrough above, which v1.2.0 does
not wait for and the announcement does. M10 stays open until it is done.

---

### M11a — Scan on publish and severity gate

**Goal.** With scanning enabled, publishing an image, a wheel, or an npm tarball produces an
SBOM and a vulnerability scan with no pipeline changes, and a gate can refuse promotion on
severity. This is what the announcement claims. M11 was split in two by
[ADR 25](docs/adr/0025-what-the-announcement-requires.md); M11b follows it.

**Scope.**
- [x] What each protocol's scan covers, and which scans a severity gate trusts:
  [ADR 29](docs/adr/0029-what-a-scan-covers.md) (SIN-30)
- [x] A `scanning:` section in the one configuration loader, off by default, with the path
  to `trivy` and optional mirrored vulnerability and Java databases for air-gapped installs
  (SIN-31)
- [x] A `scan` job kind on the queue table. A hosted publish enqueues it, and the worker runs
  Trivy and attaches a CycloneDX `sbom` and a `scan` result as evidence on the subject.
  Nothing new bypasses `cas`: evidence documents are written through the existing path
  (SIN-32)
- [x] A second gate rule kind, `{"scan": {"max_severity": "high"}}`, with short-form sugar
  and both golden tests covering it. The decoder still rejects unknown rules
  ([ADR 30](docs/adr/0030-severity-gate.md), SIN-34)
- [x] A release image variant that includes Trivy, tagged `-trivy`; the default image and
  the binary stay dependency-free (SIN-36)
- [x] A docs page on enabling scanning that states its limits: off by default, hosted
  publishes only, and what each protocol's scan covers. It also covers air-gapped installs:
  mirroring the Trivy and Java databases, pointing `dbRepository` and `javaDbRepository` at the
  mirror, keeping it fresh, and pre-seeding the cache instead. The gate script runs the mirror
  example (SIN-72)
- [x] `pitch.md`'s open-core table updated to the line ADR 23 draws (SIN-38)
- [x] `PutManifest` requires a manifest's children to be placed in the publishing
  repository, so one tenant cannot claim another's scanned subject (SIN-80)
- [x] The artifact page shows each Sindri scan's findings per severity and its platform
  (SIN-87), added after v1.3.0 so that the announcement's claim is visible in the UI. The
  full vulnerability view stays in M11b (SIN-35)

**Out of scope.** Everything in M11b. Per-CVE waivers, licence policy, org-wide rules, and
compliance reports: undecided until built (ADR 33). Signature verification. Scanners other than
Trivy.

**Watch out for.** A scan result is a claim about a point in time. The ledger and the
decision endpoint must keep telling the truth about what was approved and when. And
"scanning a wheel" is not the same as scanning an image: a wheel or an npm tarball declares
dependency ranges, not pinned versions, so a scan mostly reports on the package's own name
and version. Decide what each protocol's scan covers in the milestone's ADR before writing
the job, and word the announcement to match.

**Gate.**
```bash
make ci && make test-integration
make up && make build && ./scripts/m11-scan-gate.sh
# push an image with a known-vulnerable package: an sbom and a scan appear as evidence;
# promotion to a stage gated on max_severity high is refused with the CVE named;
# the same for a wheel and an npm tarball;
# with the Trivy and Java databases mirrored to a local registry and no route to the public
# ones, a scan still succeeds (the scanning page's air-gapped example)
```

**Gate slice, Sprint 10, 2026-11-11.** `make lint` (under Go 1.27.1), `make test`,
`make test-integration`, `./scripts/oci-conformance.sh` (60 passed, 20 referrers specs
skipped), and `./scripts/m10-docs-gate.sh` passed on `m11a-gate`, with Go 1.27.4, Docker
29.8.0, Trivy 0.76.2, oras v1.3.0, and registry 3.0.0. The docs gate now runs 12 checks,
among them `scripts/m11-scan-gate.sh`, which runs `docs/scanning.md`'s own blocks: an image,
a wheel, and an npm tarball are each refused promotion with the CVE named, and a promotion
whose findings sit at the ceiling passes. Air-gapped, Sindri runs on a Docker network with
no route out, scans from a mirror of both databases, and names Log4Shell in a jar-only
image. [ADR 30](docs/adr/0030-severity-gate.md) records the rule: `max_severity` is a
ceiling, so `high` refuses only CRITICAL, and UNKNOWN is always refused. The gate reads the
newest Sindri scan per platform from the worker's metadata, every platform of an index must
have one, and the ledger records the evidence ids each approval read (migration 00012).
SIN-80 closes the way one tenant could push another's index and read its evidence. **A
scan-gated npm version that was never scanned cannot pass until M11b's re-scan,** because
npm refuses a re-publish; the page says so. **Rollback to 1.2.x** needs scan gates removed
first; the upgrade notes say so.

---

### M11b — Re-scan, vulnerability UI, and referrers ✅

**Goal.** A new CVE in something already approved for prod is flagged, each artifact's
vulnerabilities show in the UI, and evidence attached through standard OCI tooling is
discoverable. It was planned for after the announcement and started before it, on
2026-11-12, and shipped in two releases. Sprint 11 built the re-scan and the vulnerability UI,
released as v1.4.0 on 2026-11-12. Sprint 12 built the referrers API, released as v1.5.0 on
2026-11-13.

**Scope.**
- [x] A daily re-scan of every subject currently approved for any stage. A newly found
  vulnerability appears in the API, the UI, and a metric (SIN-33)
- [x] The UI shows each artifact's vulnerabilities by severity (SIN-35)
- [x] The OCI referrers API, so signatures and SBOMs attached by cosign or oras through
  standard OCI tooling are discoverable, which also clears the skipped referrers
  conformance specs (SIN-37, [ADR 32](docs/adr/0032-oci-referrers.md))

**Out of scope.** Notifications beyond the API, UI, and metric.

**Watch out for.** The re-scan must never rewrite history; it adds evidence.

**Gate.**
```bash
make ci && make test-integration
make up && make build && ./scripts/m11-scan-gate.sh
# a re-scan with a newer database flags an approved artifact without changing the ledger
./scripts/oci-conformance.sh   # referrers specs no longer skipped
./scripts/referrers-gate.sh    # oras and cosign attach and find through the API
```

**Re-scan slice, Sprint 11, 2026-11-12.** `make test`, `GOTOOLCHAIN=go1.27.1 make lint`,
`make test-integration`, `make docs`, and `./scripts/m11-scan-gate.sh` passed on
`m11b-rescan`, with Go 1.27.4, Docker 29.9.3, and Trivy 0.76.2. [ADR 31](docs/adr/0031-rescan-approved-subjects.md)
records the rules. A schedule (`scanning.rescanInterval`, 24h by default, `0s` off) scans
every approved subject again, and `POST /api/v1/subjects/{digest}/scan` scans one on
demand, which is also how an npm version gets a newer scan. A re-scan only adds evidence:
the ledger is untouched, a new finding blocks the next promotion only, and revoking stays a
person's call. Scan metadata now lists `package`, `installed`, and `fixed` per finding and
`new_vulnerabilities` against the previous scan, the gauge `sindri_approved_findings{severity}`
counts approved subjects with findings (with an alert example in the operations guide), and
the artifact page has a Vulnerabilities panel with a `new` marker. `TestScan_RescanFlagsAnApprovedSubjectWithoutChangingTheLedger`
and its scheduled twin run `serve` with a Trivy stub whose report changes between two
scans and show the extra CVE as new, the ledger, audit log, and events unchanged, the gauge
at 1, and the page marking it. The gate script approves its image at `dev`, re-scans it
with the page's own block, and checks `/api/v1/audit` byte for byte and the gauge at 1.
**The honest limit:** the gate runs real Trivy against the same database, so it finds
`new_vulnerabilities` empty. That a newer database flags a new CVE is proven only with the
stub. The real-Trivy integration tests skipped locally (no `trivy` on PATH, the pinned
image did not start); the gate used the real `-trivy` image. SIN-37 (referrers) is still
open.

**Referrers slice, Sprint 12, 2026-11-13.** `make ci`, `make test-integration`, `make docs`,
`./scripts/oci-conformance.sh`, and `./scripts/m10-docs-gate.sh` passed on `m11b-referrers`,
with Go 1.27.4, Docker 29.9.3, oras v1.3.0, and cosign v2.4.1. The conformance suite now
runs the content discovery workflow: 75 passed and 5 skipped, where it was 60 and 20. No
referrers spec is skipped. The five are three cross-repository blob mount specs, which
Sindri does not support, and two setup specs that run only when push is disabled.
[ADR 32](docs/adr/0032-oci-referrers.md) records the rules. A hosted manifest push with a
`subject` is indexed in `manifest_subjects` (migration 00013) from its bytes alone, and
`GET /v2/<name>/referrers/<digest>` lists the referrers placed in that repository and no
others (I2). A proxy answers with an empty list and asks no upstream, and a virtual
repository answers from its first readable hosted member that holds the subject.
Referrers are never evidence: a `signature` gate still reads only what was attached
through `/api/v1`. The collector keeps a referrer while one repository holds both it and
its subject. A referrer with neither an image config nor an image layer is not scanned on
publish, and anything that looks like an image still is. The docs gate now runs 13 checks,
among them `scripts/referrers-gate.sh`, which runs `docs/clients/referrers.md`'s own
blocks: oras attaches and discovers an SBOM, cosign signs and verifies through the API
with no fallback tag written, and the list is checked in another repository, through a
proxy, through a virtual repository, and after a delete. **Two reviews changed the first
draft:** it skipped the scan for any manifest with a subject, took the listed media type
from the client's header, and kept a deleted referrer alive for as long as its subject
lived. Each fix has a test that was checked to fail with its bug put back. **Limits the
page states:** manifests pushed before 1.5 are not listed until they are pushed again, a
repository declared in the configuration file with a `referrers` name segment must be
renamed before the upgrade, and a file attached with oras's default layer type is scanned
as an image. SIN-83 and SIN-86 shipped in the same sprint, in PRs #61 and #62; with the
second, two docs-gate runs in a row leave the Docker volume list unchanged.

---

### v1.5.1 — Hardening ✅

**Goal.** Close what a stranger could hit in the first week, before the announcement: a secret
shown by the API and the UI, a cached digest that cannot be removed, a PyPI filename that two
versions can hold, and a scan worker that can stall or retry forever. Ship it as a patch release.

**Scope.**
- [x] A proxy upstream URL with credentials in it is refused by the API, `config check`,
  `serve --config` and `sindri apply`. Rows that already hold one keep working, are redacted
  on read, and log one startup warning; upstream errors no longer repeat the user name
  (SIN-116, amends ADR 27)
- [x] An admin evicts and blocks one digest in an OCI proxy:
  `PUT` and `DELETE /api/v1/repositories/{name}/blocked/{digest}` and `GET .../blocked`.
  A blocked digest answers 404 until unblocked. Migration 00014 adds the table (SIN-73, amends
  ADR 14)
- [x] One filename belongs to one version in a hosted PyPI repository. A publish of a filename
  held by another version answers 409, and a delete removes the filename under every version
  that holds it (SIN-75, amends ADR 13)
- [x] `scanning.jobTimeout` (default 1h) bounds one whole scan job, and scans run on their own
  worker lane, so a stalled scan cannot hold up other queue work (SIN-81)
- [x] `scanning.offlineScan` passes `--offline-scan` to Trivy. It defaults to
  `skipDBUpdate`, for the air-gapped audience (SIN-82). Every scan also passes
  `--skip-version-check --disable-telemetry`, so no server phones home to Aqua
- [x] Startup sweeps stale `sindri-scan-*` staging directories left by a crash (SIN-84)
- [x] Scan limits a retry cannot cure (archive cap, unsafe path, too many platforms, duplicate
  platform, unsupported child, no platforms) fail the job once and count as `failed` in
  `sindri_scans_total`, instead of retrying or being counted as skipped. A job deadline expiry
  is still retried (SIN-85)

**Out of scope.** SIN-56, 58, 65, 74, and 76 stay unscheduled. Evicting a digest from an npm or
PyPI proxy, and blocking by anything but digest.

**Gate.**
```bash
make ci                      # gofmt, vet, golangci-lint, unit tests with -race, docs
make test-integration        # real Postgres and MinIO
go test -tags integration -run 'TestAPI_EveryRouteHasAnAuthorizationCase|TestManifests_ShortAndLongFormsAreIdentical|TestReconcile_ShortAndLongFormsProduceIdenticalDatabaseState' ./...
scripts/m11-scan-gate.sh     # real Trivy, still green with the scan lane and deadline
# SIN-82: run Trivy --network none with a pre-seeded cache
# SIN-73: through an OCI proxy, pull, evict and block, re-pull gives 404, unblock, re-pull succeeds
git tag v1.5.1 && git push origin v1.5.1   # the release workflow is green
```

**Gate run, 2026-11-16.** On the branch with Go 1.27.4 and Trivy 0.69.3: `make ci`,
`make test-integration` (route walk and both configuration golden tests included) and
`./scripts/m11-scan-gate.sh` passed, including its air-gapped mirror and pre-seeded-cache runs.
Trivy with `--network none`, a pre-seeded cache and a jar image made no network attempt, and
online the version check and telemetry are skipped. The SIN-73 block is covered by integration
tests against real Postgres and a fake upstream; it was not walked by hand with `docker pull`.
CI on main and the release workflow passed on 54dc0e8, and v1.5.1 is published with binaries,
the 1.5.1 and 1.5.1-trivy images (amd64 and arm64), the 1.5.1 chart, and the docs site.

---

### v1.6.0 — Notifications ✅

**Goal.** A re-scan finding in something approved, or a promotion, tells someone without a
person polling, and an administrator can see what was sent. Pulled forward from M12, because
a re-scan that finds a CVE in production and tells nobody is the weakest point of the
security claim. Ships as a minor release: it adds a configuration section, routes, a page,
and metrics.

**Scope.**
- [x] ADR 34: two events, `finding.new` (new findings on an approved subject) and
  `lifecycle.promoted`; a signed JSON envelope (HMAC-SHA256 over timestamp and body);
  delivery through the queue table; a server-level `notifications:` section (SIN-117)
- [x] Migration 00015 adds `webhook_deliveries`. Each event inserts its delivery rows and
  `deliver_webhook` jobs in the transaction of the change that caused it: the promotion's
  ledger row, or the scan evidence row. A retried scan cannot send a finding twice (SIN-117)
- [x] 2xx is delivered; 408, 429, 5xx and network errors retry with backoff up to
  `notifications.maxAttempts`; anything else, a redirect included, fails at once. Errors
  and logs name the webhook and host only (SIN-117)
- [x] Admin API: list webhooks and deliveries, read one delivery, redeliver;
  `sindri_webhook_deliveries_total{result}` and `sindri_webhook_delivery_duration_seconds`
  (SIN-117)
- [x] An admin-only System page with a failing-webhook status line, the webhooks (scheme and
  host only), and the delivery log; an artifact page shows administrators the notifications
  sent about it (SIN-112, the first slice of SIN-107)
- [x] `docs/notifications.md`, with signature verification in shell and Go

**Out of scope.** Revoke, publish, and first-scan events; email, Slack formatting, and
per-user subscriptions; per-repository webhooks in manifests; the rest of the System page
(queue, scanner, garbage collection, storage), which stays SIN-107.

**Gate.**
```bash
make ci
make test-integration        # includes the TestNotifications_* gate tests through serve
go test -tags integration -run 'TestNotifications_|TestAPI_EveryRouteHasAnAuthorizationCase|TestUI_EveryRouteHasAnAuthorizationCase' ./...
# by hand: make run, a local receiver, promote an artifact, check the signature, open /system
git tag v1.6.0 && git push origin v1.6.0   # the release workflow is green
```

**Gate run, 2026-11-16.** On the branch: `make ci` and `make test-integration` passed, including
the `TestNotifications_*` gate tests through `serve` (a promotion and a re-scan finding each
deliver one signed webhook; a finding is sent once per approving repository; a receiver that is
down gets retries and then a recorded failure; redelivery) and both route walks. Walked by hand
against the development stack with a separate receiver: a promotion delivered one webhook whose
signature the receiver verified; with the receiver down the delivery failed after its attempts,
the error naming only the host, and the metric and the webhook's `failing` flag followed; a
redelivery after recovery arrived signed and cleared `failing`; SIGHUP reloaded. Neither the
URL's path and query nor the secret appeared in `config show` or the server log. The System page
was checked by its integration tests, not in a browser. CI on main and the release workflow
passed on 35c7556, and v1.6.0 is published with binaries, the 1.6.0 and 1.6.0-trivy images
(amd64 and arm64), the 1.6.0 chart, and the docs site.

---

### v1.7.0 — UI first look ✅

**Goal.** The pages a newcomer meets first look finished and stay usable at hundreds of
repositories, before the announcement. Sprint 15, under epic SIN-89. Ships as a minor
release: it adds a server-level setting, `ui.docsUrl`, and loosens one CSP directive.

**Scope.**
- [x] Design foundation: spacing, type, and semantic colour tokens, a named component set, a
  component reference page rendered only in tests, and `web/DESIGN.md`. Tests recompute the
  text (4.5:1) and fill (3:1) contrast tables from `sindri.css`, and fail an unused class or
  a stylesheet over 30 KB (SIN-90)
- [x] Test harness: a seed of 500 repositories and 50,000 packages written with COPY,
  `make ui-seed`, a p95 limit of 200ms and a per-page query ceiling on that set for admin, a
  restricted reader, and a writer, budgets for CSS, script, and page size, and
  `make ui-preview`. The ceilings found and removed two N+1s: the repository list (205
  queries to 3) and the OCI tag page (153 to 3) (SIN-100)
- [x] `sindri.js` (3.4 KB): copy buttons, local time on `<time>`, the `g r` and `?`
  shortcuts, and a sign-in redirect on an htmx 401 (SIN-91)
- [x] First impressions: favicon, not-found and error pages, the "sign-in is not configured"
  page with the exact `auth.oidc` block, session expiry through `HX-Redirect`, a header that
  collapses under 720px, a footer docs link from `ui.docsUrl`. CLAUDE.md and ADR 21 name the
  help page's hashed inline stylesheet as the one CSP exception (SIN-98)
- [x] "Use this" panel: pull, install, and client setup commands per protocol, and promote,
  revoke, and re-scan as `curl` for writers on hosted content. No token is ever rendered, and
  the commands are run against a real server in an integration test (SIN-92)
- [x] Repository list at scale: a GET filter (text, type, protocol), grouping by namespace, a
  table view by default above 30 repositories, 200-row pages, and package count and last
  publish from one aggregate query. The UI's `form-action` is now `'self'` and every form
  must be an explicit GET (ADR 21 amended). Stored size was dropped: it pushed p95 to 476ms
  (SIN-96)

**Out of scope.** Screenshots in CI: they stay a person's job, reviewed in Safari against
`make ui-preview` and a seeded `make run` (decision recorded in SIN-100). Stored size per
repository, which needs a maintained summary. The rest of epic SIN-89.

**Gate.**
```bash
make ci
make test-integration        # includes TestScale_* on the seeded set and both route walks
# by hand: make ui-preview, and make ui-seed + make run, in Safari, light and dark
git tag v1.7.0 && git push origin v1.7.0   # the release workflow is green
```

**Gate run, 2026-11-17.** On the branch: `make ci` and `make test-integration` passed. Every
page on the seeded set rendered with p95 under 30ms, the repository list in 4 queries for
every filter, page, and view. Each new guard was shown to catch its bug once: a per-row query
over the ceiling, a stylesheet over budget, a not-found page that differed for an unreadable
repository, a rendered token, and a form overriding its GET. The reference page and the
seeded UI were reviewed by eye in Safari. CI on main first failed on a test-only race in
`internal/remote` (parallel test servers closing `http.DefaultTransport`'s idle connections),
fixed in #75. The re-run on main
and the release workflow passed on e7152bc, and v1.7.0 is published with binaries, the 1.7.0
and 1.7.0-trivy images (amd64 and arm64), the 1.7.0 chart, and the docs site.

---

### v1.7.1 — Repository last publish, stored ✅

**Goal.** Keep the repository list inside its p95 budget. v1.7.0 computed each row's last
publish as `max(versions.published_at)` over every version of the page's repositories: about
17ms of a 21ms query on the seeded set, and a p95 of 205–212ms on a loaded CI runner, over the
200ms budget (SIN-119).

**Scope.**
- [x] Migration 00016 adds `repositories.last_published_at`, backfilled from versions. Triggers
  on `versions` and `tags` keep it current on every write path, including proxy fills and an
  older binary after a rollback. It never decreases. A tag counts when it is created or moves
  to another digest, not when an unchanged tag is re-pushed or refreshed. The triggers exist
  before the backfill runs, so a publish during the upgrade is not missed
- [x] `ListRepositoryStats` reads the column. OCI repositories now show a last publish after
  their next tag push; before, they always showed none

**Gate run, 2026-11-18.** `make ci` and `make test-integration` passed, including tests for
the backfill, each protocol's publish, a proxy fill, a delete, older and undated versions, 8
concurrent publishers into one repository, and a same-digest tag update, which was shown to
fail without its fix (★). The repository list's p95 on the seeded set fell from 28ms to 9.4ms
locally, and from 51ms to 36ms under `-race`. CI on main and the release
workflow passed on ed6a038, and v1.7.1 is published with binaries, the 1.7.1 and 1.7.1-trivy
images (amd64 and arm64), the 1.7.1 chart, and the docs site.

---

### v1.8.0 — UI pages that answer ✅

**Goal.** A repository, package, or artifact page answers "which version is in prod, and is
it clean?" without a click into each artifact, and every page passes one accessibility
check. Sprint 15, second half, under epic SIN-89.

**Scope.**
- [x] Repository and package rows: latest version or tag, version count, last publish,
  stage, and worst severity per row, with filter and sort as GET forms. Worst severity counts
  only current versions (every OCI tag target, npm's `latest`, PyPI's highest version) and is
  aggregated per package in SQL. A proxy's rows read nothing from hosted subjects, and its
  header shows cached entries and the last successful fetch. Versions order by semver and
  PEP 440 (`model`), and dist-tags are pills on their version. No migration: publisher is the
  subject's owners and a tag's time is its digest's first publish (SIN-97)
- [x] Artifact page: a verdict strip under the title (stage or "revoked from X", worst
  severity, scan age, and new CRITICAL or HIGH findings since approval), the names that point
  at the digest, "Also placed in" over readable repositories only, sections with a sticky
  in-page nav, a platform table on an index, and layers with size bars and build steps.
  Upstream artifacts show no verdict. Rows and the strip share one stage rule, and a scan the
  promotion gate would refuse (an incomplete index, or a pre-1.3 scan) never reads as
  scanned. Command blocks wrap instead of scrolling. Signature state waits for SIN-42 (SIN-93)
- [x] Accessibility and small-screen pass over every page to WCAG 2.2 AA: landmarks, a
  breadcrumb list, `aria-current`, table captions, a live region for htmx swaps, a solid
  focus ring and 3:1 control borders, 24px targets, reduced motion, and forced colours. A
  mechanical test over every golden page runs in `make test`. The manual checklist is in
  `web/DESIGN.md`, waiting for its first dated pass (SIN-99)

**Out of scope.** Vulnerabilities panel v2 and the CVE overview (SIN-94, 103), which need a
queryable shape for findings first. Search (SIN-101) and home (SIN-102).

**Gate.**
```bash
make ci
make test-integration        # TestScale_* covers the new row columns
# by hand: make ui-preview, and make ui-seed + make run, in Safari, light and dark
git tag v1.8.0 && git push origin v1.8.0   # the release workflow is green
```

**Gate run, 2026-11-18.** On the branch: `make ci` and `make test-integration` passed. On the
seeded set every page stayed within its query ceiling: repository pages in 4 to 8 queries,
artifact pages in 17 to 21. The slowest p95 was 63ms, for a repository of 50 images with 200
tags each. The rows and the artifact page were reviewed by eye in Safari. A final review found
a proxy page showing a hosted repository's tag and publish time for a shared digest. It also
found rows calling a revoked digest "not promoted", and a partly scanned index reading as
clean. Each fix has a test shown to fail without it. The same review led to SIN-122, below.

Follow-ups filed: SIN-120 (a proxy's last upstream error), SIN-121 (PyPI yanked state,
PEP 592), and SIN-122 (a proxy's artifact page shows a hosted subject's identity and
lifecycle when the digest is shared). None is scheduled.

CI on main and the release workflow passed on facacab, and v1.8.0 is published with
binaries, the 1.8.0 and 1.8.0-trivy images (amd64 and arm64), the 1.8.0 chart, and the docs
site. The manual VoiceOver pass recorded in `web/DESIGN.md` is still to do.

### v1.9.0 — Tidy-up and signature verification ✅

**Goal.** Close the hardening tickets and the two UI leftovers, and make the `signature` gate
verify a signature instead of only checking that one is present: M14's first half, pulled
forward into Sprint 16, the M12 feedback window. Three PRs: #95, #96, #97.

**Scope.**
- [x] An administrator releases a hosted npm or PyPI name or scope claim with
  `DELETE /api/v1/repositories/{repo}/claims/{name}`, refused while a version remains; each
  release is recorded, and deleted version numbers stay retired across it (SIN-56)
- [x] Files flagged `upstream_gone_at` are hidden from listings, behind a partial index, and
  the redirect and cached-bearer gaps are tested (SIN-65)
- [x] An npm proxy's packument memory is bounded by a 512 MiB byte budget with a read lane
  and a write deadline; a request that cannot get a share answers 503 with `Retry-After`
  (SIN-74, ADR 24)
- [x] Compose's MinIO healthcheck waits for the real server, as the tests do (SIN-76, ADR 11)
- [x] A proxy page shows its last upstream error until the next successful fetch, stored
  per proxy as kind, status, and host only, written at most once a minute (SIN-120)
- [x] PyPI yanking (PEP 592): a hosted repository yanks a version through the API, a proxy
  carries upstream's state through, and the simple index and the UI show it (SIN-121)
- [x] A `signature: {identities, keys}` gate verifies the Sigstore bundle `cosign sign`
  pushes as an OCI referrer, keyless against a trusted root (TUF, or a local file when
  air-gapped) or with PEM public keys, at promotion. The verification is recorded as
  evidence scoped to its repository (I2) and cited by the approval. A bare `signature`
  stays presence-only with a deprecation warning. ADR 36, which amends ADR 32 decision 2
  (SIN-42)

**Out of scope.** npm provenance, which moves to its own ticket after M15. The legacy
`sha256-<hex>.sig` signature tags. The admission webhook (SIN-40), M14's second half.

**Gate.**
```bash
make ci
make test-integration
make docs
scripts/signature-gate.sh    # real cosign v3: signed image promoted, unsigned and wrong-key refused
git tag v1.9.0 && git push origin v1.9.0   # the release workflow is green
```

**Gate run, 2026-12-02.** Each PR passed `make ci`, `make test-integration`, and `make docs`
before review, and #97 passed `scripts/signature-gate.sh` against real cosign v3.1.6. Each
PR had a final review, and each finding was fixed with a test shown to fail without the fix.
The ones that mattered: a packument budget leak on the virtual tarball path, a claim release
that un-retired version numbers, stalled upstreams not recorded as errors, signature
evidence readable from a repository that never placed the subject, and Rekor v2 key bundles
refused. CI then found go.mod untidy, so `make ci` now runs `go mod tidy -diff` too.

Known limits: keyless verification is tested with sigstore-go's fixtures, not against the
public-good instance. A refused redirect is not recorded as an upstream error, and a proxy's
yanked state is not shown as a pill in the UI.

CI on main and the release workflow passed on 7992a98, and v1.9.0 is published with
binaries, the 1.9.0 and 1.9.0-trivy images (amd64 and arm64), the 1.9.0 chart, and the docs
site, which now has the signatures page.

### v1.10.0 — Hugging Face as the fourth protocol ✅

**Goal.** M15 without Xet upload: models and datasets behind `HF_ENDPOINT`, in hosted,
proxy, and virtual repositories, with hosted names that a proxy cannot shadow, and proof
that vLLM serves models from Sindri, air-gapped included. Five PRs: #99, #100, #101, #102,
#103.

**Scope.**
- [x] Protocol presenters in the UI, so a fourth protocol adds no template branches (SIN-111)
- [x] ADR 37: the Hub routes, one commit per lifecycle subject, mutable refs, and Xet as an
  upload transfer only, from a client spike (SIN-129)
- [x] Downloads through `huggingface_hub`, `transformers` and `datasets`, from hosted, proxy
  (huggingface.co) and virtual repositories. One hosted name claims its whole organisation.
  Proxied bytes are verified and filled single-flight, and gated or private upstreams are
  opt-in per repository with `allowGated` (SIN-47)
- [x] Upload over LFS: `create_repo`, `upload_file`, `upload_folder`, `create_commit`,
  branches and tags. Signed byte routes stage hash-checked bytes and only the authorized
  commit places them, the second rule 7 exception (SIN-130)
- [x] Multi-GB files through upload, the proxy cache and garbage collection. S3 part sizes
  follow the object's size, which removes an ~84 GB ceiling and fixes S3 uploads over 5 GiB
  for every protocol (SIN-131)
- [x] `scripts/huggingface-gate.sh`, `docs/clients/huggingface.md` with runnable Python
  examples, and a quickstart example (SIN-132)
- [x] vLLM serves models from Sindri with only `HF_ENDPOINT` and `HF_TOKEN` set: a proxied
  model after the upstream is cut, a carried and uploaded model, and a warm offline cache.
  `scripts/vllm-gate.sh` and `docs/clients/vllm.md`, which the gate runs unchanged
  (SIN-137)

**Out of scope.** Xet upload, so 2.x clients upload with `HF_HUB_DISABLE_XET=1` until
v1.11.0 (SIN-136). Spaces.

**Gate.**
```bash
make ci
make test-integration
make docs
scripts/huggingface-gate.sh   # real huggingface.co; HF_GATE_LARGE_GIB=3 adds a multi-GB round trip
scripts/vllm-gate.sh          # manual: CPU vLLM on a network with no route out but Sindri
git tag v1.10.0 && git push origin v1.10.0   # the release workflow is green
```

**Gate run, 2026-12-03 and 2026-12-04.** Each PR passed `make ci`, `make test-integration`,
and `make docs` before review, and had an Opus review whose findings were fixed with tests.
`scripts/huggingface-gate.sh` passed with `huggingface_hub` 2.5.0, `transformers` 5.25.1
and `datasets` 5.2.0, without `HF_HUB_DISABLE_XET` for downloads, and with a 3 GiB round
trip. A 5 GiB single LFS PUT into MinIO peaked at 65 MiB RSS. `scripts/vllm-gate.sh` passed
all three cases with vLLM 0.34.0 on CPU. The findings that mattered: an OCI blob route that
served digests placed in non-OCI repositories (it predated M15), a batch that could mint
millions of signed URLs, a hosted commit changeable through DELETE, `/api/v1` bypassing
`allowGated`, and `POST api/validate-yaml` missing, which made `hf upload` of any model with
a model card fail.

Known limits: a proxy's `refs` answers `main` only. GPU images and gated models through a
proxy are not yet verified.

**After the release: SIN-139 ✅ (PR #106, 2026-12-04).** The vLLM page is now proven beyond
the toy model. Every run wiped vLLM's local cache first, and vLLM had no route to the
internet in any of them.
- **A team's own server:** a Sindri behind a TLS reverse proxy on the LAN, reached by its
  internal DNS name. Qwen2.5-3B-Instruct (two shards and an index, 5.8 GB) was uploaded in
  409 s and served from an empty vLLM cache in 414 s. It was also served through the proxy,
  including after Sindri's upstream was cut, and Sindri stayed under 90 MiB RSS throughout.
- **Kubernetes:** `scripts/vllm-kind-gate.sh` (kind, Calico, Sindri from the Helm chart)
  runs the page's NetworkPolicy and Deployment as written, apart from the CPU-only changes.
- **Opt-in sharded run:** `VLLM_GATE_SHARDED_MODEL` adds a sharded model to
  `scripts/vllm-gate.sh`. Its last step has not passed end to end, because huggingface.co
  throttled the long downloads.
- **Page fixes:** upload through `publicUrl`, warm a proxy with the whole repository, and
  `VLLM_CPU_KVCACHE_SPACE` on a cluster with no GPU. They reach the docs site with the next
  release.
- **Follow-ups:**
  - SIN-142 ✅ (PR #108, 2026-12-06), below.
  - SIN-140 and SIN-141: LiteLLM and LM Studio. Both are unscheduled.

CI on main and the release workflow passed on 96ce4fe, and v1.10.0 is published with
binaries, the 1.10.0 and 1.10.0-trivy images (amd64 and arm64), the 1.10.0 chart, and the
docs site, which now has the Hugging Face and vLLM pages.

**v1.10.1 ✅ (2026-12-06): SIN-142, a stalled proxy fill resumes.** A Hugging Face cache fill
whose upstream connection does any of the following is dropped and asked for again from the
byte received, with a fresh resolve and `Range`:
- stays under 1 MiB/s for 30 s of time spent waiting on upstream;
- goes silent;
- breaks;
- ends early.

The whole-file hash still decides what is cached, and a client streaming the fill sees no
break. There are eight reconnects per fill. Once they are spent, a stall keeps its slow
connection. This is recorded as an ADR 37 amendment to decision 13.

The sharded `VLLM_GATE_SHARDED_MODEL=Qwen/Qwen2.5-3B-Instruct` run now passes end to end:
- the proxy warmed in 182 s, with Sindri at a 44 MiB peak RSS;
- after the cut, it was served from an empty vLLM cache in 66 s;
- it was uploaded, then served from hosted in 86 s, with an 81 MiB peak.

The Hub was fast during that run, so the reconnect is proven by the unit and integration
tests, not by a live throttle. The release also publishes SIN-139's vLLM page fixes. That
completes Sprint 17, which was closed early. Xet upload (SIN-136) remains for Sprint 18 and
v1.11.0, so the M15 epic SIN-127 stays open.

**v1.10.2 ✅ (2026-12-07): dependency updates and the Artifact Hub listing.** A patch release
with no behaviour change, cut so that the following reach deployments:
- The `-trivy` image moves to Trivy 0.77.0 (#113). Its index digest was checked against the
  tag, and its cosign signature verified against `aquasecurity/trivy`'s
  `reusable-release.yaml` at `refs/tags/v0.77.0`. The pins in `Dockerfile.trivy` and
  `internal/testsupport/trivy.go` moved together, so the tests ran the Trivy that ships.
- aws-sdk-go-v2 (#115) and goose 3.30.2 (#116) are updated in the binary.
- The chart's Artifact Hub repository metadata (#110) is pushed for the first time, as the
  `artifacthub.io` tag beside the chart, which the verified-publisher listing needs.

Also in the release: the postgres `18-alpine` pins all move to one digest (#114, #117);
CI moves to `actions/download-artifact@v8` (#112) and runs in four integration shards (#111);
and an accidentally committed coverage profile is no longer tracked (#118). CI on main and
the release workflow passed on 9629b56. v1.10.2 is published with binaries, the 1.10.2 and
1.10.2-trivy images (amd64 and arm64), the 1.10.2 chart, and the docs site.

**v1.11.0 ✅ (2026-12-08): Xet upload (SIN-136). M15 is complete, and the epic SIN-127 is
closed.** `huggingface_hub` with `hf_xet` uploads to a hosted repository with no client
setting. Xet is a transfer format only: Sindri verifies every chunk, xorb, verification and
file hash itself and stores each file whole, by sha256, through `cas`. Four stacked PRs, each
with an Opus review whose findings were fixed with tests:
- #120, the pure `xet` format package: hashing, the xorb and shard parsers, fuzzed.
- #121, the write token, xorb staging as a GC root, and the CAS routes, dark.
- #122 and #123: shard verification, the rebuild, consume at commit, and Xet switched on; then
  knowledge of consumed xorbs, so that a client whose three-week shard cache names them
  rebuilds from the placed file (migration 00027).
- #124, the real-client proof, the docs, and LZ4 decoding block by block: one frame per chunk,
  any standard block size, into a buffer bounded by the chunk's declared size, because
  huggingface.js writes 4 MiB-block frames.

**Gate run, 2026-12-08.** `make lint`, `make test`, `make test-integration` and `make docs`
passed, CI on main passed on f99644d, and each
xet fuzz target ran for 30 s. `scripts/huggingface-gate.sh` passed with `huggingface_hub`
2.6.0 and `hf_xet` 1.8.0, 1.33.0 and `hf_xet` 1.6.0 (both over Xet), and 0.36.2 (over LFS),
covering dedup across uploads, another actor, a retried xorb, expired staging and the
documented cache-clearing remedy, a forced token refresh, and 1 GiB over Xet at a 62 MiB peak
RSS. `scripts/vllm-gate.sh` passed all three cases with the upload leg over Xet. Not proven
with a real client: an upload behind the Nginx test instance, an upload into S3 storage, and a
huggingface.js upload.

The release workflow passed on f99644d, and v1.11.0 is published with binaries, the 1.11.0
and 1.11.0-trivy images (amd64 and arm64), the 1.11.0 chart, and the docs site. Two nits from
the last review land with this roadmap update: a test that now names the truncated-block
refusal, and ADR 37's reason for the one-frame rule. Follow-up: SIN-143, `list_repo_commits`
answers 404 (shipped in v1.14.0).

### v1.12.0 — High availability ✅

**Goal.** M13: several API replicas behind a load balancer with no sticky sessions, and a
worker that scales apart from them. Four stacked PRs in Sprint 19 (Dec 10–27, started
early, closed on Dec 10); this record landed with the last. v1.12.0 was released on Dec 10.

- #126, SIN-71: upload sessions are rows in Postgres and staged bytes live in the bucket, so
  each request of a chunked push may reach a different replica (ADR 39).
- #127, SIN-133: `serve --api-only` and `serve --worker-only`, and the `instances` table,
  one heartbeat row per process with its mode, version and configuration hash.
- #128, SIN-134: the chart runs several API replicas and a worker Deployment on S3, with a
  PodDisruptionBudget and a graceful drain.
- #129, SIN-113: the System page lists the instances with the jobs they
  hold and warns on mixed versions and on configuration drift. `sindri_instances` and
  `sindri_instances_mismatched` expose the same on `/metrics`, with an alert. An asset URL
  under another version now gets the current bytes with `no-store` instead of a 404, so a
  page from an old pod keeps its styling during a rollout. The htmx fragments are plain
  server-rendered HTML with no state, so a fragment from a newer replica is safe in an
  older page. `TestHA_UISignInAndPagesAcrossReplicas` signs in across three replicas, and
  `scripts/ha-gate.sh` fetches the System page and an asset on every pod.

SIN-113's second half, the admission decisions view, is SIN-148, "UI for admission decisions
(M14)", shipped in v1.13.0.

**Gate.** `scripts/ha-gate.sh` (`make ha-gate`): a chunked push through the Ingress across
three API pods, a push that outlives a rolling restart, and a worker-only pod draining the
queue.

### v1.13.0 — Admission webhook ✅

**Goal.** M14's second half: a cluster refuses an image that is not approved for its
environment, and the UI explains why. Four PRs in Sprint 20 (Dec 11–15, closed early).
v1.13.0 was released on Dec 15.

- #132, SIN-110: the artifact page lists referrers, summarises evidence, and shows a hosted
  OCI artifact as verified, present but not verified, or unsigned.
- #133, SIN-148 first half: every `GET /api/v1/decisions` answer is recorded with its caller,
  off the decision path, and pruned by `worker.retention.decisions` (ADR 40).
- #137, SIN-40: `sindri admission`, a new mode of the same binary, pins tags to digests and
  refuses what Sindri has not approved for the namespace's environment. It fails closed. The
  chart deploys it with `admission.enabled`; see
  [docs/kubernetes-admission.md](docs/kubernetes-admission.md).
- #138, SIN-148 second half: `/ui/decisions`, and "Deployments" on the artifact page. A
  reader sees a decision's caller only when they can read every repository that places the
  digest now and every one that placed it when the decision was recorded.

Left out of SIN-110 at planning: a red "verification failed" state, because failures are not
stored; a browsable SBOM component list; and claimed against verified provenance.

Known limits: the webhook does not authenticate its caller, which an optional
`admission.tls.clientCAFile` added in v1.14.0 (SIN-156). Without tickets: placement is
recorded up to about a second after the answer, and the digest filter's response time hints
at how often a digest was asked about.

**Gate.** `scripts/admission-gate.sh` (`make admission-gate`) on kind: an unapproved image is
refused, the same image is admitted after promotion and runs pinned to its digest, and a new
pod is refused while Sindri is down. The Decisions page shows both answers.

### v1.13.1 — npm manifest names on Windows ✅

A security patch, released on Dec 16 from v1.13.0. Running the tarball tests on Windows
(SIN-58) showed that pnpm there removes characters it cannot write, so a file named
`package.json?` was installed as the package's manifest while Sindri showed the real one.
Publishing such a name is now refused. The advisory is GHSA-v9h2-gc6c-27f2, and `main` got the
same fix in #141.

### v1.14.0 — Release hardening ✅

**Goal.** Sindri's own releases meet the standard it sets for others, and Sindri can be driven
from CI and Argo CD. Sprint 21 (Dec 16–17, closed early). v1.14.0 was released on Dec 17,
after v1.14.0-rc.1 had tried the signing on Dec 16.

- #140, SIN-146: archives, images and the chart are signed without a long-lived key and carry
  build provenance, each archive has an SBOM, and there is a Windows build of the client
  (ADR 41). See [docs/verify.md](docs/verify.md).
- #141, SIN-58: the npm name check runs against real clients on Windows (ADR 24).
- #142, SIN-156: the admission webhook can require the API server's client certificate.
- #143, SIN-145, 147, 158: the [GitOps guide](docs/gitops.md), a webhook that drains before it
  stops, and ADR 42: Kubernetes CRDs are accepted, and built when an adopter asks.
- #144, SIN-145: `${SINDRI_TOKEN}` is refused in manifests.
- #145, SIN-159: the management API finds repositories with a slash in the name.
- #146, SIN-160: an administrator can delete a repository `sindri.yaml` no longer lists
  (amends ADR 17).
- #147, SIN-162: a repeated `repos:`, `lifecycle:` or `defaults:` section is refused.
- #148, SIN-143: `list_repo_commits` works for hosted Hugging Face models and datasets
  (amends ADR 37).

Follow-ups, not scheduled: SIN-157, `npm unpublish` prints success although Sindri answers
404, and SIN-161, handing a repository over between `serve --config` and `sindri apply`.

Known limit: if a Hugging Face id that never had `main` loses every branch and then gets an
identical old tree, its history shows the old commit title.

**Gate.** `scripts/verify-release-gate.sh 1.14.0` runs the commands of docs/verify.md against
the published release, and a changed archive, a changed `checksums.txt` and a wrong identity
are each refused. The release workflow runs it as its last job. The client and cluster gates
are `scripts/gitops-gate.sh`, `make admission-gate` and `scripts/huggingface-gate.sh`.

---

### Later

Planned on 2026-11-11, before the announcement, so that the work after M11b continues
rather than restarts. The phase has one measurable goal: **ten teams running Sindri in
production.** Milestones are ordered by what moves that number, not by what is interesting
to build, and each one gets its gate written when it starts. Items without a ticket get
one when they are scheduled.

**M12, a feedback window and hardening.** Two to four weeks right after the announcement
where the roadmap is driven by what strangers report, so that the next milestone is chosen
from evidence rather than from this list. Scope: the hardening tickets Sprint 13 leaves
(SIN-56, 58, 65, 74, 76); an import tool only if the proxy-in-front migration turns out not
to be enough. Notifications were planned here and moved to Sprint 14 (SIN-117), and most of
the hardening list to Sprint 13, so that the window holds only what strangers report. Gate: every issue opened by an outside adopter in the window is answered, and the
ones that block adoption are fixed.

**Order since 2026-12-03:** M15 (with Xet upload), then M13, then the rest of M14, decided after the
announcement. Sprint 17 started early on Dec 3. ADR 37's client spike found that
`huggingface_hub` 2.x with `hf_xet` installed uploads only through Xet, so v1.10.0 ships
downloads and LFS upload (with `HF_HUB_DISABLE_XET=1`), and Xet upload, about three weeks
of work, shipped as v1.11.0 in Sprint 18 (planned for Dec 8–28, closed early on Dec 8,
SIN-136), before
high availability, which moves to Sprint 19 (Dec 10–27, started early) as v1.12.0. Signature verification (SIN-42), M14's first half, shipped in v1.9.0, and the
admission webhook (SIN-40) with its UI view (SIN-148) followed M13 in v1.13.0.

**M15, Hugging Face as the fourth protocol.** Shipped in v1.10.0, with Xet upload in v1.11.0 (SIN-136); the epic SIN-127 is closed. Committed on 2026-11-16: the Hub download
protocol for models and datasets behind `HF_ENDPOINT`, hosted, proxy, and virtual, proxying
huggingface.co with hosted names that proxies cannot shadow. An organisation can then keep
models on its own infrastructure, air-gapped included, behind the same lifecycle gates and
provenance as its code, which nobody offers today. It is a new adapter on the shared core
plus a small additive migration for its protocol and subject kind, as npm needed (ADR 24).
Watch out for file size: a model is many gigabytes, so uploads, the proxy cache, and garbage
collection get their first real test at that scale.

**M13, high availability ✅.** Built in Sprint 19 and shipped in v1.12.0 on 2026-12-10 (see its record above). Shared upload sessions, several replicas (SIN-71), and the split
`--api-only` and `--worker-only` modes the pitch promises; the queue table was built for
this (ADR 20), so the work is moving upload sessions out of process memory and adding the
two flags. This was first until 2026-12-02 because "grows with you" is the claim no competitor makes, and
it is unkept until a second replica runs. It also makes M14 credible: a cluster whose
deployments are gated on a single-replica registry is the scaling story a platform team
fears. Gate: a chunked `docker push` through a load balancer across three replicas, and a
worker-only pod draining the queue.

**M14, trust enforced end to end ✅.** Completed in v1.13.0 on 2026-12-15 (see its record above). Signature verification for cosign and Sigstore, then
the Kubernetes admission webhook calling the decision endpoint. The first half shipped in
v1.9.0: a `signature: {identities, keys}` gate verifies the signature (ADR 36). The webhook is the clearest
demonstration of the thesis: a deployment refused because exactly that digest is not
approved for that environment. Gate: a `kind` cluster refuses an unapproved image and admits
it after promotion, and a promotion gated on `signature` refuses an artifact whose signature
does not verify.

**M16, a fifth protocol, chosen by demand.** If adopters have not said which, the default is
**Maven**: hosted, proxy, and virtual, with `maven-metadata.xml` and checksum files, because
it is the reason most teams stay on Nexus. Two alternatives to weigh against it:
- **Go modules**: the `GOPROXY` protocol (`list`, `.info`, `.mod`, `.zip`, `@latest`), plus
  a checksum-database story so `GONOSUMDB` is not the only way to use it. Cheap, and it
  matches the audience a Go project attracts.
- **Helm's own repository format** (`index.yaml` and chart tarballs), only if OCI charts turn
  out not to be enough. Helm-over-OCI already works and is tested (v1.0.1).

**Then paid work, added beside the open code**
([ADR 33](docs/adr/0033-open-source-boundary-and-cncf.md)), and only once there are
production users to sell to. Sindri stays Apache 2.0, and nothing that is open today moves
behind payment. First candidates: advanced auditing and compliance for regulated
organisations, such as reports for the EU Cyber Resilience Act, NIS2, or DORA, audit
retention with guarantees, delivery into air-gapped networks, and managed hosting.
Undecided until each is built: per-CVE waivers with expiry, licence policy, org-wide rules
teams cannot override, and multi-region replication. SAML and LDAP go through an OIDC
bridge such as Dex or Keycloak.

**The CNCF Sandbox, a goal and not yet a commitment.** Decided once Sindri has production
users and its funding is known. It would need sign-off on commits (DCO), a governance
document, a code of conduct, and a check of the CNCF's current requirements (ADR 33).

**On request, not scheduled.** GCS and Azure Blob Storage, each a small backend behind the
existing interface and the conformance suite.

**The UI, not scheduled (SIN-89).** Collected on 2026-11-12 as reminder tickets, so that UI
work is picked from a list rather than invented per milestone. The UI today is four
read-only pages; the aim is that every question a person brings to a registry has a page
that answers it, and that a change is a command to copy, not a button. The epic holds the
shared look, UX, and size targets, and each ticket gets a milestone when it is picked up.
- **Sharpen what exists**, with no new backend data: design foundation (SIN-90), script
  file (SIN-91), pull and install commands (SIN-92), artifact verdict header (SIN-93),
  vulnerabilities panel v2 (SIN-94), lifecycle timeline and next-stage blockers (SIN-95),
  repository list at scale (SIN-96), repository and package rows (SIN-97), sign-in and
  error pages (SIN-98), accessibility (SIN-99), test harness (SIN-100). SIN-90, 91, and 100
  come first; the rest build on them.
  SIN-90 to 93 and 96 to 100 shipped in v1.7.0 and v1.8.0, and SIN-97's leftovers, a
  proxy's last upstream error (SIN-120) and PyPI yanked state (SIN-121), in v1.9.0.
- **New views:** search (SIN-101), home (SIN-102), vulnerability overview and CVE page
  (SIN-103), environments (SIN-104), activity (SIN-105), "me" (SIN-106), system page
  (SIN-107), resolution explainer (SIN-108), compare (SIN-109).
- **With a milestone above:** referrers and signature state with SIN-37 and M14 (SIN-110),
  protocol presenters before M15 (SIN-111), webhook deliveries with notifications in
  Sprint 14 (SIN-112), replicas with M13 (SIN-113, shipped in v1.12.0) and admission decisions with M14 (SIN-148, shipped in v1.13.0 with SIN-110),
  printable report and waivers when those are scheduled (SIN-114, ADR 33).
- **One decision, after M12:** whether the browser may ever promote, revoke, or re-scan
  (SIN-115). Until that ADR exists, the gap below stands.

**Known gaps we are not closing yet.** Two deferrals from the v1 scope table will come up in
every comparison with Harbor, and the answer is the same for both: not until an adopter
needs it. The UI is read-only with no administration in the browser, because configuration
as code is the product and a second write path would undo it (ADR 5, ADR 21). Access is per
repository, not per path, because per-path rules move validation onto the request path
(ADR 18).

---

## Testing strategy

| Layer | What | When |
|---|---|---|
| Unit | Pure logic beside the code, no Docker | every `make test` |
| Integration | Real Postgres and MinIO via testcontainers, `integration` tag | `make test-integration`, CI |
| Conformance | Upstream distribution-spec suite | M3 onward, CI |
| Client round-trip | Real `docker`, `pip`, `twine` | each adapter's gate |
| Invariant guards | Named tests for I2, I3, I5 | permanent, never deleted |

The invariant guards deserve their own row because they are the tests most likely to be
removed by someone who does not know why they exist. Each carries a comment pointing at
its ARCHITECTURE.md invariant.

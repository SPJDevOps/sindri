# Operating Sindri

<!-- commands checked by: scripts/deploy-compose-gate.sh -->

## Backup and restore

Sindri keeps state in two places, and a backup needs both. Postgres holds what exists:
repositories, tags, placements, and the lifecycle ledger. The blob store holds the bytes.
Neither is any use without the other.

**Back up Postgres first, then the blobs.** The order decides which kind of mismatch a
restore can have:

- *Bytes without rows* are harmless. Garbage collection removes them eventually.
- *Rows without bytes* are the failure: Sindri lists an artifact it cannot serve.

Taking the dump first means every row in it refers to bytes already written, so the later
copy includes them. Don't run garbage collection between the two steps, because it could
delete a blob the dump still refers to.

On the [Compose deployment](deploy/compose.md):

<!-- ops:backup -->
```bash
docker compose exec -T postgres pg_dump -U sindri -Fc sindri > sindri.dump
docker run --rm -v sindri_blobs:/data:ro -v "$PWD":/backup alpine:3.20 \
  tar czf /backup/blobs.tar.gz -C /data .
```
<!-- /ops:backup -->

To restore, onto the same machine or a new one with the same `compose.yaml`, `sindri.yaml`,
and `.env`:

<!-- ops:restore -->
```bash
docker compose stop sindri
docker compose up -d --wait postgres
docker compose exec -T postgres pg_restore -U sindri -d sindri --clean --if-exists --no-owner < sindri.dump
docker run --rm -v sindri_blobs:/data -v "$PWD":/backup alpine:3.20 \
  tar xzf /backup/blobs.tar.gz -C /data
docker compose up -d --wait sindri
```
<!-- /ops:restore -->

Anything pushed after the backup is gone after a restore. Clients get a "not found" and
push it again.

With managed Postgres or S3, the same order applies with your provider's tools: take the
database snapshot first, then copy the bucket. Bucket versioning protects the bytes
without a copy, as long as old versions outlive your oldest database snapshot.

Back up `.env` or your Secrets separately. The token and passwords are in neither backup.

## Garbage collection and retention

The worker runs inside `serve` and does two different jobs, configured under
[`worker`](configuration.md#worker).

**Retention** is on by default and runs hourly. It discards abandoned uploads after
`retention.uploadMaxIdle` and evicts stale proxy cache entries after
`retention.proxyStaleAfter`. It also deletes recorded admission decisions (every answer
of `GET /api/v1/decisions`, with the caller and the optional `cluster`, `namespace` and
`workload` query parameters; the `environment` and those three are each at most 253
characters of letters, digits, `-`, `_`, `.`, `:` or `/`, or the call is a 400) after `retention.decisions`, 30 days by default. They are
written in batches and lost on a crash; `sindri_decision_records_dropped_total` counts
the records lost to a full buffer or a failed write ([ADR 40](adr/0040-admission-decisions-are-recorded.md)).

**Garbage collection deletes blobs nothing refers to, and is off until you schedule it.**
"Untagged and unpromoted is garbage" is a policy to adopt on purpose, so try it first:

- Run `sindri gc --dry-run` to list what a collection would delete, and check the list.
  Without `--dry-run` the command really deletes.
- Then set `worker.gc.interval` to schedule it.

Blobs seen within `worker.gc.grace` (24 hours by default) are always kept, which protects
uploads in progress.

## Repository names in API paths

A repository in a team namespace has a slash in its name, such as `payments/python`. In a
path under `/api/v1/repositories/`, write the slash as `%2F`, so the name stays one path
segment:

```bash
curl -H "Authorization: Bearer $TOKEN" \
  "localhost:8080/api/v1/repositories/payments%2Fpython/packages"
```

This holds for every route there, the ones below included. A plain slash does not work. A
reverse proxy in front of Sindri must pass `%2F` on without decoding it. Request bodies,
query parameters and client URLs such as `/pypi/payments/python/simple/` take the plain
name.

## Stopping one bad digest

An OCI proxy keeps serving a cached digest after upstream drops it. To stop one digest in
one proxy repository without deleting the repository, an administrator evicts and blocks it:

```bash
curl -X PUT -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"reason":"CVE-2026-0001"}' \
  "localhost:8080/api/v1/repositories/hub/blocked/sha256:..."
```

The digest is unplaced there, its tags and cache entries are removed, and layers no other
image in the repository uses are unplaced with it. The repository then answers 404
(`MANIFEST_UNKNOWN` or `BLOB_UNKNOWN`) for it, by digest or by a tag that resolves to it,
and never fetches it from upstream again. The same digest in another repository is
unaffected. The bytes go at the next collection. `GET .../blocked` lists the blocks with
who set them and why, and `DELETE .../blocked/{digest}` lifts one. In a virtual
repository, a member that blocks a digest counts as a miss, so the walk continues and
another proxy member can still serve the same digest. To stop the image for clients
pulling through a virtual repository, block the digest in every proxy member that can
fetch it.

## Releasing a name or scope claim

A hosted npm or PyPI repository keeps a name's claim after its last file is deleted, so
a name published by mistake still blocks that name, and for npm its whole `@scope`,
through every virtual repository that lists the repository. Deleting the repository
releases the claim, but a repository with promotion events cannot be deleted. An
administrator releases the claim itself:

```bash
curl -X DELETE -H "Authorization: Bearer $TOKEN" \
  "localhost:8080/api/v1/repositories/internal/claims/@types%2Ffoo"   # one name
curl -X DELETE -H "Authorization: Bearer $TOKEN" \
  "localhost:8080/api/v1/repositories/internal/claims/@types"         # a whole npm scope
```

The name is the last path segment, escaped as in a packument URL (`@scope%2Fname`). A
bare `@scope` releases every name in the scope. The answer is 200 with the names released,
who released them, and when, `{"name":"@types","released":["@types/foo"],...}`; an
optional JSON body `{"reason":"..."}` is recorded with it. It is 409 `CLAIM_IN_USE` when
any of the names still has a version: delete the files first, and nothing is released. It
is 404 when the repository holds no such claim, and 400 for a proxy, virtual, or OCI
repository, which hold no claims. Each release is recorded in the
`repository_claim_releases` table. The version numbers you deleted stay retired
(ADR 24), including across a release, so they cannot be published again; only the name is
freed. A name released and published again starts with no live versions but with its
retired numbers still refused.

## When a proxy cannot reach its upstream

A proxy repository's page in the UI shows **Last upstream error** under the cached entry
count and the last successful fetch, for example "12 minutes ago: 503 from
registry-1.docker.io". It also reads "no answer in time from", "TLS handshake with ... failed",
"response from ... was cut short" or "could not reach" when the failure was not a status.
The line appears only while the failure is newer than the last successful fetch, so it
disappears by itself once the upstream answers again.

Sindri keeps one record per proxy: the time, the kind of failure, the status code if there
was one, and the upstream host. It never keeps a URL, a header, or a response body, and it
writes at most once a minute per repository, so an outage does not add load to the database.
Because of that limit, a failure within a minute of the previous recorded one may not show
until the window has passed. Only signs of an unhealthy upstream are recorded: a 5xx, a 429,
a refused credential (401 or 403, when the repository has credentials), a timeout, a failed
connection or TLS handshake, and a body cut short. A 404 is an answer, not a failure, and
other 4xx statuses are what a malformed request earns; neither is recorded. The record is best effort: a failed
write is logged and the request that triggered it is unaffected.

## Yanking a PyPI release

twine has no yank command, so a publisher yanks a release of a hosted PyPI repository
([PEP 592](https://peps.python.org/pep-0592/)) through the management API. It needs the
write role on the repository, the one that publishes:

```bash
curl -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"reason":"leaks a token"}' \
  "localhost:8080/api/v1/repositories/internal/pypi/demo-package/2.0/yank"   # yank
curl -X DELETE -H "Authorization: Bearer $TOKEN" \
  "localhost:8080/api/v1/repositories/internal/pypi/demo-package/2.0/yank"   # un-yank
```

Both answer 204. The version is yanked as a whole, every file of it, and the project name
is normalized as PEP 503 does. The JSON body and its `reason` are optional, and a reason
over 1,024 bytes is a 400. A project or version that does not exist, and a repository that
is not a hosted PyPI repository (npm, OCI, a proxy, a virtual repository), is a 404: a
proxy's yanked state is its upstream's. Yanking again replaces the reason and who yanked,
and keeps the time of the first yank; un-yanking a version that is not yanked is a no-op.

Yanking never deletes bytes, never touches lifecycle state, and is not a lifecycle event:
the version keeps whatever stage it was approved for. The state lives in the nullable
`files.yanked_at`, `yank_reason`, and `yanked_by` columns (migration 00021, additive, so
a rollback to the previous version only stops marking files as yanked). See
[the pip page](clients/pip.md#yanking-a-release) for what clients see.

## Metrics and alerts

`GET /metrics` serves Prometheus metrics with no authentication, so keep it off the public
internet. Sindri's own series:

| Metric | Meaning |
|---|---|
| `sindri_http_requests_total` | Requests by `method`, matched `route`, and `status` |
| `sindri_http_request_duration_seconds` | Request duration by `method` and `route` |
| `sindri_queue_jobs` | Background jobs by `state`: `queued`, `running`, `failed` |
| `sindri_scans_total` | Scan job attempts by `result`: `succeeded`, `failed`, or `skipped` (nothing scannable). Present with value 0 only when scanning is enabled |
| `sindri_scan_duration_seconds` | Duration of scan job attempts, in seconds |
| `sindri_webhook_deliveries_total` | Webhook delivery attempts by `result`: `delivered`, `retried` (it will be tried again), or `failed` (no attempts left, or the receiver refused it for good). Always present |
| `sindri_webhook_delivery_duration_seconds` | Duration of webhook delivery attempts, in seconds |
| `sindri_decision_records_dropped_total` | Admission decision records lost before they were stored: the buffer was full or a write failed. The decisions themselves were answered |
| `sindri_approved_findings` | Approved subjects whose newest Sindri scan lists at least one finding of a `severity` (`CRITICAL`, `HIGH`, `MEDIUM`, `LOW`, `UNKNOWN`, all always present). Present only when scanning is enabled |
| `sindri_instances` | Live serve processes by `mode` (`both`, `api`, `worker`) and `version`, read from the `instances` table. Live means a heartbeat in the last 45 seconds and no clean stop |
| `sindri_instances_mismatched` | 1 when the live instances disagree on version or configuration hash, else 0. A rollout sets it to 1 until the last old pod is gone |
| `sindri_build_info` | The running `version` and `commit`, always 1 |

`sindri_queue_jobs`, `sindri_approved_findings`, `sindri_instances` and
`sindri_instances_mismatched` are read from Postgres at scrape time, so every replica
reports the same numbers. Across replicas, aggregate them with `max()`, never `sum()`:
`sum()` would multiply the value by the number of replicas scraped.

A starting set of alerts, assuming the scrape job is named `sindri`. Tune the thresholds to
your traffic:

<!-- ops:alerts -->
```yaml
groups:
  - name: sindri
    rules:
      - alert: SindriDown
        expr: up{job="sindri"} == 0
        for: 5m
        labels: {severity: critical}
      # The database or the blob store is unreachable. Needs something calling
      # /readyz, which the Compose healthcheck and the chart's probes both do.
      - alert: SindriNotReady
        expr: sum(rate(sindri_http_requests_total{route="/readyz",status="503"}[5m])) > 0
        for: 5m
        labels: {severity: critical}
      # Storage failures during a request surface here as 5xx responses.
      - alert: SindriHighErrorRate
        expr: |
          sum(rate(sindri_http_requests_total{status=~"5.."}[5m]))
            / sum(rate(sindri_http_requests_total[5m])) > 0.05
        for: 10m
        labels: {severity: warning}
      - alert: SindriQueueBacklog
        expr: sindri_queue_jobs{state="queued"} > 100
        for: 30m
        labels: {severity: warning}
      # Failed jobs are kept for 30 days, so alert on new ones.
      - alert: SindriJobsFailed
        expr: delta(sindri_queue_jobs{state="failed"}[1h]) > 0
        labels: {severity: warning}
      # An approved artifact has a CRITICAL finding in its newest scan. Approval is not
      # revoked for you; see "Re-scanning" in the scanning guide.
      - alert: SindriApprovedCriticalFinding
        expr: sindri_approved_findings{severity="CRITICAL"} > 0
        for: 1h
        labels: {severity: warning}
      # Live replicas run different versions or configurations. A rolling update
      # does this for a few minutes; a lasting mismatch is a replica that did not
      # restart, or a Secret rotated for some pods only. The System page lists
      # which. max(), because every replica reports the same database-derived value.
      - alert: SindriInstancesMismatched
        expr: max(sindri_instances_mismatched) == 1
        for: 30m
        labels: {severity: warning}
      # A webhook delivery ran out of attempts, so a receiver missed an event.
      # The delivery log shows which one; an administrator can redeliver it.
      - alert: SindriWebhookDeliveryFailed
        expr: increase(sindri_webhook_deliveries_total{result="failed"}[1h]) > 0
        labels: {severity: warning}
```
<!-- /ops:alerts -->

## Serve modes

By default one `sindri serve` process serves HTTP and runs the background worker. To scale
them apart, for example API replicas behind a Service plus a separate worker Deployment,
choose a mode per process with a flag. The mode is a flag and not a configuration key,
because the configuration file is shared by every replica while the mode belongs to one
process.

| Flag | What the process does |
|---|---|
| none | Serves HTTP and runs the worker lanes (the default). |
| `--api-only` | Serves HTTP and runs no worker lanes and no scanner, even when `worker.enabled` is true. |
| `--worker-only` | Drains the job queue and serves only `/healthz`, `/readyz` and `/metrics`. |

`--api-only` and `--worker-only` exclude each other. `--worker-only` with
`worker.enabled: false` refuses to start. Every mode applies the embedded migrations on
startup.

A worker-only process serves no protocol: `/v2`, `/api/v1`, `/pypi`, `/npm`,
`/huggingface` and the UI answer 404. It does not reconcile the configuration file, at
start or on SIGHUP; the API replicas do that. On SIGHUP it still reloads credentials and
notifications. API-only processes still enqueue scan jobs when scanning is enabled.

**At least one worker is required.** Jobs wait in the queue table while no process runs a
worker. A process runs one when it is started without a flag (or with `--worker-only`) and
`worker.enabled` is true. If no process does, for example because every one runs
`--api-only`, then idle upload sessions and their staged bytes are never expired (that is the `purge_uploads` job), and
garbage collection, retention, scans, re-scans and webhook deliveries all wait too.
Running at least one worker is not optional.

**The `instances` table.** Every process, in every mode, upserts one row every 15 seconds:
an id (host, process id and a random suffix, which prefixes its `jobs.lease_owner`), host,
mode, version, `config_hash`, `started_at` and `last_seen_at`. A clean stop sets
`stopped_at`. `config_hash` is an HMAC-SHA256 over the configuration the process
runs, with secrets resolved, so replicas that differ show different hashes. It is keyed
with a random per-deployment key kept in the `fingerprint_key` table, so the hash cannot
be used to guess a weak secret offline. A relative `storage.path` is hashed as written, so
mounting the file at another directory is not drift. The `purge_uploads` job deletes rows
not seen for 7 days.

The hash covers only what each process loads from its own `sindri.yaml`: the server
sections, plus `repos:` and `lifecycle:` when they are declared there, hashed as the
expanded long form so the short and long spellings hash equal. Manifests applied with
`sindri apply` are reconciled once into Postgres and shared by every replica, so they
cannot drift between replicas and are not part of the hash; in such setups it covers the
server sections only. To compare manifests against the server, use `sindri diff`, which
exits 1 on drift.

The hash describes what is applied, not what the file says. A SIGHUP reload applies
credentials, notifications, `auth.admins` and the repository and lifecycle declarations,
and recomputes the hash. Every other section (`listen`, `publicUrl`, `storage`,
`database`, `log`, `ui`, `worker`, `scanning`, `signatures` and the rest of `auth`) takes
effect only on restart: a reload logs a warning naming it on every SIGHUP and leaves the
hash alone until the process restarts. A secret written as `${VAR}` comes from the
process environment, which a reload cannot change, so a rotated Secret shows as drift
until the pod restarts (a Deployment rollout). Literal values in a mounted file change on
SIGHUP only in the reloadable sections. A worker-only process reconciles nothing, but its
hash still follows the declarations, so API and worker replicas stay comparable.

```sql
SELECT id, mode, version, config_hash, last_seen_at, stopped_at FROM instances ORDER BY started_at;
```

**The Instances table in the UI.** Administrators see the same rows on the System page
(`/ui/system`): id, host, mode, version, a short configuration hash (the whole hash is the
tooltip), start time and last heartbeat. An instance is *live* with a heartbeat in the last
45 seconds, *stale* after that, and *stopped* after a clean stop; rows older than a day are
not listed. Each running job sits under the instance that holds it, matched through the
job's `lease_owner`. The page warns when live instances run mixed versions (expected for
the minutes of a rolling update) and, separately, when they run different configuration
hashes ("config drift"). Stale and stopped rows never count towards either warning. The
same two conditions are the metrics `sindri_instances` and `sindri_instances_mismatched`.

**Assets and pages during a rolling update.** Every UI asset URL carries the build
version, and a binary caches its own forever. A page rendered by an old replica links
assets under the old version, and the request may land on a new one. The new replica
answers with its own copy of the file, marked `Cache-Control: no-store`, instead of a 404,
so the page keeps its styling and the browser does not pin the wrong bytes under the old
URL. A file the binary does not have is still a 404. The htmx fragments the UI loads
("load more" rows and the repository and package filters) are plain server-rendered HTML
for a `GET` of the page's own URL, swapped into a container the page already has. They
carry no state and no script, so a fragment from a newer replica can sit in a page from an
older one; at worst a row looks slightly different until the next load.

## Sizing

No load test has been published yet, so these say what grows rather than giving numbers.
Measure your own deployment against them.

- **Blob storage** grows with unique content: identical layers and files are stored once
  however many repositories hold them. Plan for your published artifacts plus everything
  your proxies cache.
- **Postgres** holds metadata only and stays small compared to the blobs. It grows with
  the number of artifacts and the lifecycle ledger, which is append-only.
  `database.maxConns` defaults to 10.
- **Memory** follows concurrency, more than stored data. Blobs are streamed rather than
  held in memory, but an npm proxy holds each upstream package document in memory while it
  serves it, so a very large package costs more.
- **Temporary space:** npm publishes are spooled to the temp directory while they are
  validated, so allow more than your largest package. The chart's `tmp.sizeLimit` sets
  this on Kubernetes.
- **CPU** goes mostly to hashing, because every uploaded byte is digested.

On the S3 backend, scale out: API replicas share upload sessions through Postgres and the
bucket, and a worker Deployment takes the background jobs off them (see
[Several replicas](deploy/helm.md#several-replicas)). The filesystem backend serves one
process, so with it, scale up.

## Upgrading

See [Upgrading](upgrading.md). Take a backup first.

# 39. Shared upload sessions, split serve modes, and several replicas

- **Status:** Accepted
- **Date:** 2026-12-10
- **Amends:** [ADR 8](0008-staged-uploads-belong-to-the-blobstore.md),
  [ADR 20](0020-queue-table-and-background-worker.md)
- **Relates to:** [ADR 19](0019-garbage-collection-roots-write-intent-and-sweep.md)

## Context

Sindri could not run more than one replica. An OCI chunked upload session lived in
process memory twice: in `cas` (a `sync.Map`) and in the S3 store (the multipart
id, the part ETags and an unflushed buffer). A PATCH that reached another
replica answered `BLOB_UPLOAD_UNKNOWN`. Two more faults showed only with several
replicas: `PurgeUploads` judged another replica's live multipart upload by the
date S3 recorded when it began, and aborted it; and every replica reconciled at
boot with no lock. Everything else per-process is cache (OIDC, the HF keyring,
proxy caches, stateless UI cookies), and the queue already makes periodic jobs
safe on a cluster.

## Decision

- **Sessions are rows.** `upload_sessions` holds the id, repository, actor, size,
  the running SHA-256 state, and the backend's opaque state. A request takes a
  60 second lease (renewed every 20 seconds while the body streams, with a cancel
  cause if the renewal finds it gone), resumes the upload from the row, appends,
  suspends, and saves. The save is fenced by the lease token and clears it.
- **No re-hash at commit.** The hash state is saved with the session, so the
  replica that commits hashed nothing it did not receive. The saved state is
  trusted because only the server writes it. To keep a stale writer from
  breaking that, every body read fails once the request's context is cancelled,
  and commit refuses an upload whose staged length differs from the length it
  hashed (`ErrStagedBytesChanged`).
- **Storage suspends and resumes.** `SuspendUpload` returns an opaque, versioned
  state; `ResumeUpload` discards bytes beyond it. On S3 a remainder under the
  minimum part size is kept in `staging/<id>.tail.<gen>`, read back lazily, and a
  commit from the tail alone is a server-side copy. The previous generation is
  deleted by the resume after the one that saved its replacement. The filesystem
  records the size and truncates. Resume of an upload that was aborted, committed
  or purged is `ErrUploadNotFound`.
- **A session is bound to its repository and actor.** Any other caller gets 404
  `BLOB_UPLOAD_UNKNOWN`, as for an id that never existed: an upload id is not a
  capability (I2). A busy session, or a chunk that does not start at the end, is
  416 with the current `Range`.
- **Expiry is a job.** `purge_uploads` expires idle sessions (skipping leased
  ones; a session whose abort fails keeps its lease so it cannot stall the pass),
  then snapshots the live ids, then runs `PurgeUploads(min(cutoff, now-24h), live)`.
  The 24 hour floor makes a session opened between snapshot and purge too young
  to judge. ADR 20's in-process expiry exception is gone.
- **Reconcile serialises** on `pg_advisory_xact_lock(hashtext('sindri.reconcile'))`,
  the first statement of its transaction.
- **S3 only is supported for several replicas.** Sessions are in the database on
  every backend, but the filesystem backend shares one mutable file per upload,
  so it is not a multi-replica backend.
- **Split serve modes are a flag**, not configuration: `serve --api-only` and
  `serve --worker-only` (SIN-133). The mode is per process while the config file is
  shared by every replica, so a key in the file would be the wrong place for it.
  Each process records itself in an `instances` table (migration 00029) with a
  heartbeat, its mode, version, and a fingerprint of its loaded configuration, so
  drift between replicas is visible. Its id prefixes the job lease owners. The
  fingerprint is an HMAC-SHA256 keyed by a random per-deployment key in the
  database (`fingerprint_key`, written once with `ON CONFLICT DO NOTHING` and read
  back), so a hash an admin page shows cannot be used to guess a weak secret offline.
  It covers only what the process loads from its own `sindri.yaml` (manifests
  applied with `sindri apply` live in Postgres, shared by all replicas; `sindri diff`
  compares those). It covers what a reload applied, not the file: restart-only sections keep their
  booted values until a restart.

## Rejected

- **Sticky sessions.** Load balancers, Ingress controllers and rollouts break
  them, and a lost pod loses every push it held.
- **Re-hashing the staged bytes at commit.** Reads a multi-gigabyte layer back
  through one process, which is what server-side copy exists to avoid.
- **Leader election.** The queue's `SKIP LOCKED` leases already make jobs safe.
- **Advisory locks for jobs.** They die with a connection and leave no record
  (ADR 20 rejected them for the same reason).
- **A `FOR UPDATE` held for a whole PATCH.** A transaction open for the length of
  a multi-gigabyte upload, and a lock a client disconnect cannot release.
- **A version column alone.** Detects a conflict after the bytes are staged; the
  lease stops the second writer before it starts.
- **The tail in `bytea`.** Rewrites up to a part of data into a hot row on every
  PATCH.
- **Redis.** A second stateful dependency for state Postgres holds.
- **The mode as a config key.** It differs per process, not per deployment.

## Consequences

- Each PATCH costs one lease claim, one save, and on S3 up to a tail read and write.
- A session opened by a pre-upgrade binary is unknown to the new one, and a
  v1.11 worker that claims `purge_uploads` during a rolling upgrade runs the old
  purge, which has no live set and no age floor and can abort a v1.12 push in
  flight. Chunked pushes in flight during the upgrade may need one retry
  (`docs/upgrading.md`); the old binary cannot be fixed from here.
- The filesystem backend is for one server. Within a process, operations on one
  upload are serialised per id, a resume or commit waits for a write still in
  flight (honouring its context), and cas compares the hashed length with the
  length the store holds on resume, suspend and commit. Another process over the
  same directory is not covered: a stale writer there holds an open handle on a
  file that a rename keeps the inode of, so it could write into a committed
  blob. That is why S3 is the only backend supported for several replicas.

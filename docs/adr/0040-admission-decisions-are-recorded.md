# 40. Admission decisions are recorded, and the webhook that asks for them

- **Status:** Accepted (the decision log and the admission webhook)
- **Date:** 2026-12-11
- **Relates to:** [ADR 16](0016-lifecycle-gates-and-evidence-in-v1.md),
  [ADR 18](0018-authentication-and-rbac-in-v1.md),
  [ADR 20](0020-queue-table-and-background-worker.md),
  [ADR 36](0036-signature-verification.md),
  [ADR 39](0039-shared-upload-sessions-split-serve-modes-and-several-replicas.md)

## Context

`GET /api/v1/decisions` answers "is exactly this digest approved for this
environment?" for CI and, from M14, for a Kubernetes admission webhook. The answer
is computed from the ledger and forgotten. An operator cannot ask what was refused
in a cluster yesterday, or which workload asked about a digest that was later
revoked. The Decisions view and the webhook's audit story both need the answers
kept. The endpoint is on the deployment hot path, so keeping them must not make it
slower or less available.

## Decision

- **Every answered decision is recorded**, whoever asked: CI and the webhook alike.
  A record is `at`, `digest`, `environment`, `decision`, `reason`, the caller's
  `subject`, and the optional `cluster`, `namespace` and `workload` the caller
  named in query parameters. The parameters are validated (at most 253 characters
  of letters, digits and `-_.:/`) and never change the answer. A request that is an
  error (malformed digest, bad parameter, database failure) records nothing.
- **Storage is `admission_decisions`** (migration 00030): append-only, indexed on
  `(digest, at DESC)` and `(at DESC)`. It is observation. The answer is always
  computed from `lifecycle_current`, never read back from the log.
- **`lifecycle.Service.Decide` hands the record to a `DecisionRecorder`** after it
  has computed the answer. `lifecycle` defines the interface and the buffered
  implementation, so the dependency still points inward; the API passes the
  caller's identity in as a parameter, because `lifecycle` does not know about
  requests.
- **The recorder is a bounded channel and one goroutine.** The goroutine writes
  with `CopyFrom` every second or every 200 records. When the buffer (4096) is
  full, the record is dropped and `sindri_decision_records_dropped_total` counts
  it; a batch whose write fails is dropped and counted the same way. The decision
  is never blocked or failed by its own log. The buffer is lost on a crash.
- **That buffer is a sanctioned per-process cache under ADR 39's rule**: it holds
  observation, not state another replica must see, and a decision's correctness
  never depends on it. Every serve mode runs the recorder; a worker-only process
  answers no decision, so its recorder stays idle. It is flushed on shutdown,
  before the database pool closes, with a write context that outlives the
  cancelled serve context.
- **Retention is a step of `purge_uploads`**: rows older than
  `worker.retention.decisions` (default 30 days, at least 1 hour) are deleted. It
  is a server-level setting because it is storage the operator pays for, not
  repository policy. A failing step is joined with the others, as in ADR 39.
- **One refusal sentence.** `lifecycle.RefusalMessage` turns a decision into the
  sentence the webhook, the UI and the docs show, so the three never word it
  differently.

## Webhook

SIN-40 ships the caller the log was built for: `sindri admission`, a Kubernetes
admission webhook. It is the second half of this decision.

- **A separate mode of the same binary.** `sindri admission` is a subcommand with its own
  `admission:` configuration section (server-level, no manifest form), run as its own
  Deployment by the chart's `admission.enabled`. It holds a read machine token, asks Sindri
  over HTTP, and imports only `internal/model` from the rest of the module, so the
  dependency still points inward.
- **Two webhooks, mutate then validate.** Mutate pins: each image of a container, init
  container, ephemeral container and image volume whose host is one of
  `admission.registries` and whose reference has a tag but no digest is resolved with a
  `HEAD` on the manifest and rewritten to `host/path@sha256:...`. Validate decides: every
  image must come from Sindri, be pinned, and be approved for the namespace's environment
  by `GET /api/v1/decisions`, sent with the cluster, namespace and workload so the log
  says where the question came from. It asks about every image, lists every refused one in
  the words of `lifecycle.RefusalMessage`, and stops early only when Sindri cannot answer.
- **Mutate to pin.** The decision is about a digest, and the kubelet pulls what the pod
  says. If the pod said a tag, the tag could move between the check and the pull.
- **The environment is the namespace's label**, `sindri.dev/environment` by default,
  read from the Kubernetes API on every request. A namespace without it is not governed:
  the webhooks' `namespaceSelector` keeps it away, and the handler allows it without
  asking Sindri if it arrives anyway. The release's own namespace and `kube-system` are
  never selected, so the webhook's pods can start when it is down.
- **Foreign registries are refused** in a governed namespace. An image from another host
  has no decision to ask about, so allowing it would make the approval meaningless.
- **Which operations.** `pods` CREATE and UPDATE, and `pods/ephemeralcontainers`
  UPDATE. On a pod UPDATE only images that are new or changed against the old pod are
  pinned and decided, so a metadata-only update passes even when Sindri is down. On an
  ephemeral-containers update only the ephemeral containers are decided.
- **`failurePolicy: Fail`**, as ADR 16 requires of anything that gates a deployment: with
  no admission pod answering, a pod cannot be created in a governed namespace. Any error
  reaching Sindri or the Kubernetes API is a refusal that says what failed, never an
  allow. The chart runs two replicas and a PodDisruptionBudget for that reason.
- **`sideEffects: None`.** The decision log is observation held by Sindri, not cluster
  state, and a dry run is decided and recorded like any other request. The API server may
  therefore send dry runs to the webhook.
- **The Kubernetes types are `k8s.io/api`.** `admission/v1` and `core/v1` carry the
  AdmissionReview and the pod, so no JSON of theirs is hand-written. `client-go` is not
  imported.

## Known limit

Unless the operator turns on caller authentication (below), the webhook's TLS listener
does not authenticate its caller: it asks for no client certificate. Anyone in the
cluster who can reach the admission Service can send it AdmissionReviews. That lets them
learn the digest behind a tag, within the read token's scope, and write misleading
cluster, namespace and workload values into the decision log. It cannot change any
decision the API server makes, because the API server alone acts on the answer. The
remedies are a namespace-scoped read token where the images live in one namespace, a
NetworkPolicy that limits ingress to the admission pods, and, where the API server's
files can be set, the client certificate check below; the guide recommends all three.

## Caller authentication

An operator can set `admission.tls.clientCAFile`, and optionally
`admission.tls.clientNames`. It is off by default, and with it off nothing about the
webhook changes (SIN-156).

- **Optional.** The API server can present a client certificate to a webhook only through
  an admission configuration file and a kubeconfig, which managed clusters (EKS, GKE, AKS)
  do not let an operator write. A required setting would exclude them.
- **The handler verifies, not the TLS layer.** The listener uses `RequestClientCert`
  and no `ClientCAs`. Each `/mutate` and `/validate` request verifies the leaf and the
  client's intermediates against the current CA pool, then checks the names, before the
  body is read. The handshake still proves the caller holds the certificate's key. Three
  reasons the check is not left to the handshake. Kubelet probes of `/healthz` present no
  certificate, and the probes must keep passing. A CA removed from the file must stop
  connections that are already open, and sessions that were resumed, so the check cannot
  happen only once per connection. A wrong certificate gets a readable 403 and a
  `result="unauthenticated"` count, not a TLS alert that the API server reports as a
  connection failure.
- **A refusal is a plain 403, not an AdmissionReview.** A non-200 makes the API server
  apply the webhook's `failurePolicy`, which is `Fail`. The body says that a client
  certificate from the configured CA is needed and does not say which names are
  accepted. The reason and the remote address go to the log as a Warn, never the body.
  Nothing reaches Sindri, so no decision is recorded.
- **Names.** A leaf passes when its common name or one of its DNS names equals a
  configured name, exactly and without wildcards. An empty common name never matches.
  Set names whenever the CA signs more than the API server's certificate, such as the
  cluster CA, which signs every kubelet certificate.
- **The CA file is read strictly and reloaded.** Every PEM block must be a certificate
  that parses, at least one is required, and trailing text is an error, because
  `AppendCertsFromPEM` skips what it cannot read and a CA file that trusts something
  other than its author meant is not a thing to start with. Start fails on an unusable
  file. On a later change that is unusable, or when the file goes missing, the old pool
  stays and a Warn is logged, because a kept CA is still trusted and the operator needs
  to see it.

## Read side

The decisions view (`/ui/decisions`, and the Deployments section of the artifact page)
reads `decisions` through the same scoping rules as everything else in the UI.

1. **Scope by placement at read time.** A non-admin sees a decision only when its
   digest is placed in a repository they may read: files, tags, `repository_blobs` and
   hosted Hugging Face manifests, as `CheckPlacement` does. Admins see every row,
   including digests placed nowhere. Rejected: a repository column on each decision,
   because the decision endpoint knows no repository and a digest may be placed in many.
2. **Callers are scoped tighter.** Subject, cluster, namespace and workload show only to
   a reader who can read every repository that places the digest now and every one that
   placed it when the decision was made; otherwise the caller reads "a cluster" or "CI".
   Deduplication puts a shared digest, such as a base image, in several tenants'
   repositories, and one team must not learn another's deployment topology. Rejected:
   showing every caller (leaks topology across tenants), and hiding callers from all
   non-admins (makes "where is this running" admin-only).
3. **`placed_in uuid[]`** (migration 00031, nullable) records the repositories placing the
   digest when the decision was made. The async recorder fills it at flush time with one
   query per batch, off the decision path. If the lookup fails it writes NULL and logs a
   warning. NULL or empty hides the caller from non-admins (fail closed), so rows from
   before 00031 always hide it. v1.13.0 is unreleased, so only development databases
   are affected.
4. **Each page scans at most 5,000 matching rows** (`decisionScanLimit`), which bounds
   the cost of collapsing runs. A single run longer than that is shown in parts.
5. **An unknown environment is caller-supplied text, so it is validated and not shown.**
   `GET /api/v1/decisions` rejects an `environment` that is not at most 253 characters of
   letters, digits, `-`, `_`, `.`, `:` or `/`. A run for an unknown environment shows
   "an unknown environment" to a reader the caller is hidden from. The artifact page's
   refusal summary reads the digest's newest 5,000 decisions in at most 20 groups, and
   collapses every `unknown_environment` refusal into one group with that label, for
   admins too; the real strings are on `/ui/decisions`.

## Rejected

- **A route on `serve` for the API server to call.** It would be a route with no
  Sindri credential, since the API server sends none, which security rule 7 forbids.
  A separate process holds a machine token and takes no part in the registry's own
  authorization.
- **Denying an unpinned image instead of pinning it.** Every Deployment written with a
  tag would be refused, which makes the webhook unusable.
- **Resolving the tag without rewriting it.** The tag can move between the check and
  the kubelet's pull, so the digest approved would not be the digest run.
- **`failurePolicy: Ignore`.** An outage would become a way around the gate.
- **An informer or `client-go` for namespace labels.** More weight than one `GET` per
  review, and a cache that delays a relabel: moving a namespace to `prod` must take
  effect at once.
- **`VerifyClientCertIfGiven` in the TLS layer.** It lets a call with no certificate
  through, so it would have to be paired with a check in the handler anyway, and a CA
  removed from the file would not stop open connections.
- **`RequireAndVerifyClientCert`.** It refuses the kubelet's `/healthz` probes, which
  carry no certificate, so the pods would never become Ready.
- **TokenReview, or a bearer token in the API server's kubeconfig.** Both need the same
  API server access as a client certificate, a kubeconfig the operator cannot write on a
  managed cluster, and a second mechanism to keep alongside the certificate. One
  mechanism is enough.
- **A separate listener or port for probes.** Not needed: the per-request check leaves
  `/healthz` open without one.
- **Hand-rolled AdmissionReview JSON.** The types exist, and a mistake in this
  JSON is a hole in the gate.

- **A synchronous insert on the hot path.** Puts a write, and a failure mode, in
  front of every deployment, and a slow Postgres would slow admission. The point
  of a decision endpoint that fails closed is that it stays fast.
- **Going through the `jobs` queue table.** One row per decision to record a
  decision is a second write on the same hot path, and the queue's retries, leases
  and history are the wrong shape for an append-only log.
- **Recording only denials, or only the webhook's calls.** CI's approvals are
  part of "who asked about this digest", and a log that omits half the callers
  cannot answer it.
- **A durable buffer (a file, or a spool table).** More machinery for
  a log whose loss on a crash costs a few seconds of observation, and which the
  drop counter already makes visible.
- **Blocking when the buffer is full.** Trades the log's completeness for the
  decision's latency, the wrong way round.

## Consequences

- A crash or a full buffer loses decisions silently except for the counter. An
  alert on `sindri_decision_records_dropped_total` is the operator's check; the log
  is not an audit trail of record, and the ledger (`lifecycle_events`) remains one.
- Subjects are recorded as they came from the token, so the table holds user
  names; retention bounds how long.
- The table grows with admission traffic. At the default 30 days a cluster that
  asks ten times a second keeps about 26 million rows, which the two indexes and
  the hourly purge handle; retention is the knob.

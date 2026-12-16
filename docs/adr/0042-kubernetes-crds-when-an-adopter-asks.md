# 42. Kubernetes CRDs are accepted, open source, and built when an adopter asks

- **Status:** Accepted, not built
- **Date:** 2026-12-16
- **Relates to:** [ADR 5](0005-configuration-as-code.md),
  [ADR 7](0007-config-surface-short-and-long-form.md),
  [ADR 17](0017-config-kinds-namespaces-and-reconciliation.md),
  [ADR 33](0033-open-source-boundary-and-cncf.md),
  [ADR 40](0040-admission-decisions-are-recorded.md)

## Context

Sindri's long-form manifests look like Kubernetes objects and are not. They have a `kind`,
`metadata` and `spec`, but no `apiVersion`, and no cluster knows the kinds. `kubectl apply`
rejects them, and Argo CD can neither compare them with what runs nor show their health.

A GitOps user has two routes today: the short form in the Helm chart's `config:` values, or
the long form applied by a Job that runs `sindri apply`. Both work. Neither is native: a
repository that failed to apply shows up as a failed Job, not as an unhealthy repository.

The question is whether `Repository`, `OrgPolicy` and `Lifecycle` should also exist as custom
resources, and what they would mean if they did. The answers below are fixed now because
some of them, ownership and deletion above all, are hard to change once people rely on them.

## Decision

1. **Yes in principle, and not yet.** Nobody outside the project has asked for CRDs, and a
   published CRD is an API to keep compatible for years. The work starts when an adopter
   says that neither existing route serves them, and why.

2. **It is open source.** It is another way to drive configuration as code, which ADR 33
   lists among what stays open.

3. **An optional `sindri controller` mode in the same binary**, run as its own Deployment,
   as `sindri admission` is. It watches the objects and calls the Sindri API with an admin
   machine token. It has no database access. `serve` still never talks to the Kubernetes
   API, and an installation without the controller is unchanged. The in-cluster agent
   discussed for later, which would report what runs where, is a separate question. This
   record neither needs it nor rules it out.

4. **The same reconciler, a third source.** Objects are turned into the manifests the loader
   already produces and sent to the existing endpoint, so there is no second
   validator. That endpoint records `apply` for every caller today, so it has to learn to take
   the source. Rows record the source `kubernetes`, beside `file` and `apply`, and the name
   of the cluster. Each source refuses the others' rows (`MANAGED_ELSEWHERE`), and so does
   one cluster another's. Reusing `apply` was rejected: a CI job with `--prune` and a
   controller would each delete what the other created. The source guards against
   accidents. It is not an authorization check; the token is.

5. **Kubernetes namespaces are mapped explicitly, never by matching names.** A cluster-scoped
   object, written by the platform team, says that objects in the Kubernetes namespace
   `team-a` belong to the Sindri namespace `payments`. An object in an unmapped namespace is
   not applied, and says so in its status. With matching names, anyone who may create a
   Kubernetes namespace called `payments` could change the payments team's repositories.
   `Repository` is a namespaced kind. `OrgPolicy`, `Lifecycle` and organisation-level
   repositories are cluster-scoped.

6. **Kubernetes RBAC decides who, the mapping decides where.** The controller sees an object,
   not the person who wrote it, so the groups in `OrgPolicy.namespaces` cannot be checked on
   this route. Kubernetes RBAC on the kind replaces them. The controller applies each mapped
   namespace with a token scoped to that namespace, never with one organisation-wide token, so a team's object still cannot touch a
   `locked` repository or another team's. The documentation has to say that write access to
   the kind in a mapped namespace is administration of that Sindri namespace.

7. **Deleting an object does not delete the repository.** By default the repository stays and
   is reported as orphaned, the same rule as leaving a line out of a manifest (ADR 17). An
   object may opt in to deletion in its spec. Only then does it carry a finalizer, so
   that removing the controller does not leave ordinary objects stuck. A repository with
   ledger history is still refused (`HAS_HISTORY`). The object then stays, its status says
   why, and switching the opt-in off releases it.

8. **Status is conditions.** `Ready` says whether the last apply succeeded, with the error
   Sindri gave. `Drifted` says that the server differed from the object before it was put
   back. An orphan has no object of its own left to report on, so `Orphaned` is a condition
   on the namespace mapping, naming the repositories.

9. **Environment references are not expanded in objects.** The file loader replaces
   `${NAME}` from its process environment. In the controller that would let anyone who can
   write an object read the controller's environment, its token included. An object with
   such a reference is refused.

## Consequences

- Until this is built, the two existing routes are the supported ones, and the manifests
  stay files that `kubectl` does not accept.
- An adopter who asks gets a design to comment on, not a blank page. If their need
  contradicts a point above, a new record amends this one.
- When it is built, the long form gains a third spelling. The golden tests that hold the
  short and long forms together must then cover objects too, and the CRD schema should be
  generated from the same types, not written by hand.
- Helm installs the CRDs in a chart's `crds/` directory but never upgrades them. How the
  schema is upgraded has to be settled before the first release that carries one.
- A repository cannot move from one route to another without being deleted and re-created,
  or having its `source` edited by hand, as ADR 17 already says of the two routes. Adopters
  who wait for CRDs will meet this, so a supported handover should be part of that work.

## Rejected

- **Building it now.** It would be a guess at what users need, with a compatibility promise
  attached, and the two existing routes cover the known cases.
- **Never building it.** Teams that run everything through Argo CD or Flux expect health and
  diffs per object, and a Job cannot give them that.
- **A Crossplane provider.** It asks every user to run Crossplane to manage a registry, and it
  would be a second code base to release. Someone else can still write one on the public API.
- **Sindri watching a git repository itself.** It would need git credentials, polling or
  webhooks, and an answer for every git host, inside the server. Argo CD, Flux and CI already
  do this well.
- **Letting `serve` watch the objects.** Every server would need Kubernetes permissions, and
  the server would behave differently in a cluster than under Compose.
- **A separate program or repository for the controller.** It would have its own version, image
  and signatures to keep in step with the server. One binary with another mode already works
  for admission.
- **A paid controller.** Configuration as code is open, and charging for the Kubernetes
  spelling of it would break the spirit of ADR 33.

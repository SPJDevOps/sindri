# Kubernetes admission

<!-- commands checked by: scripts/admission-gate.sh -->

Sindri can keep a cluster from running an image it has not approved. The admission webhook
sits in front of pod creation. It pins each image tag to the digest Sindri holds, then asks
Sindri whether that digest is approved for the environment the namespace names. If the
answer is no, the pod is refused and the sentence says why.

This needs chart 1.13.0 or later, the [lifecycle stages](configuration.md#lifecycle) your
environments are named after, and an image in a hosted repository that you have promoted.
Read [Kubernetes with Helm](deploy/helm.md) first: the commands below add to its install.

## How it decides

A namespace is **governed** when it carries the label `sindri.dev/environment`, and the
label's value is the environment, a stage of your lifecycle such as `prod`. Pods in a
namespace without the label are never decided about.

For a pod in a governed namespace, two webhooks run in turn:

1. **Mutate pins.** An image from Sindri that names a tag, such as
   `registry.example.com/shop/api:1.4`, is rewritten to
   `registry.example.com/shop/api@sha256:...`. The kubelet then pulls the digest that was
   checked, and a tag that moves later changes nothing. An image that already has a digest
   is left alone. A tag Sindri does not have is refused.
2. **Validate decides.** Every image must come from Sindri, must be pinned, and must be
   approved for the namespace's environment. An image from any other registry is refused:
   Sindri has no decision to give about it.

The webhooks cover `pods` on create and update, and `pods/ephemeralcontainers` on update.
They look at containers, init containers, ephemeral containers, and image volumes. On a pod
update, only an image that is new or changed against the old pod is pinned and decided, so
an update to labels or annotations passes even while Sindri is down. On an
ephemeral-containers update, only the ephemeral containers are decided.

Each answer is recorded in Sindri's decision log with the cluster, namespace, and workload
that asked ([ADR 40](adr/0040-admission-decisions-are-recorded.md)).

## Issue a read token

The webhook holds a machine token that can read. Issue it as an administrator, and keep it
in a Secret in Sindri's namespace. The block needs `curl`, `jq` and `kubectl`. Export `SINDRI_URL` (the address you reach
Sindri at) and `SINDRI_TOKEN` (the administrator token) first:

<!-- helm:admission-token -->
```bash
curl -fsS -X POST -H "Authorization: Bearer $SINDRI_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"name":"admission","role":"read"}' \
  "$SINDRI_URL/api/v1/tokens" | jq -j .token > admission-token
kubectl -n sindri create secret generic sindri-admission-token \
  --from-file=token=admission-token
rm admission-token
```
<!-- /helm:admission-token -->

If your images live in one repository namespace, scope the token to it by adding
`"namespace":"<name>"` to the request. A leaked token then reads less.

## Turn it on

Save this as `admission.yaml`. The `lifecycle` and `repos` entries are an example: use your
own stages and repositories. `registries` lists the hosts your pods use to name Sindri. The
webhook reaches Sindri through its Service, so the two differ, and without `registries` the
webhook would treat your pods' images as foreign.

<!-- helm:admission-values -->
```yaml
config:
  lifecycle:
    stages: [dev, prod]
  repos:
    shop: {protocol: oci}
admission:
  enabled: true
  cluster: prod-eu
  registries: [registry.example.com]
  tokenSecret:
    name: sindri-admission-token
```
<!-- /helm:admission-values -->

Add it to the install or upgrade command from the Helm page:

<!-- helm:admission-install -->
```bash
helm upgrade sindri oci://ghcr.io/spjdevops/charts/sindri --version 1.13.0 \
  --namespace sindri --values values.yaml --values admission.yaml \
  --wait --timeout 5m
```
<!-- /helm:admission-install -->

That adds a second Deployment of two pods running `sindri admission`, a Service, a
PodDisruptionBudget, and the two webhook configurations. The chart makes its own CA and
serving certificate, valid for ten years, and keeps them across upgrades by looking up
its own Secret. A pipeline that renders with `helm template`, such as Argo CD, has no
cluster to look up, so it makes a new CA on every sync, and each sync leaves a window in
which governed pods are refused, so use cert-manager there. For cert-manager, set `admission.certManager.enabled` and
`admission.certManager.issuerRef.name`; the webhooks then take their CA from cert-manager
through the `cert-manager.io/inject-ca-from` annotation. Every key is listed in the chart's
README and in the [configuration reference](configuration.md#admission).

## Govern a namespace

Label the namespace with its environment:

<!-- helm:admission-label -->
```bash
kubectl create namespace shop
kubectl label namespace shop sindri.dev/environment=prod
```
<!-- /helm:admission-label -->

The webhook reads the label on every request, so relabelling takes effect at once. Sindri's
own namespace and `kube-system` are never governed, even if labelled, so that the webhook's
own pods can start when it is down.

To keep a namespace out of it, leave the label off. That is how you exclude one.

## A refusal

Apply a Deployment that names an image by tag. The image has been pushed to Sindri, and
not yet promoted to `prod`:

<!-- helm:admission-deployment -->
```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  namespace: shop
spec:
  replicas: 1
  selector:
    matchLabels: {app: api}
  template:
    metadata:
      labels: {app: api}
    spec:
      containers:
        - name: api
          image: registry.example.com/shop/api:1
          command: [sleep, "3600"]
```
<!-- /helm:admission-deployment -->

The Deployment is created, because the API server checks pods and not Deployments. Its
ReplicaSet cannot create the pod, and says why:

<!-- helm:admission-events -->
```bash
kubectl -n shop describe replicaset -l app=api | grep 'Error creating'
```
<!-- /helm:admission-events -->

```text
Warning  FailedCreate  ...  replicaset-controller  Error creating: admission webhook "validate.admission.sindri.dev" denied the request: registry.example.com/shop/api@sha256:...: sha256:... is not approved for prod
```

The image is shown pinned, and the digest is the one the tag pointed at. A pod created directly with
`kubectl apply` gets the same sentence in the error. When several images are refused, one
apply lists them all, separated by `;`.

## Promote, and it runs

Promote the digest into the environment, as a person or your pipeline does. `$DIGEST` is the
digest of the image:

<!-- helm:admission-promote -->
```bash
curl -fsS -X POST -H "Authorization: Bearer $SINDRI_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"repository":"shop","stage":"prod","reason":"released"}' \
  "$SINDRI_URL/api/v1/subjects/$DIGEST/promote"
```
<!-- /helm:admission-promote -->

The ReplicaSet retries on its own, with a growing delay. A new rollout asks again at once, and
when the pod starts, its image is pinned:

<!-- helm:admission-pinned -->
```bash
kubectl -n shop rollout restart deployment/api
kubectl -n shop rollout status deployment/api --timeout=120s
kubectl -n shop get pod -l app=api \
  -o jsonpath='{.items[0].spec.containers[0].image}{"\n"}'
```
<!-- /helm:admission-pinned -->

```text
registry.example.com/shop/api@sha256:...
```

Revoking the digest changes the answer for new pods at once. Pods already running are not
touched, because admission happens at creation.

## Other registries

In a governed namespace an image from any other host is refused:

```text
alpine:3.20 is not from Sindri; namespace shop accepts only images from registry.example.com
```

Mirror the image into Sindri and promote it, or use a namespace that is not governed.

## Failing closed

Both webhooks use `failurePolicy: Fail`. If Sindri cannot be reached, answers an error, or
gives an answer the webhook cannot read, the pod is refused, and the sentence says what
failed, for example `Sindri could not be reached to pin ...`. If no admission pod answers
at all, the API server refuses pods in governed namespaces. That is the point of the gate,
and it is why the chart runs two pods with a PodDisruptionBudget and spreads them across
nodes. Keep the release's namespace unlabelled, so you can always repair it.

## See decisions in the UI

Every answer the decision endpoint gives, to the webhook or to CI, is recorded. The
Decisions page (`/ui/decisions`) lists them newest first, with filters for the decision,
the environment and the digest. A run of identical answers collapses into one row with a
count (for example `x12`), and "Load more" fetches older rows. A refusal is red and reads as
the same sentence the cluster's event carries.

The artifact page has a Deployments section. It lists each cluster whose latest answer
approved the digest ("admitted to prod-eu for prod, last asked ..."), the refusals counted
today with their sentence, and a link to every decision about that digest.

A reader sees a decision only when its digest is placed in a repository they may read;
administrators see every row. The caller (subject, cluster, namespace, workload) is shown
only to a reader who may read every repository that places the digest now and every one that
placed it when the decision was made, because a shared base image sits in several teams'
repositories and one team must not learn another's cluster or workload names. Everyone else
sees "a cluster" or "CI". Rows recorded before migration 00031 always hide their caller from
non-administrators. Rows are kept for `worker.retention.decisions` (30 days by default).

## Harden it

The webhook's TLS listener does not ask its caller for a certificate. Anyone in the cluster
who can reach the admission Service can send it reviews. They can learn the digest behind a
tag, within the token's scope, and write misleading cluster, namespace, and workload values
into the decision log. They cannot change what the API server decides. Two things close
most of the gap:

- A **namespace-scoped read token**, as above, when your images live in one namespace.
- A **NetworkPolicy** that limits ingress to the admission pods to the API server's
  addresses. Which addresses those are depends on your cluster, so Sindri does not guess
  them.
- **Know where the boundary is.** The namespace label is what governs a namespace.
  Whoever can `patch` or `update` namespaces can remove the label and un-govern one, so
  restrict that right. Whoever can create pods in the release namespace or in
  `kube-system` runs images unchecked, by design, so the webhook never waits on itself. Treat
  both as outside the gate.

## Metrics

The admission pods serve `/metrics` on port 9090, inside the cluster only.

| Metric | Meaning |
|---|---|
| `sindri_admission_reviews_total{webhook,result}` | Reviews answered. `webhook` is `mutate` or `validate`, `result` is `allowed`, `denied`, or `error`. |
| `sindri_admission_review_duration_seconds{webhook}` | How long a review took. |
| `sindri_admission_upstream_errors_total{target}` | Failures to get an answer from `sindri` or `kubernetes`. |

Alert on `error` results and on upstream errors: each one is a pod that was refused because
something failed, not because policy said no.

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

## Authenticate the API server

By default the webhook answers any caller that can reach it. The chart can make it accept
only the Kubernetes API server. The API server then presents a client certificate on each
call, and the webhook refuses everything else with a 403 before it reads the request. That
closes the gap described under [Harden it](#harden-it): another pod in the cluster can no
longer send it reviews.

This needs chart 1.14.0 or later and access to the API server's flags and files, so it is
for clusters you run yourself (kubeadm, kind, k3s, and similar). **Do the steps in this
order.** The API server must present the certificate first. If you set the chart value
before that, the API server presents nothing, the webhook refuses it, and every pod in a
governed namespace is refused until you take the value off again.

Make a CA and a client certificate for the API server. The CA is only for this; the
certificate's common name is the name the webhook will accept. The block works with
OpenSSL 3 and with the LibreSSL that macOS ships.

<!-- helm:admission-client-pki -->
```bash
openssl genrsa -out client-ca.key 2048
openssl req -x509 -new -key client-ca.key -days 3650 \
  -subj "/CN=sindri-admission-client-ca" -out client-ca.crt
openssl genrsa -out client.key 2048
openssl req -new -key client.key -subj "/CN=kube-apiserver-sindri" -out client.csr
printf 'extendedKeyUsage = clientAuth\n' > client.ext
openssl x509 -req -in client.csr -CA client-ca.crt -CAkey client-ca.key -CAcreateserial \
  -days 365 -extfile client.ext -out client.crt
chmod 600 client-ca.key client.key
```
<!-- /helm:admission-client-pki -->

Keep `client-ca.key` off the cluster: whoever holds it can make a certificate the webhook
accepts. You need it again only to renew the certificate.

Tell the API server to use the certificate. Its admission configuration points to a
kubeconfig, and the kubeconfig's user is named after the webhook's Service, in the form
`<service>.<namespace>.svc`, with no port because the Service listens on 443. The
API server sends this certificate only to that Service, so no other webhook ever sees it.
Write both files:

<!-- helm:admission-client-config -->
```bash
cat > admission-config.yaml <<'YAML'
apiVersion: apiserver.config.k8s.io/v1
kind: AdmissionConfiguration
plugins:
  - name: MutatingAdmissionWebhook
    configuration:
      apiVersion: apiserver.config.k8s.io/v1
      kind: WebhookAdmissionConfiguration
      kubeConfigFile: /etc/kubernetes/sindri-admission/kubeconfig.yaml
  - name: ValidatingAdmissionWebhook
    configuration:
      apiVersion: apiserver.config.k8s.io/v1
      kind: WebhookAdmissionConfiguration
      kubeConfigFile: /etc/kubernetes/sindri-admission/kubeconfig.yaml
YAML
cat > kubeconfig.yaml <<'YAML'
apiVersion: v1
kind: Config
users:
  - name: sindri-admission.sindri.svc
    user:
      client-certificate: /etc/kubernetes/sindri-admission/client.crt
      client-key: /etc/kubernetes/sindri-admission/client.key
YAML
```
<!-- /helm:admission-client-config -->

Copy exactly four files to `/etc/kubernetes/sindri-admission` on every control-plane node:
`client.crt`, `client.key`, `admission-config.yaml` and `kubeconfig.yaml`. Make them owned
by root, with `client.key` readable by root only.

The API server needs the `--admission-control-config-file` flag, and its container needs the
directory mounted, because the API server often runs as a container itself. The flag takes
one file. If your API server already has it, for example for PodSecurity defaults, add the two
`plugins` entries to that file instead. On kubeadm, the `ClusterConfiguration` carries this (the
form is for kubeadm's `v1beta4`; under `v1beta3`, `extraArgs` is a map):

<!-- helm:admission-client-kubeadm -->
```yaml
apiVersion: kubeadm.k8s.io/v1beta4
kind: ClusterConfiguration
apiServer:
  extraArgs:
    - name: admission-control-config-file
      value: /etc/kubernetes/sindri-admission/admission-config.yaml
  extraVolumes:
    - name: sindri-admission
      hostPath: /etc/kubernetes/sindri-admission
      mountPath: /etc/kubernetes/sindri-admission
      readOnly: true
      pathType: DirectoryOrCreate
```
<!-- /helm:admission-client-kubeadm -->

For a new cluster, that is all. **On a running cluster, kubeadm does not apply it by itself:**
editing the `kubeadm-config` ConfigMap changes nothing on the nodes. Merge the block into your
full `ClusterConfiguration`, keeping your other settings, and on each control-plane node, one
at a time, run `kubeadm init phase control-plane apiserver --config <file>`. That rewrites the
API server's manifest, and the kubelet restarts it. Wait until it is Ready before the next
node. Without kubeadm, add the same flag and mount to wherever your API server is defined, and
restart it.

Check this before you go on. Every API server must be listed, Ready, with the flag:

<!-- helm:admission-client-check -->
```bash
kubectl -n kube-system get pods -l component=kube-apiserver \
  -o custom-columns='NAME:.metadata.name,READY:.status.containerStatuses[0].ready,COMMAND:.spec.containers[0].command' |
  grep -e '--admission-control-config-file'
```
<!-- /helm:admission-client-check -->

While the chart value is off, the webhook asks for no certificate and the API server sends
none, so nothing has changed yet. It also means that a mistake in these files does not show
until you turn the value on, so do that when a refused pod can wait, and keep the previous
values at hand.

Now give the webhook the CA. Create a ConfigMap with the CA certificate only, never the key:

<!-- helm:admission-client-configmap -->
```bash
kubectl -n sindri create configmap sindri-admission-client-ca \
  --from-file=ca.crt=client-ca.crt
```
<!-- /helm:admission-client-configmap -->

A Secret works too: set `secretName` in place of `configMapName`. Only the one key
(`ca.crt` by default) is mounted into the pod, so a Secret that also holds the CA's private
key does not put it there. Save the chart values as `admission-client.yaml`:

<!-- helm:admission-client-values -->
```yaml
admission:
  clientCA:
    configMapName: sindri-admission-client-ca
    names: [kube-apiserver-sindri]
```
<!-- /helm:admission-client-values -->

`names` lists the common names or DNS names the certificate may carry, matched exactly.
Set it. Without it, any certificate the CA signs is accepted. A CA made for this alone signs
nothing else, but if you point the webhook at a CA that signs more, such as the cluster CA,
which signs every kubelet's certificate, every one of those certificates would pass too.

Add the file to the upgrade command, and to every later one. An upgrade without it turns
client authentication off again, without an error:

<!-- helm:admission-client-install -->
```bash
helm upgrade sindri oci://ghcr.io/spjdevops/charts/sindri --version 1.14.0 \
  --namespace sindri --values values.yaml --values admission.yaml \
  --values admission-client.yaml --wait --timeout 5m
```
<!-- /helm:admission-client-install -->

The pods restart with the CA mounted. A call without a valid certificate now gets
`403`, with the sentence "this webhook accepts only callers with a client certificate from
its configured CA", and counts as `unauthenticated` in the metrics. The kubelet's probes of
`/healthz` need no certificate and keep passing. Each pod logs `clientAuthentication` as true
in its `admission webhook listening` line.

Keep these in mind:

- **The certificate expires.** After 365 days here, the API server's calls are refused
  and pods in governed namespaces cannot start. Alert on the date, and renew before it.
- **Renew under new file names.** The API server reads `admission-config.yaml` and
  `kubeconfig.yaml` only when it starts, but it reads the certificate and key again while it
  runs. Overwriting them one after the other can leave it with a pair that does not match,
  and governed pods are refused meanwhile. Copy the new pair beside the old one, name it in
  `kubeconfig.yaml`, and restart the API server, one node at a time.
- **Rotate the CA by overlap.** First put the old and the new CA certificate together in
  `client-ca.crt` and update the ConfigMap:
  `kubectl -n sindri create configmap sindri-admission-client-ca --from-file=ca.crt=client-ca.crt --dry-run=client -o yaml | kubectl apply -f -`.
  Restart the webhook with `kubectl -n sindri rollout restart deployment/sindri-admission`
  (an old pod keeps answering for a few seconds while it stops, so no pod is refused
  meanwhile on Kubernetes 1.30 or later) and wait for it, so that both pods surely trust the new CA. Only then renew the API
  server's certificate from the new CA, as above. When every API server has it, drop the old
  CA from the ConfigMap.
- **A removed CA stops at once.** The webhook reads the file again when it changes, and
  checks every call against the current contents, so connections that are already open stop
  working too. Kubernetes takes a minute or so to update the mounted file. If a changed file
  cannot be read, the webhook keeps the CA it has and logs a warning at the next call.
- **Managed clusters** (EKS, GKE, AKS) do not let you set API server files, so this is not
  available there. Use the NetworkPolicy under [Harden it](#harden-it).

## Harden it

Unless you turned on [client authentication](#authenticate-the-api-server), the webhook's
TLS listener does not ask its caller for a certificate. Anyone in the cluster who can reach
the admission Service can then send it reviews. They can learn the digest behind a tag,
within the token's scope, and write misleading cluster, namespace, and workload values
into the decision log. They cannot change what the API server decides. Things that close
most of the gap:

- A **namespace-scoped read token**, as above, when your images live in one namespace.
- **Client authentication**, where you control the API server's files: see
  [Authenticate the API server](#authenticate-the-api-server).
- A **NetworkPolicy** that limits ingress to the admission pods to the API server's
  addresses. Which addresses those are depends on your cluster, so Sindri does not guess
  them. It is the answer on a managed cluster, and it is worth keeping next to client
  authentication.
- **Know where the boundary is.** The namespace label is what governs a namespace.
  Whoever can `patch` or `update` namespaces can remove the label and un-govern one, so
  restrict that right. Whoever can create pods in the release namespace or in
  `kube-system` runs images unchecked, by design, so the webhook never waits on itself. Treat
  both as outside the gate.

## Metrics

The admission pods serve `/metrics` on port 9090, inside the cluster only.

| Metric | Meaning |
|---|---|
| `sindri_admission_reviews_total{webhook,result}` | Reviews answered. `webhook` is `mutate` or `validate`, `result` is `allowed`, `denied`, `error`, or `unauthenticated`. |
| `sindri_admission_review_duration_seconds{webhook}` | How long a review took. |
| `sindri_admission_upstream_errors_total{target}` | Failures to get an answer from `sindri` or `kubernetes`. |

Alert on `error` results and on upstream errors: each one is a pod that was refused because
something failed, not because policy said no. An `unauthenticated` result is a call that was
refused for its certificate. It should stay at zero once the API server presents one; a
rise means a pod in the cluster is calling the webhook, or the certificate has expired. If
you turn the setting on, alert on that result too, because an expired certificate stops
every pod in a governed namespace.

# Sindri

A registry for container images, Python and npm packages, and Hugging Face models. On the
S3 backend it runs as several replicas (`replicaCount`) with an optional worker-only
Deployment (`workerDeployment.enabled`); on the filesystem backend, as one. The chart
deploys Sindri and nothing else: bring Postgres, an S3-compatible bucket or a volume, and
optionally an OIDC provider for UI sign-in.

The full guide, with a working `values.yaml`, the Secret it reads, an Ingress, storage,
scanning, and upgrades, is
[Deploying on Kubernetes with Helm](https://spjdevops.github.io/sindri/deploy/helm.html).

## Install

The chart is published to ghcr.io as an OCI artifact, so it needs Helm 3.8 or later and
no `helm repo add`. Chart versions match Sindri releases.

```bash
helm install sindri oci://ghcr.io/spjdevops/charts/sindri --version <version> \
  --namespace sindri --create-namespace --values values.yaml
```

The `config` value is `sindri.yaml`, written to a ConfigMap unchanged, so every key in the
[configuration reference](https://spjdevops.github.io/sindri/configuration.html) works.
The chart refuses to render without `config.database`, `config.storage`, and
`config.auth.static_token`. Keep secrets out of the values: write them as `${VAR}` and
supply them from a Secret through `envFrom`, as the guide shows.

## Values

`helm show values oci://ghcr.io/spjdevops/charts/sindri` lists every value with its
default. `values.schema.json` rejects a misspelled chart value; keys inside `config` are
checked by Sindri itself when it starts.

## Admission webhook

`admission.enabled=true` adds a second Deployment, `sindri admission`, that pins image tags
from Sindri to digests and refuses a pod whose images Sindri has not approved for its
namespace's environment (SIN-40). It decides only namespaces labelled with
`admission.environmentLabel` (default `sindri.dev/environment`), and never the release's own
namespace or `kube-system`. Its webhooks use `failurePolicy: Fail`: with no admission pod
answering, a pod cannot be created in a covered namespace. The chart runs two replicas and a
PodDisruptionBudget for that reason.

The token is a Secret you create, named by `admission.tokenSecret.name` and `.key`; the chart
refuses to render without it.

```bash
helm upgrade --install sindri oci://ghcr.io/spjdevops/charts/sindri --version <version> \
  --namespace sindri --values values.yaml \
  --set admission.enabled=true --set admission.tokenSecret.name=sindri-admission-token \
  --set 'admission.registries={registry.example.com}'
```

`admission.registries` lists the hosts pods use to name Sindri; it defaults to the host of
`admission.sindriUrl`, which is the in-cluster Service and so is rarely what pods pull from.

By default the chart generates a CA and a serving certificate (valid ten years) and keeps
them across upgrades by looking up its own Secret; `helm template` makes new ones each time.
Pipelines that render with `helm template` (Argo CD and similar) therefore get a new CA on
every sync, and governed pods are refused until the pods serve the new certificate. Use
cert-manager in those pipelines.
With cert-manager, set `admission.certManager.enabled=true` and
`admission.certManager.issuerRef.name`: the chart renders a `Certificate` and annotates the
webhooks for cainjector, and renders no `caBundle`.

By default the webhook answers any caller that can reach it. To accept only the Kubernetes
API server, name the CA that signs the API server's client certificate with
`admission.clientCA.secretName` or `admission.clientCA.configMapName` (exactly one; the
chart refuses both), and the entry that holds it with `admission.clientCA.key` (default
`ca.crt`). Only that entry is mounted. Set `admission.clientCA.names` to the common names or
DNS names the certificate carries when the CA signs anything else. Configure the API server
to present the certificate **before** you set this, or every pod in a governed namespace is
refused. The steps are in [Authenticate the API
server](https://spjdevops.github.io/sindri/kubernetes-admission.html#authenticate-the-api-server).
Needs chart 1.14.0.

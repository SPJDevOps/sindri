# Deploying on Kubernetes with Helm

<!-- commands checked by: scripts/helm-gate.sh -->
<!-- commands checked by: scripts/ha-gate.sh -->

The chart runs one replica by default. On the S3 backend it can run several behind one
Service, with a separate worker Deployment if you want one, and upgrades roll without
downtime; see [Several replicas](#several-replicas). The filesystem backend serves one
process, so with it the chart stays at one replica and a restart has brief downtime.

## What you need first

The chart deploys Sindri and nothing else. Bring:

- Kubernetes, and Helm 3.8 or later.
- A Postgres database. Sindri creates its schema on first start.
- An S3-compatible bucket, or a volume for the filesystem backend (see [Storage](#storage)).
- For people to sign in to the UI, an OIDC identity provider. The
  [configuration reference](../configuration.md) describes `auth.oidc`.

## Install

The `config` value **is** `sindri.yaml`. The chart writes it to a ConfigMap unchanged, so
every key in the [configuration reference](../configuration.md) works here. Secrets stay
out of it: the file names them with `${VAR}`, and they reach the pod from a Secret.

Save this as `values.yaml`, with your own `publicUrl`, bucket, and any other settings:

<!-- helm:values -->
```yaml
config:
  database: ${DATABASE_URL}
  storage:
    backend: s3
    bucket: sindri-blobs
    endpoint: ${S3_ENDPOINT}
    pathStyle: true
    accessKeyId: ${S3_ACCESS_KEY_ID}
    secretAccessKey: ${S3_SECRET_ACCESS_KEY}
  # The address clients use. npm tarball links are built from it.
  publicUrl: https://sindri.example.com
  auth:
    # The bootstrap administrator token, for docker login and the API.
    static_token: ${SINDRI_TOKEN}
envFrom:
  - secretRef:
      name: sindri-env
```
<!-- /helm:values -->

On AWS, leave out `endpoint`, `pathStyle`, and both keys to use the pod's ambient
credentials.

Export the five values, generating the token with `openssl rand -hex 32`. Then create the
Secret and install:

<!-- helm:install -->
```bash
kubectl create namespace sindri
kubectl -n sindri create secret generic sindri-env \
  --from-literal=DATABASE_URL="$DATABASE_URL" \
  --from-literal=S3_ENDPOINT="$S3_ENDPOINT" \
  --from-literal=S3_ACCESS_KEY_ID="$S3_ACCESS_KEY_ID" \
  --from-literal=S3_SECRET_ACCESS_KEY="$S3_SECRET_ACCESS_KEY" \
  --from-literal=SINDRI_TOKEN="$SINDRI_TOKEN"
helm install sindri oci://ghcr.io/spjdevops/charts/sindri --version 1.2.0 \
  --namespace sindri --values values.yaml --wait --timeout 5m
```
<!-- /helm:install -->

The chart refuses to render without `database`, `storage`, and `auth.static_token`,
because Sindri's own defaults for them are for local development.

## Reaching it

Sindri needs its own hostname, because Docker requires `/v2` at the root of the host, so it
cannot be served under a path. TLS ends at the Ingress and Sindri receives plain HTTP,
which needs no forwarded headers. `publicUrl` must be the https address clients use.

> **ingress-nginx is retired.** The `kubernetes/ingress-nginx` project is archived, so
> expect no more releases or security fixes. The example below is tested against its last
> release, controller v1.15.1, because many clusters still run it. On a new cluster, choose
> another controller and apply the settings listed after the example.

Save this as `ingress.yaml`:

<!-- helm:ingress -->
```yaml
ingress:
  enabled: true
  className: nginx
  host: sindri.example.com
  annotations:
    nginx.ingress.kubernetes.io/proxy-body-size: "0"
    nginx.ingress.kubernetes.io/proxy-request-buffering: "off"
    nginx.ingress.kubernetes.io/proxy-buffering: "off"
    nginx.ingress.kubernetes.io/proxy-read-timeout: "900"
    nginx.ingress.kubernetes.io/proxy-send-timeout: "900"
  tls:
    - secretName: sindri-tls
      hosts: [sindri.example.com]
```
<!-- /helm:ingress -->

Create the certificate's Secret, or let cert-manager create it, then add
`--values ingress.yaml` to your `helm install` or `helm upgrade` command:

<!-- helm:tls -->
```bash
kubectl -n sindri create secret tls sindri-tls --cert=fullchain.pem --key=privkey.pem
```
<!-- /helm:tls -->

Those annotations are for ingress-nginx, and other controllers name them differently. F5's
NGINX Ingress Controller, for one, uses `nginx.org/` annotations. Whichever you run, set
the equivalents of:

- **No limit on the request body.** ingress-nginx's default of 1 MB refuses most image
  layers with a 413.
- **No buffering** of requests or responses.
- **Long timeouts,** enough for your largest layer on your slowest link.

The [reverse proxy guide](reverse-proxy.md) explains why each one matters.

The Ingress routes Sindri's public paths only. `/metrics`, `/healthz`, and `/readyz` carry
no authentication, so they stay inside the cluster, where Prometheus can reach them
through the Service.

## Storage

With `storage.backend: s3`, nothing else is needed. For the filesystem backend, the chart
requires a volume, because a pod's own disk does not outlive the pod:

```yaml
config:
  storage: /var/lib/sindri
persistence:
  enabled: true
  size: 200Gi
```

The volume is kept when the release is uninstalled, so `helm uninstall` cannot delete your
blobs. Delete the PersistentVolumeClaim yourself if you mean to.

## Upgrade

<!-- helm:upgrade -->
```bash
helm upgrade sindri oci://ghcr.io/spjdevops/charts/sindri --version 1.2.0 \
  --namespace sindri --values values.yaml --wait --timeout 5m
```
<!-- /helm:upgrade -->

On the S3 backend the upgrade rolls: each new pod is ready before an old one stops, and a
push in progress carries on through another replica. On the filesystem backend the chart
stops the old pod before starting the new one, so a push in progress fails and the client
has to retry it. Migrations run when the first new pod starts. Read
[Upgrading](../upgrading.md) for what they guarantee, and take a
[backup](../operations.md#backup-and-restore) first.

## Several replicas

With `storage.backend: s3`, Sindri runs as several replicas behind the chart's Service.
Upload sessions are rows in Postgres and staged bytes live in the bucket, so each request
of a chunked push may reach a different replica, and the load balancer needs no sticky
sessions ([ADR 39](../adr/0039-shared-upload-sessions-split-serve-modes-and-several-replicas.md)).
This needs chart 1.12.0 or later. The filesystem backend serves one process, and the
chart refuses to render more than one, as it does with `persistence.enabled` on S3: the
volume is ReadWriteOnce, and S3 needs none.

Save this as `ha.yaml`:

<!-- helm:ha -->
```yaml
replicaCount: 3
workerDeployment:
  enabled: true
```
<!-- /helm:ha -->

Then add it to the upgrade:

<!-- helm:ha-upgrade -->
```bash
helm upgrade sindri oci://ghcr.io/spjdevops/charts/sindri --version 1.12.0 \
  --namespace sindri --values values.yaml --values ingress.yaml --values ha.yaml \
  --wait --timeout 5m
```
<!-- /helm:ha-upgrade -->

That runs three API pods and one worker pod:

- **The API pods** serve HTTP with `serve --api-only`. Above one replica the chart adds a
  PodDisruptionBudget, so a node drain takes them down one at a time
  (`podDisruptionBudget.maxUnavailable`, 1 by default). A preferred anti-affinity spreads
  them across nodes when the cluster has room; setting `affinity` replaces it.
- **The worker pod** runs `serve --worker-only`: it drains the job queue (upload expiry,
  garbage collection, retention, scans and webhook deliveries) and serves only `/healthz`,
  `/readyz` and `/metrics`, so no Service routes to it. When scanning is on, Trivy runs
  here, so give `workerDeployment.resources` room for it.
  `workerDeployment.image.tag` sets the worker's tag alone, so the API pods can keep
  the smaller image. See [Serve modes](../operations.md#serve-modes).

The worker Deployment is optional. Without it, every API pod also runs the worker, which
is safe on any number of replicas because each job is leased from the queue table by one
process. Separate it when scans or garbage collection should not share CPU and memory with
requests, or to scale the two apart. Keep `config.worker.enabled` on, since the chart
refuses a worker Deployment that would refuse to start. To scale the workers, watch
`sindri_queue_jobs{state="queued"}` on `/metrics`.

When a pod stops it keeps serving for `shutdownDelaySeconds` (10 by default), while the
Service and the Ingress controller stop routing to it. Then Sindri drains the requests in
flight for `config.listen.shutdownTimeout` (20 seconds by default). Keep
`terminationGracePeriodSeconds` (45 by default) above the two together. The delay uses the
`preStop` sleep action, so the chart renders it only on Kubernetes 1.30 or later, and only
when the Deployment rolls; a single pod that stops first has no other pod to hand its
traffic to.

The admission webhook stops the same way, with the same delay. It has no volume, so it
drains on every storage setting. With the delay in place (Kubernetes 1.30 or later, and not
set to 0), a rollout of it does not make the API server refuse a pod that is being
created. Its grace period is
never lower than `shutdownDelaySeconds` plus 20 seconds, even when you set
`terminationGracePeriodSeconds` lower.

Each process records itself in the `instances` table with its mode, version and a hash of
its configuration, so a replica running another version or configuration shows up there.
Administrators see them on the UI's System page, which warns about mixed versions and
configuration drift, and `sindri_instances_mismatched` on `/metrics` carries the same
signal for an alert. During a rolling update a page from an old pod still gets its
stylesheet from a new one. See [Serve modes](../operations.md#serve-modes) for the query,
the page and the alert.

The first upgrade from a one-replica chart (1.11 or earlier) runs the old and the new
version side by side for a moment. A chunked push in flight at that moment may need one
retry; [Upgrading](../upgrading.md#chunked-pushes-during-the-v111-to-v112-upgrade) explains
why.

## Repositories from git

The chart's `config` is `sindri.yaml`, so `repos:` and `lifecycle:` in your values declare
repositories, and a change rolls the pods. To keep them in git and have Argo CD or a CI
job deliver them, see [Configuration from git](../gitops.md).

## Scanning

Vulnerability scanning is off by default. It needs the image variant that ships Trivy, so
set `image.tag` to the `-trivy` tag and turn scanning on in `config`:

```yaml
image:
  tag: 1.2.0-trivy
config:
  scanning:
    enabled: true
```

Each hosted publish then gets a CycloneDX sbom and a Trivy scan, kept as evidence on the
artifact. Proxied content is not scanned.

Once `config.scanning` is set, the chart mounts an `emptyDir` scan cache at
`/var/cache/sindri` for Trivy's database and the scan staging area, because the root
filesystem is read-only. It is sized by the node's ephemeral storage, which must exceed the
largest image you scan. The database is downloaded again when the pod is replaced.

Trivy downloads its database from the internet on first use. For the severity gate, what
scanning covers, and mirroring the databases for an air-gapped install, see
[Scanning and the severity gate](../scanning.md).

# Configuration from git: CI and Argo CD

<!-- commands checked by: scripts/gitops-gate.sh -->

Repositories and lifecycle stages are desired state. You keep them in git, and a pipeline
brings a running Sindri to match. This page shows two ways to do that:

- **From CI,** with `sindri apply` when a change merges and `sindri diff` to catch drift.
- **From Argo CD,** by one of two routes: the short form in the Helm chart's values, or
  long-form manifests applied by a hook Job.

Both end in the same reconciler ([ADR 17](adr/0017-config-kinds-namespaces-and-reconciliation.md)).
The [configuration reference](configuration.md) says what the files may hold.

## The client

`sindri apply` and `sindri diff` are commands of the same binary as the server. They read
your manifests, check them, and send them to the server's management API. They need no
database and no kube access.

**Use the server's version.** A client one minor release older also works: a test posts
the request a real 1.13 client sent to the current server and requires success. A newer
client may be refused, because the API rejects fields it does not know, and a new release
can add a field to the manifests. The answer is then `400 INVALID_JSON` and nothing
changes. Upgrade the server first.

There are three ways to get the client.

**A release archive.** Download it and check it as [Verifying a release](verify.md)
describes, then put the binary on your `PATH`:

```bash
tar -xzf "sindri_${VERSION}_${OS}_${ARCH}.tar.gz" sindri
install -m 0755 sindri /usr/local/bin/sindri
```

There is a Windows build too, with `sindri.exe` for `apply`, `diff`, and `config`.

**The container image.** It is the server's image, and the client commands are its
arguments. Mount your manifests and pass the token through the environment. The image runs
as user 65532, so the files must be readable by anyone:

<!-- gitops:container -->
```bash
docker run --rm -e SINDRI_TOKEN -v "$PWD/manifests:/m:ro" \
  ghcr.io/spjdevops/sindri:1.14.0 apply -f /m --server "$SINDRI_SERVER"
```
<!-- /gitops:container -->

**From source.** Check out the tag, and build with Go and `make`. The binary is
`./bin/sindri`:

```bash
git clone --branch v1.14.0 https://github.com/SPJDevOps/sindri.git
make -C sindri build
```

The examples below read two variables. Export them first. `SINDRI_SERVER` is the address
you reach Sindri at, and `SINDRI_TOKEN` is the credential. The token is read from the
environment only, never from a flag, so it stays out of the process list and the shell
history.

## A token for the pipeline

Issue a machine token with the admin role as an administrator. The block needs `curl` and
`jq`, and it uses the bootstrap token in `SINDRI_TOKEN`. The secret is shown once, so it goes
straight into a file:

<!-- gitops:token -->
```bash
curl -fsS -X POST -H "Authorization: Bearer $SINDRI_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"name":"gitops","role":"admin"}' \
  "$SINDRI_SERVER/api/v1/tokens" | jq -j .token > gitops-token
```
<!-- /gitops:token -->

Store the contents of `gitops-token` in your CI system's secret store, then delete the
file. From then on the pipeline sets `SINDRI_TOKEN` from that secret. A token can carry an
`expires_at` time, and `DELETE /api/v1/tokens/<id>` revokes it.

An admin token applies anything. To limit a pipeline to one team's repositories, scope the
token to a namespace. It may then apply only repositories with that `metadata.namespace`,
and it is refused for the organisation's repositories, the lifecycle stages, and any other
team:

<!-- gitops:token-namespace -->
```bash
curl -fsS -X POST -H "Authorization: Bearer $SINDRI_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"name":"payments-gitops","role":"admin","namespace":"payments"}' \
  "$SINDRI_SERVER/api/v1/tokens" | jq -j .token > payments-token
```
<!-- /gitops:token-namespace -->

## From CI

**Whoever can merge a manifest acts with the pipeline's token.** With an organisation-wide
token, one file can change any team's repositories, the `OrgPolicy` and the stages. And
`sindri` replaces `${NAME}` in a manifest with that variable from its own environment, so a
manifest can send any variable of the job elsewhere, for example inside an upstream URL.
`${SINDRI_TOKEN}` itself is refused. Require a review for every change to the manifests, and
give the job no other secret. If you do not trust every team with the whole server, run one job per team, each with
a token scoped to that team's namespace.

Keep the manifests in a directory, for example `manifests/`. Each `.yaml` file may hold
several documents. This is the whole of one team's file:

<!-- gitops:ci-manifest -->
```yaml
kind: Repository
metadata:
  name: internal-py
  namespace: payments
spec:
  type: hosted
  protocol: pypi
  access:
    read: [team:payments]
    write: [team:payments]
```
<!-- /gitops:ci-manifest -->

`sindri apply` and `sindri diff` read every `.yaml` and `.yml` file under the directory you
name. They skip any directory below it whose name starts with a dot, such as `.git`.

Run these three steps:

1. **On every pull request, check the files.** It needs no server and no token, and it
   reports every problem with its file and line:

   <!-- gitops:ci-check -->
   ```bash
   sindri config check -f manifests/
   ```
   <!-- /gitops:ci-check -->

2. **On merge, apply them:**

   <!-- gitops:ci-apply -->
   ```bash
   sindri apply -f manifests/
   ```
   <!-- /gitops:ci-apply -->

   With `SINDRI_SERVER` unset, the client uses `http://localhost:8080`, or pass `--server`.
   The apply is one transaction, so a repository that fails validation leaves the others
   unchanged.

3. **On a schedule, look for drift.** `diff` is the same reconcile as `apply`, rolled back,
   so the two cannot disagree. It prints what an apply would change:

   <!-- gitops:ci-diff -->
   ```bash
   sindri diff -f manifests/
   ```
   <!-- /gitops:ci-diff -->

   **`diff` exits 1 for drift, and also for any error:** a wrong token, a server that
   cannot be reached, a manifest that does not validate. The exit status alone does not
   tell them apart. On drift, the changes are on standard output and the last line of
   standard error is `drift detected`. On an error, standard output is empty. A job that
   must tell the two apart reads the output. This one exits 1 for drift and 2 for an error:

   <!-- gitops:ci-diff-script -->
   ```bash
   status=0
   sindri diff -f manifests/ > diff.out 2> diff.err || status=$?
   if [ "$status" -eq 0 ]; then
     echo "in sync"
   elif grep -qx 'drift detected' diff.err; then
     echo "DRIFT:"; cat diff.out; exit 1
   else
     echo "diff failed:"; cat diff.err; exit 2
   fi
   ```
   <!-- /gitops:ci-diff-script -->

### Removing a repository

Taking a file out of git does not delete the repository. `apply` reports it as orphaned,
and `diff` exits 1 until it is gone. Deleting is a separate, explicit act:

<!-- gitops:ci-prune -->
```bash
sindri apply -f manifests/ --prune
```
<!-- /gitops:ci-prune -->

`--prune` deletes every repository that an earlier `sindri apply` created, that your
manifests no longer list, and that is in a namespace your manifests speak for. They speak
for:

- the namespace of each repository they list;
- the organisation's own repositories, those with no namespace, as soon as they hold a
  repository with no namespace, a `Lifecycle`, or an `OrgPolicy`;
- each namespace the `OrgPolicy` names.

Two things follow from that:

- **The last repository of a namespace is not noticed.** When you remove it, nothing in the
  manifests names the namespace any more, so `apply` and `diff` report nothing and
  `--prune` deletes nothing. Keep the namespace listed in `OrgPolicy.spec.namespaces`, or
  keep another repository in it while you prune. With no manifest file left, the client
  stops with an error.
- **Two callers can delete each other's repositories.** CI and the Argo CD Job below are both
  `sindri apply`, and Sindri does not tell them apart. Give them different namespaces, and
  keep the `Lifecycle`, the `OrgPolicy` and the organisation's repositories with one of
  them only.

A repository with promotion history cannot be deleted, and the apply fails with
`HAS_HISTORY`. Leave `--prune` out of the merge job if you want a person to decide. Run
`sindri diff` first and read its `orphaned` lines: they are what `--prune` would delete.

## With Argo CD

Argo CD cannot send manifests to Sindri by itself, because they are not Kubernetes
objects. These two routes cover the two ways to get them there. The examples use Argo CD
3.x and a Sindri release installed from the chart, as [Kubernetes with Helm](deploy/helm.md)
describes. Keep the `values.yaml` from that page in git, next to a second file, in
the layout below:

```text
platform-config/
  sindri/
    values.yaml              the values from the Helm page
    repositories.yaml        route 1: repos and lifecycle
  sindri-apply/
    kustomization.yaml       route 2
    apply-job.yaml
    manifests/search.yaml
```

If you turn on the admission webhook (`admission.enabled`), use cert-manager for its
certificate. The chart otherwise makes a new one each time it is rendered, and Argo CD renders
it on every check. [Kubernetes admission](kubernetes-admission.md) says how.

Put the secrets the values name (`sindri-env` on the Helm page) into the cluster outside
git, with a tool such as External Secrets or sealed secrets. Argo CD does not touch a
Secret it does not own.

Argo CD checks git every three minutes. A webhook from your git server makes it
immediate.

### Route 1: the short form in the chart's values

The chart's `config` value is `sindri.yaml`. Put `repos:` and `lifecycle:` in a values file
and Sindri reconciles them each time it starts. This is the shortest route, and it is the
right one when one team owns the setup. Save this as `sindri/repositories.yaml`:

<!-- gitops:repositories -->
```yaml
config:
  repos:
    shop: {protocol: oci}
    internal-py: {protocol: pypi}
    pypi: {upstream: pypi}
    python: {members: [internal-py, pypi]}
  lifecycle:
    stages: [dev, prod]
```
<!-- /gitops:repositories -->

Helm merges it into the `config` of `values.yaml`. Both files are listed in the
Application, with the chart and with your git repository as sources:

<!-- gitops:app -->
```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: sindri
  namespace: argocd
spec:
  project: default
  sources:
    - repoURL: ghcr.io/spjdevops/charts
      chart: sindri
      targetRevision: 1.14.0
      helm:
        valueFiles:
          - $config/sindri/values.yaml
          - $config/sindri/repositories.yaml
    - repoURL: https://git.example.com/platform/platform-config.git
      targetRevision: main
      ref: config
  destination:
    server: https://kubernetes.default.svc
    namespace: sindri
  syncPolicy:
    automated:
      prune: true
      selfHeal: true
    syncOptions:
      - CreateNamespace=true
    retry:
      limit: 2
      backoff: {duration: 15s, factor: 2, maxDuration: 2m}
```
<!-- /gitops:app -->

Apply it with `kubectl apply -f`. A change to `repositories.yaml` then takes this path:
Argo CD renders the chart, the ConfigMap changes, its checksum is in the pod template
(`checksum/config`), so the Deployment rolls, and the new pod reconciles the file on
startup. No reloader is needed.

**This route never deletes a repository by itself.** One you remove from the file stays on
the server with its packages, and goes on serving them. Each start logs it as orphaned, and
`GET /api/v1/repositories/{name}` shows `"orphaned": true`. An administrator can then delete
it, packages included:

```bash
curl -X DELETE -H "Authorization: Bearer $TOKEN" \
  "https://sindri.example.com/api/v1/repositories/old-python"
```

Write a slash in the name as `%2F`. The API answers 409 and deletes nothing when:

- the file still lists the repository, or the server has not read the new file yet
  (`CONFIG_MANAGED`),
- a virtual repository has it as a member, or the organisation policy lists it as mandatory
  (`IN_USE`),
- it has promotion history (`HAS_HISTORY`).

Finish the rollout first. A pod that starts later with an old file creates the repository
again, empty. `sindri apply --prune` does not delete these repositories: it deletes only
what `sindri apply` created.

### Route 2: long-form manifests and a hook Job

Use this route when you need what the short form leaves out: team namespaces and an
`OrgPolicy`. The manifests are long-form documents, so they cannot go in the chart's
values. A Job runs `sindri apply` after every sync and reads them from a ConfigMap.

The Job's token can change everything on the server, so whoever can change a manifest can
too, as [From CI](#from-ci) explains. So review every change to this directory. For teams you do not
trust with the whole server, make one directory, one Job and one Secret per team, with a
namespace-scoped token in each, and give every Job and ConfigMap its own name.

First install Sindri, so there is a server to ask for a token. Then issue the admin token
from [A token for the pipeline](#a-token-for-the-pipeline) and keep it in a Secret in
Sindri's namespace:

<!-- gitops:argo-secret -->
```bash
kubectl -n sindri create secret generic sindri-apply-token \
  --from-file=token=gitops-token
rm gitops-token
```
<!-- /gitops:argo-secret -->

Put your manifests in `sindri-apply/manifests/`. This is one team's file, saved as
`sindri-apply/manifests/search.yaml`:

<!-- gitops:argo-manifest -->
```yaml
kind: Repository
metadata:
  name: internal-npm
  namespace: search
spec:
  type: hosted
  protocol: npm
  access:
    read: [team:search]
    write: [team:search]
```
<!-- /gitops:argo-manifest -->

Kustomize turns the files into a ConfigMap. It adds a hash of the content to the name, so
a changed manifest is a new ConfigMap, and Argo CD sees a change to sync. Save this as
`sindri-apply/kustomization.yaml`, and list each file in `files`:

<!-- gitops:argo-kustomization -->
```yaml
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: sindri
resources:
  - apply-job.yaml
configMapGenerator:
  - name: sindri-manifests
    files:
      - manifests/search.yaml
```
<!-- /gitops:argo-kustomization -->

A file missing from that list is silently never applied. Run `sindri config check -f
sindri-apply/manifests/` in CI to check the files themselves.

Save the Job as `sindri-apply/apply-job.yaml`:

<!-- gitops:argo-job -->
```yaml
apiVersion: batch/v1
kind: Job
metadata:
  name: sindri-apply
  annotations:
    argocd.argoproj.io/hook: PostSync
    argocd.argoproj.io/hook-delete-policy: BeforeHookCreation,HookSucceeded
spec:
  backoffLimit: 2
  activeDeadlineSeconds: 300
  template:
    spec:
      restartPolicy: Never
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: apply
          image: ghcr.io/spjdevops/sindri:1.14.0
          args: [apply, -f, /manifests, --server, "http://sindri.sindri.svc:8080"]
          env:
            - name: SINDRI_TOKEN
              valueFrom:
                secretKeyRef:
                  name: sindri-apply-token
                  key: token
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
          resources:
            requests: {cpu: 10m, memory: 32Mi}
            limits: {memory: 128Mi}
          volumeMounts:
            - name: manifests
              mountPath: /manifests
              readOnly: true
      volumes:
        - name: manifests
          configMap:
            name: sindri-manifests
```
<!-- /gitops:argo-job -->

What each part is for:

- **`PostSync`** runs the Job after every resource of the Application is healthy, so Sindri
  is up when it asks. The hook Job is not part of the Application's desired state, so Argo
  CD does not prune it or report it out of sync.
- **`hook-delete-policy`.** `HookSucceeded` removes the Job when it finishes, so the
  namespace stays clean. A failed Job stays, so you can read `kubectl -n sindri logs
  job/sindri-apply`. `BeforeHookCreation` removes that leftover when the next sync starts,
  which also frees the fixed name.
- **`backoffLimit: 2`** retries twice, for a Sindri that restarts while the Job runs.
  A manifest that does not validate fails every try, quickly. When the last try fails, the
  Job fails, and the sync fails with it.
- **`restartPolicy: Never`.** Each try is a new pod, so its log is kept.
- **The security context** is the one the chart gives Sindri: non-root, no privilege
  escalation, a read-only root filesystem, no capabilities.
- **The ConfigMap name.** `sindri-manifests` in the Job is rewritten by kustomize to the
  generated name with its hash. Keep the Job in the same kustomization as the generator,
  or the name is not rewritten and the pod waits for a ConfigMap that does not exist.
  The Job's own name is not changed.
- **The address** is the chart's Service, `<release>.<namespace>.svc`. It is plain HTTP
  inside the cluster.

The Job needs the manifests where Argo CD can see them, so add a third source to the
Application of route 1. It points at the `sindri-apply` directory. This Application has
only `values.yaml` in its value files, which is the right setting if you use this route
alone:

<!-- gitops:app-route2 -->
```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: sindri
  namespace: argocd
spec:
  project: default
  sources:
    - repoURL: ghcr.io/spjdevops/charts
      chart: sindri
      targetRevision: 1.14.0
      helm:
        valueFiles:
          - $config/sindri/values.yaml
    - repoURL: https://git.example.com/platform/platform-config.git
      targetRevision: main
      ref: config
    - repoURL: https://git.example.com/platform/platform-config.git
      targetRevision: main
      path: sindri-apply
  destination:
    server: https://kubernetes.default.svc
    namespace: sindri
  syncPolicy:
    automated:
      prune: true
      selfHeal: true
    syncOptions:
      - CreateNamespace=true
    retry:
      limit: 2
      backoff: {duration: 15s, factor: 2, maxDuration: 2m}
```
<!-- /gitops:app-route2 -->

With the Job in the same Application as the chart, the hook waits for Sindri to be healthy
after an upgrade too.

A change to a manifest now takes this path. Argo CD renders a new ConfigMap name, so the
Application is out of sync, and it syncs. The old ConfigMap is pruned, the Job runs
against the new one, and `apply` converges Sindri. The Job does not prune. To delete a
repository you removed, run [`sindri apply --prune`](#removing-a-repository) by hand with
the same manifests.

### What Argo CD does and does not see

- **A sync that has nothing to do runs no hooks.** Automated sync starts only when the
  Application is out of sync. A commit that changes nothing Argo CD renders, such as a
  comment in the chart's values, does not run the Job. A manual sync, `argocd app sync
  sindri`, always runs the hooks, so it is also the way to run the Job again.
- **A failed sync is retried a fixed number of times, then left.** The `retry` setting above
  runs the whole sync, hooks included, up to two more times, 15 and 30 seconds apart.
  Without it, Argo CD 3.6 still retried five times with growing delays. After the last
  try the sync stays `Failed`, and Argo CD does not start another for the same commit. Fix
  the manifest and push, or sync by hand.
- **Changes made in Sindri are invisible to it.** Argo CD compares Kubernetes objects. If
  someone runs `sindri apply` by hand with other manifests, or changes the stages through
  the API, the Application stays `Synced` and `Healthy`.
  - For route 2, `sindri diff` sees it. Run it on a schedule, as above, with the same
    manifests, and have a failed run raise an alert. A manual sync then puts Sindri back.
  - For route 1 there is no drift check: `sindri diff` does not read the chart's values, and
    it is refused for repositories they own. A restart reconciles them again:
    `kubectl -n sindri rollout restart deployment/sindri`.

## Two routes, two owners

A repository belongs to the route that created it. `serve --config`, which route 1 uses,
and `sindri apply`, which CI and route 2 use, each own the rows they wrote, and each
refuses the other's with `MANAGED_ELSEWHERE`. A repository the API created by hand is
refused by both. So pick one route for each repository. Using route 1 for the
organisation's few shared repositories and route 2 for the teams' own, in their
namespaces, is fine. Declaring one name in both is an error:

- `sindri apply` for a name that the chart's values created fails, and so does the Argo CD
  Job.
- A chart value that names a repository `sindri apply` created stops the new pod from
  starting. Its log says `repository "claimed" is managed by sindri apply, not by serve
  --config`. With S3 storage the old pod keeps serving, so Sindri stays up. With the
  filesystem backend on a volume the old pod stops first, so **Sindri is down** until you fix
  the values. If route 2's Job is in the same Application, the sync stays `Running`, because
  the Job waits for a healthy Deployment, and Argo CD does not sync the commit that fixes
  the values meanwhile. End that sync with `argocd app terminate-op sindri`.

The lifecycle stages are one list for the whole server. Set them in one place only.

A repository cannot change routes and keep its packages. From `sindri apply` to the chart's
values, remove it from the manifests, delete it with `--prune` (see
[Removing a repository](#removing-a-repository) if it is the last in its namespace), and
then declare it in the values. From the values to `sindri apply`, remove it from the values,
delete it through the API once the server reports it as orphaned, and then apply it. Both
lose the packages, so decide the route before you publish into a repository
([ADR 17](adr/0017-config-kinds-namespaces-and-reconciliation.md)).

## Not supported

- **`kubectl apply` of the manifests.** They have the shape of Kubernetes documents, but
  they are not Kubernetes objects: the cluster has no CRD for them, and the API server
  would refuse them. Custom resources are accepted in principle and will be built when
  someone needs them. If you do, open an issue and say why
  ([ADR 42](adr/0042-kubernetes-crds-when-an-adopter-asks.md)).
- **`serve` reading long-form manifests, or pulling from git.** `serve --config` reads one
  `sindri.yaml`, in the short form. Long-form manifests reach a server only through
  `sindri apply`.

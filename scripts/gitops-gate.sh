#!/usr/bin/env bash
# GitOps gate (SIN-145): delivering desired state to a running Sindri from CI and
# from Argo CD, by the commands docs/gitops.md writes.
#
#   ./scripts/gitops-gate.sh
#
# Needs Docker, kind, kubectl, helm, git, go, openssl, jq, and curl, and a
# network: Argo CD's manifest and its images come from the internet. The blocks
# come from the page's <!-- gitops:... --> markers, and from docs/deploy/helm.md
# for the values and the Secret. The Argo CD version is pinned below.
#
# The story, in order. The cluster has Postgres and MinIO, Argo CD in its core
# install, and a git server, all started by this script. Sindri is installed by
# Argo CD from this checkout's chart, which the script pushes to that git server.
#   1. Route 1: the page's repositories.yaml reaches Sindri through a sync and
#      a pod restart. A second commit adds a repository, and it appears too.
#   2. Route 2: the page's kustomization, manifest and PostSync Job. The manifest
#      reaches Sindri through the Job and the real ConfigMap mount, and a changed
#      manifest follows. With SINDRI_GATE_NOFIX_COMMIT set, the Job first runs an
#      image built from that commit, before the fix to hidden directories
#      (SIN-145), and must fail with "declared twice".
#   3. Controls on Argo CD: an invalid manifest fails the sync, and after its retries
#      Argo CD leaves the commit alone. A repository declared by both routes is
#      refused in each direction. Drift made on the server is invisible to Argo CD,
#      `diff` reports it, and a manual sync puts it back.
#   4. The CI commands: a namespace-scoped token, `config check`, `apply`, `diff`
#      in sync, with drift and with a wrong token, `--prune`, and the container
#      image form.
#
# What differs from the page, because the chart and the image are not in a
# registry until a release:
#   - the Application's chart source (ghcr.io/spjdevops/charts, chart sindri,
#     targetRevision 1.14.0) becomes this checkout's charts/sindri on the git server;
#   - git.example.com becomes the git server in the cluster;
#   - the core install of Argo CD is given the default project a full install makes;
#   - the Applications get one more value file, gate.yaml, that points the chart
#     at the image built from this checkout;
#   - the kustomization gets an `images` entry, and docker run's image changes, for
#     the same reason;
#   - route 2 keeps repositories.yaml in the value files, so both routes run on
#     one server and can be shown refusing each other;
#   - the docker run block joins the kind network and reaches Sindri on a NodePort.
#
# SINDRI_GATE_IMAGE tests an image that is already built. KEEP_CLUSTER=1 leaves
# the cluster up. SINDRI_GATE_FORWARD_PORT (Sindri) and SINDRI_GATE_GIT_PORT (the
# git server) move the local port-forwards. SINDRI_GATE_ARGOCD_VERSION changes
# the Argo CD tag.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=lib/kind-deps.sh
source "${ROOT}/scripts/lib/kind-deps.sh"
DOC="${ROOT}/docs/gitops.md"
HELM_DOC="${ROOT}/docs/deploy/helm.md"
CLUSTER="sindri-gitops"
NODE="${CLUSTER}-control-plane"
ARGOCD_VERSION="${SINDRI_GATE_ARGOCD_VERSION:-v3.6.7}"
GIT_IMAGE="alpine:3.20"
NODE_PORT=30500
FORWARD_PORT="${SINDRI_GATE_FORWARD_PORT:-8080}"
GIT_PORT="${SINDRI_GATE_GIT_PORT:-9418}"
GIT_URL="git://git.gitops.svc/config.git"
IMAGE="${SINDRI_GATE_IMAGE:-}"
NOFIX_COMMIT="${SINDRI_GATE_NOFIX_COMMIT:-}"
WORK="$(mktemp -d)"
PIDS=()

cleanup() {
  set +e
  for p in "${PIDS[@]:-}"; do [ -n "${p}" ] && kill "${p}" 2>/dev/null; done
  if [ "${KEEP_CLUSTER:-}" = 1 ]; then
    echo "kept the cluster: export KUBECONFIG=${WORK}/kubeconfig" >&2
  else
    kind delete cluster --name "${CLUSTER}" --kubeconfig "${WORK}/kubeconfig" >/dev/null 2>&1
    rm -rf "${WORK}"
  fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

fail() { echo "gitops gate: $*" >&2; exit 1; }
for tool in docker kind kubectl helm git go openssl jq curl; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done
for port in "${FORWARD_PORT}" "${GIT_PORT}"; do
  if (exec 3<>"/dev/tcp/127.0.0.1/${port}") 2>/dev/null; then
    fail "something is listening on localhost:${port}; stop it, or move the port with SINDRI_GATE_FORWARD_PORT or SINDRI_GATE_GIT_PORT"
  fi
done
kind delete cluster --name "${CLUSTER}" >/dev/null 2>&1 || true

# block NAME [FILE [PREFIX]]: the fenced block between <!-- gitops:NAME --> and its
# closing marker, with the marker's indentation removed (a block may sit in a list).
block() {
  awk -v begin="<!-- ${3:-gitops}:$1 -->" -v end="<!-- /${3:-gitops}:$1 -->" '
    { line = $0; sub(/^ +/, "", line) }
    line == begin { f = 1; n = length($0) - length(line); next }
    line == end { f = 0 }
    f { print substr($0, n + 1) }' "${2:-${DOC}}" | sed '1d;$d'
}
# retry TRIES SECONDS CMD...: run CMD until it succeeds.
retry() {
  local tries="$1" pause="$2" _
  shift 2
  for _ in $(seq 1 "${tries}"); do
    if "$@" >/dev/null 2>&1; then return 0; fi
    sleep "${pause}"
  done
  return 1
}

cd "${WORK}"
export KUBECONFIG="${WORK}/kubeconfig"
mkdir -p bin blocks

echo "== extracting the pages' blocks"
for name in container token token-namespace ci-manifest ci-check ci-apply ci-diff ci-diff-script ci-prune \
  repositories app argo-secret argo-manifest argo-kustomization argo-job app-route2; do
  block "${name}" > "blocks/${name}"
  [ -s "blocks/${name}" ] || fail "docs/gitops.md has no ${name} block"
done
block values "${HELM_DOC}" helm > blocks/values.yaml
block install "${HELM_DOC}" helm > blocks/install.sh
[ -s blocks/values.yaml ] && [ -s blocks/install.sh ] || fail "docs/deploy/helm.md lost its values or install block"

if [[ -z "${IMAGE}" ]]; then
  echo "== building the Sindri image from this checkout"
  docker build -q -t sindri:gate --build-arg VERSION=gitops-gate "${ROOT}" >/dev/null
  IMAGE=sindri:gate
fi
docker tag "${IMAGE}" sindri:gate
echo "== building the client from this checkout"
(cd "${ROOT}" && go build -o "${WORK}/bin/sindri" ./cmd/sindri)
export PATH="${WORK}/bin:${PATH}"

echo "== creating the kind cluster"
kind create cluster --name "${CLUSTER}" --kubeconfig "${KUBECONFIG}" --wait 120s >/dev/null
kind load docker-image --name "${CLUSTER}" sindri:gate >/dev/null
kind_deps
BOOTSTRAP_TOKEN="${SINDRI_TOKEN}"

echo "== the Secret the Helm page's install block creates"
# Everything before `helm install`: the namespace and the sindri-env Secret.
sed '/^helm install/,$d' blocks/install.sh > blocks/secret.sh
SINDRI_TOKEN="${BOOTSTRAP_TOKEN}" bash -euo pipefail blocks/secret.sh >/dev/null

echo "== installing Argo CD ${ARGOCD_VERSION} (core) and a git server"
kubectl create namespace argocd >/dev/null
kubectl -n argocd apply --server-side --force-conflicts \
  -f "https://raw.githubusercontent.com/argoproj/argo-cd/${ARGOCD_VERSION}/manifests/core-install.yaml" >/dev/null
# A full install makes the default project; the core install does not.
retry 60 2 kubectl get crd appprojects.argoproj.io applications.argoproj.io || fail "Argo CD's CRDs did not appear"
retry 60 2 kubectl wait --for=condition=Established crd/appprojects.argoproj.io crd/applications.argoproj.io --timeout=5s
kubectl -n argocd apply -f - >/dev/null <<'YAML'
apiVersion: argoproj.io/v1alpha1
kind: AppProject
metadata: {name: default}
spec:
  sourceRepos: ["*"]
  destinations: [{namespace: "*", server: "*"}]
  clusterResourceWhitelist: [{group: "*", kind: "*"}]
YAML
kubectl create namespace gitops >/dev/null
kubectl -n gitops apply -f - >/dev/null <<YAML
apiVersion: apps/v1
kind: Deployment
metadata: {name: git}
spec:
  selector: {matchLabels: {app: git}}
  template:
    metadata: {labels: {app: git}}
    spec:
      containers:
        - name: git
          image: ${GIT_IMAGE}
          command: [sh, -c]
          args:
            - |
              apk add --no-cache git git-daemon >/dev/null &&
              git init -q --bare /srv/config.git &&
              exec git daemon --export-all --enable=receive-pack --base-path=/srv --reuseaddr --verbose
          ports: [{containerPort: 9418}]
          readinessProbe:
            tcpSocket: {port: 9418}
            periodSeconds: 2
---
apiVersion: v1
kind: Service
metadata: {name: git}
spec:
  selector: {app: git}
  ports: [{port: 9418}]
YAML
kubectl -n gitops rollout status deployment/git --timeout=300s >/dev/null || fail "the git server did not start"
kubectl -n argocd rollout status deployment/argocd-repo-server --timeout=300s >/dev/null || fail "argocd-repo-server did not start"
kubectl -n argocd rollout status deployment/argocd-redis --timeout=300s >/dev/null || fail "argocd-redis did not start"
kubectl -n argocd rollout status statefulset/argocd-application-controller --timeout=300s >/dev/null || fail "the application controller did not start"
kubectl -n gitops port-forward service/git "${GIT_PORT}:9418" >/dev/null 2>&1 &
PIDS+=("$!")
retry 50 0.3 git ls-remote "git://localhost:${GIT_PORT}/config.git" || fail "the git server is not reachable through the port-forward"

# The repository Argo CD reads: the chart, and the page's files.
REPO="${WORK}/platform-config"
mkdir -p "${REPO}/charts" "${REPO}/sindri"
git -C "${REPO}" init -q -b main
git -C "${REPO}" config user.email gate@example.invalid
git -C "${REPO}" config user.name gate
git -C "${REPO}" remote add origin "git://localhost:${GIT_PORT}/config.git"
cp -R "${ROOT}/charts/sindri" "${REPO}/charts/sindri"
cp blocks/values.yaml "${REPO}/sindri/values.yaml"
cat > "${REPO}/sindri/gate.yaml" <<'YAML'
image:
  repository: sindri
  tag: gate
  pullPolicy: Never
YAML
COMMIT=""
push() { # MESSAGE: commit everything and push; COMMIT is the new revision
  git -C "${REPO}" add -A
  git -C "${REPO}" commit -q -m "$1"
  git -C "${REPO}" push -q origin main
  COMMIT="$(git -C "${REPO}" rev-parse HEAD)"
}
push "the chart and the Helm page's values"

as_app() { # FILE: the page's Application, pointed at this cluster's git server and chart
  sed -E -i.bak \
    -e "s#repoURL: ghcr.io/spjdevops/charts#repoURL: ${GIT_URL}#" \
    -e 's#^( *)chart: sindri#\1path: charts/sindri#' \
    -e '/path: charts\/sindri/{n;s#targetRevision: 1.14.0#targetRevision: main#;}' \
    -e "s#https://git.example.com/platform/platform-config.git#${GIT_URL}#g" "$1"
  awk '{print} /- \$config\/sindri\/values.yaml/{print "          - $config/sindri/gate.yaml"}' "$1" > "$1.new"
  mv "$1.new" "$1"
  grep -q 'path: charts/sindri' "$1" && grep -q "repoURL: ${GIT_URL}" "$1" && grep -q gate.yaml "$1" || fail "could not point $1 at this checkout's chart"
  ! grep -q 'ghcr.io/spjdevops/charts\|1\.14\.0\|git.example.com' "$1" || fail "$1 still names the published chart"
}

argo() { kubectl -n argocd "$@"; }
refresh() { argo annotate application sindri argocd.argoproj.io/refresh=hard --overwrite >/dev/null; }
app_json() { argo get application sindri -o json; }
synced() { # COMMIT: the last operation succeeded on that revision, and the app is Synced and Healthy
  app_json | jq -e --arg c "$1" '
    .status.operationState.phase == "Succeeded"
    and ((.status.operationState.syncResult.revisions // []) | index($c) != null)
    and .status.sync.status == "Synced" and .status.health.status == "Healthy"' >/dev/null
}
wait_synced() { # COMMIT
  local _
  for _ in $(seq 1 90); do
    refresh
    synced "$1" && return 0
    sleep 4
  done
  app_json | jq '{sync: .status.sync.status, health: .status.health.status, op: .status.operationState}' >&2
  fail "Argo CD did not sync revision $1"
}
op_failed() { # COMMIT: the last operation failed on that revision
  app_json | jq -e --arg c "$1" '.status.operationState.phase == "Failed" and ((.status.operationState.syncResult.revisions // []) | index($c) != null)' >/dev/null
}
wait_failed() { # COMMIT
  local _
  for _ in $(seq 1 150); do
    refresh
    op_failed "$1" && return 0
    sleep 4
  done
  app_json | jq '{sync: .status.sync.status, health: .status.health.status, op: .status.operationState}' >&2
  fail "the sync of revision $1 did not fail"
}
manual_sync() { # a sync by hand, as `argocd app sync sindri` does
  argo patch application sindri --type merge -p '{"operation":{"initiatedBy":{"username":"gate"},"sync":{}}}' >/dev/null
}
op_started() { app_json | jq -r '.status.operationState.startedAt // ""'; }

SINDRI_SERVER="http://localhost:${FORWARD_PORT}"
forward() { # (re)start the port-forward to Sindri and wait for it
  local p
  for p in "${PIDS[@]:-}"; do [ "${p}" = "${FWD_PID:-}" ] && kill "${p}" 2>/dev/null || true; done
  kubectl -n sindri port-forward service/sindri "${FORWARD_PORT}:8080" >/dev/null 2>&1 &
  FWD_PID="$!"
  PIDS+=("${FWD_PID}")
  retry 100 0.3 curl -fsS "${SINDRI_SERVER}/readyz" || fail "Sindri is not ready through the port-forward"
}
api() { # METHOD PATH [CURL ARGS]: the management API as the bootstrap administrator
  local method="$1" path="$2"
  shift 2
  curl -sS -X "${method}" -H "Authorization: Bearer ${BOOTSTRAP_TOKEN}" "$@" "${SINDRI_SERVER}/api/v1${path}"
}
repos() { api GET /repositories | jq -r '.items[].name' | sort | tr '\n' ' '; }
has_repo() { api GET /repositories | jq -e --arg n "$1" '[.items[].name] | index($n) != null' >/dev/null; }
read_access() { # NAME: the read groups of a repository, comma separated
  api GET /repositories | jq -r --arg n "$1" '.items[] | select(.name == $n) | (.access.read // []) | join(",")'
}
drop_repo() { # NAME: a change made behind Sindri's back, in its database
  kubectl -n deps exec deploy/postgres -- psql -q -U sindri -d sindri -c "DELETE FROM repositories WHERE name = '$1'" >/dev/null
}
no_repo() { # NAME: the list was read, and the repository is not in it
  local list
  list="$(api GET /repositories)" || return 1
  jq -e --arg n "$1" '(.items | type == "array") and ([.items[].name] | index($n) == null)' <<<"${list}" >/dev/null
}
sindri_pod() { kubectl -n sindri get pods -l app.kubernetes.io/name=sindri -o json | jq -r '[.items[] | select(.metadata.deletionTimestamp == null)] | sort_by(.metadata.creationTimestamp) | last | .metadata.uid'; }
pod_changed() { local now; now="$(sindri_pod)" && [ "${now}" != null ] && [ "${now}" != "$1" ]; }

echo "== 1. route 1: the short form in the chart's values"
cp blocks/app "${WORK}/app.yaml"
as_app "${WORK}/app.yaml"
cp blocks/repositories "${REPO}/sindri/repositories.yaml"
push "route 1: repositories.yaml"
kubectl apply -f "${WORK}/app.yaml" >/dev/null
wait_synced "${COMMIT}"
kubectl -n sindri rollout status deployment/sindri --timeout=180s >/dev/null
forward
for r in shop internal-py pypi python; do has_repo "${r}" || fail "route 1: repository ${r} did not reach Sindri; have: $(repos)"; done
stages="$(api GET /lifecycle/stages | jq -r '[.stages[].name] | join(",")')"
[ "${stages}" = "dev,prod" ] || fail "route 1: the stages are '${stages}', want dev,prod"
echo "  the page's repositories and stages reached Sindri: $(repos)"
before_pod="$(sindri_pod)"
# A change in git: one more repository in repositories.yaml.
awk '{print} /^  repos:/{print "    notes: {protocol: oci}"}' "${REPO}/sindri/repositories.yaml" > "${WORK}/r.yaml"
mv "${WORK}/r.yaml" "${REPO}/sindri/repositories.yaml"
push "route 1: add the notes repository"
wait_synced "${COMMIT}"
kubectl -n sindri rollout status deployment/sindri --timeout=180s >/dev/null
retry 60 2 pod_changed "${before_pod}" || fail "route 1: the pod did not restart after the values changed"
forward
retry 30 2 has_repo notes || fail "route 1: the new repository did not reach Sindri; have: $(repos)"
echo "  a values change in git restarted the pod, and notes reached Sindri"

echo "== 2. route 2: manifests in a ConfigMap and a PostSync Job"
SINDRI_SERVER="${SINDRI_SERVER}" SINDRI_TOKEN="${BOOTSTRAP_TOKEN}" bash -euo pipefail blocks/token >/dev/null
[ -s gitops-token ] || fail "the token block wrote no token"
bash -euo pipefail blocks/argo-secret >/dev/null
kubectl -n sindri get secret sindri-apply-token >/dev/null || fail "the Secret block made no Secret"
test ! -e gitops-token || fail "the Secret block left the token file behind"
mkdir -p "${REPO}/sindri-apply/manifests"
cp blocks/argo-manifest "${REPO}/sindri-apply/manifests/search.yaml"
cp blocks/argo-kustomization "${REPO}/sindri-apply/kustomization.yaml"
cp blocks/argo-job "${REPO}/sindri-apply/apply-job.yaml"
set_job_image() { # TAG: the page's kustomization, with this checkout's image
  cp blocks/argo-kustomization "${REPO}/sindri-apply/kustomization.yaml"
  cat >> "${REPO}/sindri-apply/kustomization.yaml" <<YAML
images:
  - name: ghcr.io/spjdevops/sindri
    newName: sindri
    newTag: $1
YAML
}
set_job_image gate
# What kustomize makes of it: the Job's ConfigMap name carries the generated hash.
rendered="$(kubectl kustomize "${REPO}/sindri-apply")"
grep -qE '^ +name: sindri-manifests-[a-z0-9]+$' <<<"${rendered}" || fail "kustomize did not rewrite the Job's ConfigMap name:
${rendered}"
grep -qE '^  name: sindri-apply$' <<<"${rendered}" || fail "kustomize renamed the Job"
echo "  kustomize rewrites the Job's ConfigMap name to $(grep -oE 'sindri-manifests-[a-z0-9]+' <<<"${rendered}" | head -1)"

route2_app() { # FILE: the route 2 Application, with repositories.yaml kept so both routes run
  cp blocks/app-route2 "$1"
  as_app "$1"
  awk '{print} /- \$config\/sindri\/gate.yaml/{print "          - $config/sindri/repositories.yaml"}' "$1" > "$1.new"
  mv "$1.new" "$1"
  grep -q 'sindri/repositories.yaml' "$1" || fail "could not keep repositories.yaml in $1"
}
route2_app "${WORK}/app2.yaml"

if [[ -n "${NOFIX_COMMIT}" ]]; then
  echo "  building an image from ${NOFIX_COMMIT}, which reads hidden directories"
  git -C "${ROOT}" archive "${NOFIX_COMMIT}" | docker build -q -t sindri:nofix --build-arg VERSION=nofix - >/dev/null
  kind load docker-image --name "${CLUSTER}" sindri:nofix >/dev/null
  set_job_image nofix
  push "route 2 without the fix"
  kubectl apply -f "${WORK}/app2.yaml" >/dev/null
  wait_failed "${COMMIT}"
  log="$(kubectl -n sindri logs job/sindri-apply 2>&1 || true)"
  grep -q 'is declared twice' <<<"${log}" || fail "the unfixed Job failed, but not with 'declared twice':
${log}"
  echo "  WITHOUT THE FIX the Job fails and so does the sync: $(grep -m1 'declared twice' <<<"${log}")"
  no_repo search/internal-npm || fail "the unfixed Job created the repository"
  set_job_image gate
  push "route 2 with the fix"
  # The Job is a hook, which Argo CD does not compare, so a changed image alone
  # leaves the Application Synced. A sync by hand runs the hooks.
  manual_sync
else
  push "route 2: the manifests, the Job, and the kustomization"
  kubectl apply -f "${WORK}/app2.yaml" >/dev/null
fi
wait_synced "${COMMIT}"
kubectl -n sindri rollout status deployment/sindri --timeout=180s >/dev/null
forward
retry 30 2 has_repo search/internal-npm || fail "route 2: the manifest did not reach Sindri through the Job; have: $(repos)"
# Route 1's repositories are still there, with their owner.
has_repo shop || fail "route 2 lost route 1's repository shop"
kubectl -n sindri get job sindri-apply >/dev/null 2>&1 && fail "the Job was not deleted after it succeeded (hook-delete-policy)"
echo "  the manifest reached Sindri through the PostSync Job, and the Job was deleted"

# A change to the manifest: a new ConfigMap name, so Argo CD syncs, and the Job runs again.
sed -i.bak 's/read: \[team:search\]/read: [team:search, team:platform]/' "${REPO}/sindri-apply/manifests/search.yaml"
push "route 2: team:platform may read"
wait_synced "${COMMIT}"
access="$(read_access search/internal-npm)"
[ "${access}" = "team:search,team:platform" ] || fail "route 2: the changed manifest did not reach Sindri; read is '${access}'"
echo "  a manifest change in git reached Sindri: read is ${access}"
cms="$(kubectl -n sindri get configmap -o name | grep -c 'configmap/sindri-manifests-' || true)"
[ "${cms}" = 1 ] || fail "expected the old generated ConfigMap to be pruned, found ${cms}"
echo "  the old generated ConfigMap was pruned"

echo "== 3. controls"
echo "  an invalid manifest"
cp "${REPO}/sindri-apply/manifests/search.yaml" "${WORK}/search.good"
printf '  bogus: true\n' >> "${REPO}/sindri-apply/manifests/search.yaml"
if out="$(sindri config check -f "${REPO}/sindri-apply/manifests" 2>&1)"; then fail "config check accepted the invalid manifest"; fi
grep -q 'search.yaml' <<<"${out}" || fail "config check does not name the file: ${out}"
push "route 2: an invalid manifest"
bad="${COMMIT}"
wait_failed "${bad}"
log="$(kubectl -n sindri logs job/sindri-apply 2>&1 || true)"
grep -q 'bogus' <<<"${log}" || fail "the failed Job's log does not say what is wrong:
${log}"
echo "  the sync failed; the Job said: $(grep -m1 bogus <<<"${log}")"
access="$(read_access search/internal-npm)"
[ "${access}" = "team:search,team:platform" ] || fail "the invalid manifest changed Sindri: read is '${access}'"
started="$(op_started)"
sleep 60
refresh
sleep 5
[ "$(op_started)" = "${started}" ] || fail "Argo CD started another sync of the same commit after it failed"
op_failed "${bad}" || fail "the failed operation changed"
echo "  after its retries Argo CD left the failed commit alone, and Sindri kept its state"
cp "${WORK}/search.good" "${REPO}/sindri-apply/manifests/search.yaml"
push "route 2: fix the manifest"
wait_synced "${COMMIT}"
echo "  a fixed commit synced"

echo "  both routes declaring one repository"
# Route 2 declares shop, which route 1 created.
mkdir -p "${WORK}/clash"
cat > "${WORK}/clash/shop.yaml" <<'YAML'
kind: Repository
metadata: {name: shop}
spec: {type: hosted, protocol: oci}
YAML
if out="$(SINDRI_SERVER="${SINDRI_SERVER}" SINDRI_TOKEN="${BOOTSTRAP_TOKEN}" sindri apply -f "${WORK}/clash" 2>&1)"; then fail "apply took over a repository the chart's values own"; fi
grep -q 'MANAGED_ELSEWHERE' <<<"${out}" || fail "the refusal does not say MANAGED_ELSEWHERE: ${out}"
echo "  apply for shop: ${out##*: }"
# A repository the API created is refused by apply as well.
api POST /repositories -H 'Content-Type: application/json' -d '{"name":"by-hand","type":"hosted","protocol":"oci"}' >/dev/null
has_repo by-hand || fail "the API did not create by-hand"
sed 's/shop/by-hand/' "${WORK}/clash/shop.yaml" > "${WORK}/clash/by-hand.yaml"
rm "${WORK}/clash/shop.yaml"
if out="$(SINDRI_SERVER="${SINDRI_SERVER}" SINDRI_TOKEN="${BOOTSTRAP_TOKEN}" sindri apply -f "${WORK}/clash" 2>&1)"; then fail "apply took over a repository the API created"; fi
grep -q 'MANAGED_ELSEWHERE' <<<"${out}" || fail "the refusal for by-hand does not say MANAGED_ELSEWHERE: ${out}"
echo "  apply for a repository made by hand: refused too"
# The chart's values declare a repository that sindri apply created.
printf 'kind: Repository\nmetadata: {name: claimed}\nspec: {type: hosted, protocol: oci}\n' > "${WORK}/clash/claimed.yaml"
rm "${WORK}/clash/by-hand.yaml"
SINDRI_SERVER="${SINDRI_SERVER}" SINDRI_TOKEN="${BOOTSTRAP_TOKEN}" sindri apply -f "${WORK}/clash" >/dev/null
has_repo claimed || fail "apply did not create claimed"
good_values="$(cat "${REPO}/sindri/repositories.yaml")"
awk '{print} /^  repos:/{print "    claimed: {protocol: oci}"}' "${REPO}/sindri/repositories.yaml" > "${WORK}/r.yaml"
mv "${WORK}/r.yaml" "${REPO}/sindri/repositories.yaml"
push "route 1: declare a repository sindri apply owns"
seen=""
for _ in $(seq 1 60); do
  refresh
  seen="$(kubectl -n sindri logs -l app.kubernetes.io/name=sindri --tail=50 --prefix 2>/dev/null | grep -m1 'is managed by sindri apply, not by serve --config' || true)"
  [ -n "${seen}" ] && break
  seen="$(kubectl -n sindri logs -l app.kubernetes.io/name=sindri --previous --tail=50 --prefix 2>/dev/null | grep -m1 'is managed by sindri apply, not by serve --config' || true)"
  [ -n "${seen}" ] && break
  sleep 4
done
[ -n "${seen}" ] || fail "no pod said the repository is managed by sindri apply, for a repository both routes declare"
echo "  the new pod refused to start: ${seen#*reconciling configuration: }"
ready="$(kubectl -n sindri get deployment sindri -o jsonpath='{.status.readyReplicas}')"
[ "${ready}" = 1 ] || fail "expected the old pod to keep serving, ready replicas: '${ready}'"
curl -fsS "${SINDRI_SERVER}/readyz" >/dev/null 2>&1 || forward
has_repo shop || fail "the old pod stopped serving while the new one failed"
echo "  the old pod kept serving"
printf '%s\n' "${good_values}" > "${REPO}/sindri/repositories.yaml"
push "route 1: remove the clash"
# The sync stays Running, waiting for the Deployment to become healthy, and a
# newer commit is not synced until it ends. Ending it is `argocd app terminate-op`.
for _ in 1 2 3 4 5 6; do refresh; sleep 5; done
app_json | jq -e --arg c "${COMMIT}" '.status.operationState.phase == "Running" and ((.status.operationState.operation.sync.revisions // []) | index($c) == null)' >/dev/null ||
  fail "the sync of the clashing commit is not Running: $(app_json | jq -c '.status.operationState | {phase, message}')"
echo "  the sync of the clash stays Running, and the fixing commit waits for it"
argo patch application sindri --type merge -p '{"status":{"operationState":{"phase":"Terminating"}}}' >/dev/null
wait_synced "${COMMIT}"
kubectl -n sindri rollout status deployment/sindri --timeout=180s >/dev/null
forward
echo "  removing the name restored the rollout"

echo "  drift made on the server"
SINDRI_SERVER="${SINDRI_SERVER}" SINDRI_TOKEN="${BOOTSTRAP_TOKEN}" sindri diff -f "${REPO}/sindri-apply/manifests" >/dev/null 2>&1 || fail "before the drift, diff reports a difference"
# Someone applies another copy of the manifests by hand.
mkdir -p "${WORK}/byhand"
sed 's/, team:platform\]/]/' "${REPO}/sindri-apply/manifests/search.yaml" > "${WORK}/byhand/search.yaml"
SINDRI_SERVER="${SINDRI_SERVER}" SINDRI_TOKEN="${BOOTSTRAP_TOKEN}" sindri apply -f "${WORK}/byhand" >/dev/null || fail "the apply by hand failed"
[ "$(read_access search/internal-npm)" = "team:search" ] || fail "the apply by hand changed nothing"
out="$(SINDRI_SERVER="${SINDRI_SERVER}" SINDRI_TOKEN="${BOOTSTRAP_TOKEN}" sindri diff -f "${REPO}/sindri-apply/manifests" 2>"${WORK}/diff.err")" && fail "diff exited 0 although the server drifted"
grep -q '^update     search/internal-npm' <<<"${out}" || fail "diff does not print the change: ${out}"
grep -qx 'drift detected' "${WORK}/diff.err" || fail "diff's standard error is not 'drift detected': $(cat "${WORK}/diff.err")"
echo "  diff exits 1 and prints: $(grep -m1 'search/internal-npm' <<<"${out}")"
refresh
sleep 5
app_json | jq -e '.status.sync.status == "Synced" and .status.health.status == "Healthy"' >/dev/null || fail "Argo CD saw the change made in Sindri"
echo "  Argo CD still reports Synced and Healthy"
manual_sync
restored() { [ "$(read_access search/internal-npm)" = "team:search,team:platform" ]; }
retry 60 3 restored || fail "a manual sync did not restore the repository"
echo "  a manual sync ran the Job, and the manifest's access is back"
# Route 1 has no drift check: diff is refused for what the chart's values own.
mkdir -p "${WORK}/route1"
printf 'kind: Repository\nmetadata: {name: shop}\nspec: {type: hosted, protocol: oci}\n' > "${WORK}/route1/shop.yaml"
if out="$(SINDRI_SERVER="${SINDRI_SERVER}" SINDRI_TOKEN="${BOOTSTRAP_TOKEN}" sindri diff -f "${WORK}/route1" 2>&1)"; then fail "diff accepted a repository the chart's values own"; fi
grep -q 'MANAGED_ELSEWHERE' <<<"${out}" || fail "diff on route 1's repository does not say MANAGED_ELSEWHERE: ${out}"
echo "  diff is refused for a repository of route 1"
# An automated sync with nothing to do runs no hook: no operation starts on a refresh.
started="$(op_started)"
refresh
sleep 20
[ "$(op_started)" = "${started}" ] || fail "a refresh of an in-sync Application started a sync"
echo "  a refresh with nothing out of sync starts no sync, so no hook runs"

echo "== 4. the CI commands"
mkdir -p ci/manifests
cd ci
cp ../blocks/ci-manifest manifests/payments.yaml
export SINDRI_SERVER
SINDRI_TOKEN="${BOOTSTRAP_TOKEN}" bash -euo pipefail ../blocks/token-namespace >/dev/null
[ -s payments-token ] || fail "the namespace token block wrote no token"
PAYMENTS_TOKEN="$(cat payments-token)"
export SINDRI_TOKEN="${PAYMENTS_TOKEN}"
bash -euo pipefail ../blocks/ci-check >/dev/null || fail "config check failed on the page's manifest"
echo "  config check passed"
if bash -euo pipefail ../blocks/ci-diff >diff.out 2>diff.err; then fail "diff exited 0 before the first apply"; fi
grep -q 'create     payments/internal-py' diff.out || fail "diff before apply: $(cat diff.out)"
echo "  diff before the first apply exits 1: $(head -1 diff.out)"
bash -euo pipefail ../blocks/ci-apply > apply.out || fail "apply failed"
grep -q 'created    payments/internal-py' apply.out || fail "apply output: $(cat apply.out)"
has_repo payments/internal-py || fail "apply did not create payments/internal-py"
bash -euo pipefail ../blocks/ci-diff > diff.out || fail "diff after apply is not clean"
echo "  apply created the repository, and diff is clean: $(cat diff.out)"
script_out="$(bash -euo pipefail ../blocks/ci-diff-script)"
[ "${script_out}" = "in sync" ] || fail "the diff script said: ${script_out}"
# A server-side change: someone deletes the repository.
drop_repo payments/internal-py
no_repo payments/internal-py || fail "could not remove payments/internal-py behind Sindri's back"
status=0
script_out="$(bash -euo pipefail ../blocks/ci-diff-script)" || status=$?
[ "${status}" = 1 ] || fail "the diff script exited ${status} on drift, want 1"
grep -q '^DRIFT:' <<<"${script_out}" && grep -q 'create     payments/internal-py' <<<"${script_out}" || fail "the diff script did not report the drift: ${script_out}"
echo "  the script reports drift: $(grep -m1 payments <<<"${script_out}")"
# A wrong token is an error, and standard output stays empty.
status=0
script_out="$(SINDRI_TOKEN=wrong bash -euo pipefail ../blocks/ci-diff-script 2>&1)" || status=$?
[ "${status}" = 2 ] || fail "the diff script exited ${status} with a wrong token, want 2"
grep -q '^diff failed:' <<<"${script_out}" || fail "a wrong token was not reported as a failure: ${script_out}"
SINDRI_TOKEN=wrong sindri diff -f manifests/ >diff.out 2>diff.err && fail "diff exited 0 with a wrong token"
[ ! -s diff.out ] || fail "diff printed on standard output with a wrong token: $(cat diff.out)"
grep -qx 'drift detected' diff.err && fail "a wrong token was reported as drift"
echo "  a wrong token is refused, and diff exits 1 with no output: $(head -1 diff.err)"
# The namespace token is limited to its namespace.
if out="$(SINDRI_TOKEN="${PAYMENTS_TOKEN}" sindri apply -f "${REPO}/sindri-apply/manifests" 2>&1)"; then fail "a payments token applied the search namespace"; fi
echo "  a token scoped to payments applying search: $(tr '\n' ' ' <<<"${out}")"
# The container image form, against the same drift. It joins the kind network
# and reaches Sindri on a NodePort.
kubectl apply -f - >/dev/null <<YAML
apiVersion: v1
kind: Service
metadata: {name: gate, namespace: sindri}
spec:
  type: NodePort
  selector: {app.kubernetes.io/name: sindri, app.kubernetes.io/instance: sindri}
  ports: [{port: 8080, targetPort: 8080, nodePort: ${NODE_PORT}}]
YAML
NODE_IP="$(docker inspect -f '{{.NetworkSettings.Networks.kind.IPAddress}}' "${NODE}")"
[ -n "${NODE_IP}" ] || fail "no address for the kind node"
chmod -R a+rX "${WORK}/ci"
sed -E -e 's#ghcr.io/spjdevops/sindri:1.14.0#sindri:gate#' -e 's#^docker run --rm#docker run --rm --network kind#' ../blocks/container > container.sh
grep -q 'sindri:gate' container.sh && grep -q -- '--network kind' container.sh || fail "could not point the docker run block at the local image"
# kube-proxy takes a moment to route a new NodePort, so the first tries may be refused.
out=""
for _ in $(seq 1 20); do
  out="$(SINDRI_SERVER="http://${NODE_IP}:${NODE_PORT}" bash -euo pipefail container.sh 2>&1)" && break
  sleep 3
done
grep -q 'created    payments/internal-py' <<<"${out}" || fail "the container form failed: ${out}"
has_repo payments/internal-py || fail "the container form did not recreate payments/internal-py"
echo "  the container image form applied: $(head -1 <<<"${out}")"
# Removing a file from git: orphaned until --prune.
rm manifests/payments.yaml
printf 'kind: Repository\nmetadata: {name: other, namespace: payments}\nspec: {type: hosted, protocol: pypi}\n' > manifests/other.yaml
if bash -euo pipefail ../blocks/ci-diff >diff.out 2>diff.err; then fail "diff is clean although a repository is no longer listed"; fi
grep -q 'orphaned   payments/internal-py' diff.out || fail "diff does not report the orphan: $(cat diff.out)"
bash -euo pipefail ../blocks/ci-apply > apply.out
grep -q 'orphaned   payments/internal-py' apply.out || fail "apply does not report the orphan: $(cat apply.out)"
has_repo payments/internal-py || fail "apply deleted a repository without --prune"
bash -euo pipefail ../blocks/ci-prune > prune.out || fail "apply --prune failed"
grep -q 'pruned     payments/internal-py' prune.out || fail "prune output: $(cat prune.out)"
no_repo payments/internal-py || fail "--prune did not delete payments/internal-py"
has_repo search/internal-npm || fail "--prune in the payments namespace deleted another namespace's repository"
echo "  without --prune the repository stays orphaned; with it, it is deleted, and search/internal-npm is untouched"
# The last repository of a namespace goes unnoticed: nothing names payments any more.
rm manifests/other.yaml
cp "${REPO}/sindri-apply/manifests/search.yaml" manifests/search.yaml
SINDRI_TOKEN="${BOOTSTRAP_TOKEN}" bash -euo pipefail ../blocks/ci-prune > prune.out || fail "apply --prune of another namespace failed"
has_repo payments/other || fail "--prune deleted the last repository of a namespace the manifests do not name"
grep -q payments prune.out && fail "apply reported a namespace the manifests do not name: $(cat prune.out)"
echo "  the last repository of a namespace is neither reported nor pruned, as the page says"

echo "PASS: both Argo CD routes delivered configuration, the controls held, and the CI commands worked"

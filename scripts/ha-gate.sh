#!/usr/bin/env bash
# High-availability gate (M13): a chunked push through a load balancer across
# three replicas, a push that outlives a rolling restart, and a worker-only pod
# draining the queue, all by the commands docs/deploy/helm.md writes.
#
#   ./scripts/ha-gate.sh
#
# Needs Docker, kind, kubectl, helm, and openssl. The values and commands come
# from the page's <!-- helm:... --> markers, as in helm-gate.sh.
#
# The story, in order:
#   1. Install the previous release's published chart and image by the page's
#      install block: one replica, as every chart before 1.12 ran. Push an image.
#   2. Upgrade to this checkout's chart and image by the page's ha-upgrade block,
#      behind ingress-nginx: three --api-only pods and one --worker-only pod. The
#      image pushed before must still be served.
#   3. Through the Ingress, which picks an endpoint per request, push a blob in
#      many chunks, each a separate connection. The per-pod request counters
#      must show the chunks reached more than one replica, and the blob must read
#      back with its digest.
#   4. Start a chunked push, restart every API pod with a rolling restart while
#      sending chunks, then finish it. No request may fail.
#   5. The instances table lists three api and one worker process, all with one
#      configuration hash. The System page shows them, and a UI asset (also under
#      another version's URL) is served by every replica.
#   6. With the worker scaled to zero, a garbage collection job stays queued
#      (the API pods run no worker); with one worker pod, it succeeds.
#
# SINDRI_GATE_IMAGE tests an image that is already built. SINDRI_GATE_PREVIOUS
# names the release to upgrade from (default: the newest v* tag).
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=lib/kind-deps.sh
source "${ROOT}/scripts/lib/kind-deps.sh"
DOC="${ROOT}/docs/deploy/helm.md"
CHART="${ROOT}/charts/sindri"
CLUSTER="sindri-ha-gate"
NODE="${CLUSTER}-control-plane"
CRANE_IMAGE="gcr.io/go-containerregistry/crane@sha256:ce0d9cffa63d62c547b7df1cad9875fe90e8f7e2413870f0b50ca03839f56901"
CURL_IMAGE="curlimages/curl:8.11.1"
SOURCE_IMAGE="alpine:3.20"
INGRESS_NGINX="controller-v1.15.1"
INGRESS_HOST="sindri.example.com"
IMAGE="${SINDRI_GATE_IMAGE:-}"
# Releases only: a pre-release or a local tag may have no published chart.
PREVIOUS="${SINDRI_GATE_PREVIOUS:-$(git -C "${ROOT}" tag --list 'v[0-9]*' --sort=-v:refname | grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' | head -1)}"
PREVIOUS="${PREVIOUS#v}"
WORK="$(mktemp -d)"
MiB=$((1024 * 1024))

cleanup() {
  kind delete cluster --name "${CLUSTER}" >/dev/null 2>&1 || true
  rm -rf "${WORK}"
}
trap cleanup EXIT
cleanup
mkdir -p "${WORK}"

fail() { echo "ha gate: $*" >&2; exit 1; }
for tool in docker kind kubectl helm openssl; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done
test -n "${PREVIOUS}" || fail "no previous release to upgrade from; set SINDRI_GATE_PREVIOUS"

block() {
  awk -v begin="<!-- helm:$1 -->" -v end="<!-- /helm:$1 -->" \
    '$0==begin{f=1;next}$0==end{f=0}f' "${DOC}" | sed '1d;$d'
}

echo "== extracting the page's values and commands"
cd "${WORK}"
block values > values.yaml
block ingress > ingress.yaml
block ha > ha.yaml
block tls > tls.sh
block install > install.sh
block ha-upgrade > ha-upgrade.sh
for f in values.yaml ingress.yaml ha.yaml tls.sh install.sh ha-upgrade.sh; do
  test -s "${f}" || fail "the page has no ${f%.*} block"
done
for f in install.sh ha-upgrade.sh; do
  grep -q 'oci://ghcr.io/spjdevops/charts/sindri --version ' "${f}" \
    || fail "${f} does not install the published chart"
done
grep -q -- '--values ha.yaml' ha-upgrade.sh || fail "the ha-upgrade block does not use ha.yaml"
# The install is the previous release, published chart and image both. The
# upgrade is this checkout.
sed -E -i.bak "s#(oci://ghcr.io/spjdevops/charts/sindri --version )[^ ]+#\1${PREVIOUS}#" install.sh
sed -E -i.bak "s#oci://ghcr.io/spjdevops/charts/sindri --version [^ ]+#${CHART} --set image.repository=sindri --set image.tag=gate --set image.pullPolicy=Never#" ha-upgrade.sh

if [[ -z "${IMAGE}" ]]; then
  echo "== building the Sindri image from this checkout"
  docker build -q -t sindri:gate --build-arg VERSION=ha-gate "${ROOT}" >/dev/null
  IMAGE=sindri:gate
fi
docker tag "${IMAGE}" sindri:gate

echo "== creating the kind cluster"
kind create cluster --name "${CLUSTER}" --wait 120s >/dev/null
export KUBECONFIG="${WORK}/kubeconfig"
kind get kubeconfig --name "${CLUSTER}" > "${KUBECONFIG}"
kind load docker-image --name "${CLUSTER}" sindri:gate >/dev/null

kind_deps

echo "== installing ingress-nginx (${INGRESS_NGINX})"
kubectl label node "${NODE}" ingress-ready=true >/dev/null
kubectl apply -f "https://raw.githubusercontent.com/kubernetes/ingress-nginx/${INGRESS_NGINX}/deploy/static/provider/kind/deploy.yaml" >/dev/null
kubectl -n ingress-nginx rollout status deployment/ingress-nginx-controller --timeout=300s >/dev/null
kubectl -n ingress-nginx wait --for=condition=complete job --all --timeout=120s >/dev/null 2>&1 || true
wait_ingress_webhook

NODE_IP="$(docker inspect -f '{{.NetworkSettings.Networks.kind.IPAddress}}' "${NODE}")"
mkdir -p "${WORK}/crane" "${WORK}/data"
chmod 777 "${WORK}/crane"
crane() {
  docker run --rm -i --network kind --add-host "${INGRESS_HOST}:${NODE_IP}" \
    -e DOCKER_CONFIG=/cfg -v "${WORK}/crane:/cfg" "${CRANE_IMAGE}" --insecure "$@"
}
# curl_ingress ARGS...: one request, so one connection, through the Ingress. The
# data directory is mounted at /data.
curl_ingress() {
  docker run --rm --network kind --add-host "${INGRESS_HOST}:${NODE_IP}" \
    -v "${WORK}/data:/data:ro" "${CURL_IMAGE}" -ks "$@"
}
api() { curl_ingress -H "Authorization: Bearer ${SINDRI_TOKEN}" "$@"; }

echo "== installing Sindri ${PREVIOUS}, the published chart, by the page's commands"
bash -euo pipefail install.sh >/dev/null
test "$(kubectl -n sindri get deployment sindri -o jsonpath='{.spec.replicas}')" = 1 \
  || fail "the previous release does not run one replica"

kubectl -n sindri expose deployment sindri --type=NodePort --name=gate --port=8080 >/dev/null
PORT="$(kubectl -n sindri get service gate -o jsonpath='{.spec.ports[0].nodePort}')"
BEFORE="${NODE}:${PORT}/gate/before:1"
printf '%s' "${SINDRI_TOKEN}" | crane auth login "${NODE}:${PORT}" -u admin --password-stdin >/dev/null 2>&1
crane copy "${SOURCE_IMAGE}" "${BEFORE}" 2>"${WORK}/crane.log" || { cat "${WORK}/crane.log" >&2; fail "crane push before the upgrade"; }
source_digest="$(crane digest "${SOURCE_IMAGE}")"

echo "== upgrading to three API pods and a worker, by the page's commands"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=${INGRESS_HOST}" \
  -addext "subjectAltName=DNS:${INGRESS_HOST}" -keyout privkey.pem -out fullchain.pem 2>/dev/null
bash -euo pipefail tls.sh >/dev/null
bash -euo pipefail ha-upgrade.sh >/dev/null
kubectl -n sindri rollout status deployment/sindri --timeout=300s >/dev/null
kubectl -n sindri rollout status deployment/sindri-worker --timeout=300s >/dev/null

API_SELECTOR="app.kubernetes.io/name=sindri,app.kubernetes.io/instance=sindri"
WORKER_SELECTOR="app.kubernetes.io/name=sindri-worker,app.kubernetes.io/instance=sindri"
# api_pods: the running API pods, one name per line. Pods still terminating
# after a rollout are left out; callers wait for the rollout first.
api_pods() {
  kubectl -n sindri get pods -l "${API_SELECTOR}" --field-selector=status.phase=Running \
    -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.metadata.deletionTimestamp}{"\n"}{end}' \
    | awk 'NF == 1 {print $1}'
}
for _ in $(seq 1 60); do
  [ "$(api_pods | wc -l | tr -d ' ')" = 3 ] && break
  sleep 2
done
test "$(api_pods | wc -l | tr -d ' ')" = 3 || fail "want three API pods, got: $(api_pods | tr '\n' ' ')"
args="$(kubectl -n sindri get deployment sindri -o jsonpath='{.spec.template.spec.containers[0].args}')"
[[ "${args}" == *--api-only* ]] || fail "the API pods run ${args}, want --api-only"
args="$(kubectl -n sindri get deployment sindri-worker -o jsonpath='{.spec.template.spec.containers[0].args}')"
[[ "${args}" == *--worker-only* ]] || fail "the worker pod runs ${args}, want --worker-only"
test "$(kubectl -n sindri get pdb sindri -o jsonpath='{.spec.maxUnavailable}')" = 1 \
  || fail "no PodDisruptionBudget with maxUnavailable 1"
# The Service must route to the API pods only: a worker answers 404 to /v2.
# Terminating pods stay in the slices for a while, so compare ready endpoints.
for _ in $(seq 1 30); do
  endpoints="$(kubectl -n sindri get endpointslices -l kubernetes.io/service-name=sindri \
    -o jsonpath='{range .items[*].endpoints[?(@.conditions.ready==true)]}{.targetRef.name}{"\n"}{end}' | sort)"
  [ "${endpoints}" = "$(api_pods | sort)" ] && break
  sleep 2
done
test "${endpoints}" = "$(api_pods | sort)" || fail "the Service routes to ${endpoints}, want the API pods"
for pod in $(kubectl -n sindri get pods -l "${WORKER_SELECTOR}" -o jsonpath='{.items[*].metadata.name}'); do
  if grep -qx "${pod}" <<<"${endpoints}"; then fail "the Service routes to the worker pod ${pod}"; fi
done

for _ in $(seq 1 60); do
  [ "$(curl_ingress -o /dev/null -w '%{http_code}' "https://${INGRESS_HOST}/v2/")" = 401 ] && break
  sleep 2
done
printf '%s' "${SINDRI_TOKEN}" | crane auth login "${INGRESS_HOST}" -u admin --password-stdin >/dev/null 2>&1

echo "== the image pushed to ${PREVIOUS} is served after the upgrade"
got="$(crane digest "${INGRESS_HOST}/gate/before:1")"
test "${got}" = "${source_digest}" || fail "pushed ${source_digest} before the upgrade, now served ${got}"

# --- a chunked upload, one request per connection --------------------------

# start_upload REPO: POST and print the upload's Location.
start_upload() {
  local location
  location="$(api -D - -o /dev/null -X POST "https://${INGRESS_HOST}/v2/$1/blobs/uploads/" \
    | tr -d '\r' | sed -n 's/^[Ll]ocation: //p')"
  [[ "${location}" == /v2/$1/blobs/uploads/* ]] || fail "POST to $1 gave location '${location}'"
  printf '%s' "${location}"
}

# send_chunk LOCATION FILE OFFSET: PATCH FILE as the bytes from OFFSET, print the
# next Location. Any status but 202 fails the gate.
send_chunk() {
  local size end out code location
  size="$(wc -c < "${WORK}/data/$2" | tr -d ' ')"
  end=$(($3 + size - 1))
  # No Expect: over HTTP/1.1 a 100 Continue would be the first status line.
  out="$(api -D - -o /dev/null -X PATCH -H 'Expect:' -H 'Content-Type: application/octet-stream' \
    -H "Content-Range: $3-${end}" --data-binary "@/data/$2" "https://${INGRESS_HOST}$1" | tr -d '\r')"
  code="$(sed -n '1s/^HTTP\/[0-9.]* \([0-9]*\).*/\1/p' <<<"${out}")"
  test "${code}" = 202 || fail "PATCH $2 at ${3} answered ${code}: ${out}"
  location="$(sed -n 's/^[Ll]ocation: //p' <<<"${out}")"
  test -n "${location}" || fail "PATCH $2 gave no location"
  printf '%s' "${location}"
}

# finish_upload LOCATION DIGEST [FILE]: PUT, with FILE as the last chunk.
finish_upload() {
  local sep="?" code
  [[ "$1" == *\?* ]] && sep="&"
  if [ -n "${3:-}" ]; then
    code="$(api -o /dev/null -w '%{http_code}' -X PUT -H 'Content-Type: application/octet-stream' \
      --data-binary "@/data/$3" "https://${INGRESS_HOST}$1${sep}digest=$2")"
  else
    code="$(api -o /dev/null -w '%{http_code}' -X PUT "https://${INGRESS_HOST}$1${sep}digest=$2")"
  fi
  test "${code}" = 201 || fail "PUT ${2} answered ${code}"
}

# check_blob REPO DIGEST: the blob reads back through the Ingress with its digest.
check_blob() {
  local got
  got="$(api "https://${INGRESS_HOST}/v2/$1/blobs/$2" | openssl dgst -sha256 | awk '{print $NF}')"
  test "sha256:${got}" = "$2" || fail "blob $2 in $1 reads back as sha256:${got}"
}

# upload_requests POD: PATCH and PUT requests the pod has answered, from its
# own /metrics through the API server's pod proxy.
upload_requests() {
  kubectl get --raw "/api/v1/namespaces/sindri/pods/$1:8080/proxy/metrics" \
    | awk '/^sindri_http_requests_total\{/ && /method="(PATCH|PUT)"/ {n += $NF} END {printf "%d", n}'
}

echo "== a chunked push through the Ingress, across the replicas"
# 24 MiB in chunks of several sizes: some above S3's 5 MiB part minimum, some
# below, so both parts and the staged tail move between replicas.
dd if=/dev/urandom of="${WORK}/data/blob" bs="${MiB}" count=24 2>/dev/null
digest="sha256:$(openssl dgst -sha256 < "${WORK}/data/blob" | awk '{print $NF}')"
sizes=(6 1 2 7 1 1 3 3)  # MiB, 24 in all; the last one goes in the PUT
offset=0
i=0
for mib in "${sizes[@]}"; do
  dd if="${WORK}/data/blob" of="${WORK}/data/chunk-${i}" bs="${MiB}" skip=$((offset / MiB)) count="${mib}" 2>/dev/null
  offset=$((offset + mib * MiB))
  i=$((i + 1))
done
test "${offset}" = $((24 * MiB)) || fail "the chunk sizes add up to ${offset}"

# macOS ships bash 3.2, which has no associative arrays: one file per pod.
mkdir -p "${WORK}/counts"
for pod in $(api_pods); do upload_requests "${pod}" > "${WORK}/counts/${pod}"; done

location="$(start_upload gate/chunked)"
offset=0
last=$((${#sizes[@]} - 1))
for i in $(seq 0 $((last - 1))); do
  location="$(send_chunk "${location}" "chunk-${i}" "${offset}")"
  offset=$((offset + sizes[i] * MiB))
done
finish_upload "${location}" "${digest}" "chunk-${last}"
check_blob gate/chunked "${digest}"

reached=0
for pod in $(api_pods); do
  n=$(($(upload_requests "${pod}") - $(cat "${WORK}/counts/${pod}" 2>/dev/null || echo 0)))
  echo "   ${pod}: ${n} upload requests"
  [ "${n}" -gt 0 ] && reached=$((reached + 1))
done
[ "${reached}" -ge 2 ] || fail "the chunks reached ${reached} replica(s); the Ingress did not spread them"

echo "== a real client pushes and pulls through the Ingress"
crane copy "${SOURCE_IMAGE}" "${INGRESS_HOST}/gate/after:1" 2>"${WORK}/crane.log" || { cat "${WORK}/crane.log" >&2; fail "crane push through the Ingress"; }
test "$(crane digest "${INGRESS_HOST}/gate/after:1")" = "${source_digest}" || fail "crane push through the Ingress"

echo "== a chunked push outlives a rolling restart of every API pod"
dd if=/dev/urandom of="${WORK}/data/one" bs="${MiB}" count=1 2>/dev/null
old_pods="$(api_pods | sort)"
location="$(start_upload gate/rolling)"
cat "${WORK}/data/one" > "${WORK}/data/rolling"
location="$(send_chunk "${location}" one 0)"
offset="${MiB}"
kubectl -n sindri rollout restart deployment/sindri >/dev/null
sent=1
# Keep sending chunks while the pods are replaced; each must be accepted.
while ! kubectl -n sindri rollout status deployment/sindri --timeout=1s >/dev/null 2>&1; do
  location="$(send_chunk "${location}" one "${offset}")"
  cat "${WORK}/data/one" >> "${WORK}/data/rolling"
  offset=$((offset + MiB))
  sent=$((sent + 1))
  [ "${sent}" -lt 400 ] || fail "the rollout did not finish"
done
# Once more on the new pods only, after the old ones are gone.
for pod in ${old_pods}; do kubectl -n sindri wait --for=delete "pod/${pod}" --timeout=120s >/dev/null 2>&1 || true; done
location="$(send_chunk "${location}" one "${offset}")"
cat "${WORK}/data/one" >> "${WORK}/data/rolling"
sent=$((sent + 1))
rolling_digest="sha256:$(openssl dgst -sha256 < "${WORK}/data/rolling" | awk '{print $NF}')"
finish_upload "${location}" "${rolling_digest}"
check_blob gate/rolling "${rolling_digest}"
new_pods="$(api_pods | sort)"
test -z "$(comm -12 <(echo "${old_pods}") <(echo "${new_pods}"))" \
  || fail "some API pods were not replaced: $(comm -12 <(echo "${old_pods}") <(echo "${new_pods}"))"
echo "   ${sent} chunks sent across the restart, every one accepted"

echo "== the instances table: three api processes and one worker, one configuration"
psql() { kubectl -n deps exec deploy/postgres -- psql -U sindri -d sindri -Atc "$1"; }
live="stopped_at IS NULL AND last_seen_at > now() - interval '1 minute'"
for _ in $(seq 1 30); do
  modes="$(psql "SELECT mode, count(*) FROM instances WHERE ${live} GROUP BY mode ORDER BY mode")"
  [ "${modes}" = $'api|3\nworker|1' ] && break
  sleep 2
done
test "${modes}" = $'api|3\nworker|1' || fail "live instances by mode: ${modes}"
hashes="$(psql "SELECT count(DISTINCT config_hash) FROM instances WHERE ${live}")"
test "${hashes}" = 1 || fail "the live instances have ${hashes} configuration hashes, want 1"

echo "== the UI: the System page and its assets, through the Ingress, across the replicas"
# ui_requests POD: UI requests the pod has answered, from its own /metrics.
ui_requests() {
  kubectl get --raw "/api/v1/namespaces/sindri/pods/$1:8080/proxy/metrics" \
    | awk '/^sindri_http_requests_total\{/ && /route="\/ui/ {n += $NF} END {printf "%d", n}'
}
mkdir -p "${WORK}/ui-counts"
for pod in $(api_pods); do ui_requests "${pod}" > "${WORK}/ui-counts/${pod}"; done
# A bearer token is admitted by the UI's guard, so no sign-in is needed. Twelve
# page and asset requests go through the Ingress, which picks a pod for each.
for _ in $(seq 1 6); do
  page="$(api "https://${INGRESS_HOST}/ui/system")"
  grep -q '<h2 class="section-title">Instances</h2>' <<<"${page}" || fail "the System page has no Instances table"
  grep -q 'worker' <<<"${page}" || fail "the System page lists no worker instance"
done
home="$(api "https://${INGRESS_HOST}/ui/")"
href="$(sed -n 's/.*<link rel="stylesheet" href="\([^"]*\)".*/\1/p' <<<"${home}" | head -1)"
test -n "${href}" || fail "the UI page links no stylesheet"
for _ in $(seq 1 6); do
  code="$(api -o /dev/null -w '%{http_code}' "https://${INGRESS_HOST}${href}")"
  test "${code}" = 200 || fail "${href} answered ${code}"
done
# An asset URL from a replica of another version still gets the current bytes,
# uncached, so a page mid-rollout is not left unstyled.
other="$(sed -E 's#/static/[^/]+/#/static/0000000000/#' <<<"${href}")"
out="$(api -D - -o /dev/null "https://${INGRESS_HOST}${other}" | tr -d '\r')"
grep -q '^HTTP/[0-9.]* 200' <<<"${out}" || fail "${other} did not answer 200: ${out}"
grep -qi '^cache-control: no-store' <<<"${out}" || fail "${other} is cacheable: ${out}"
ui_reached=0
for pod in $(api_pods); do
  n=$(($(ui_requests "${pod}") - $(cat "${WORK}/ui-counts/${pod}" 2>/dev/null || echo 0)))
  echo "   ${pod}: ${n} UI requests"
  [ "${n}" -gt 0 ] && ui_reached=$((ui_reached + 1))
done
[ "${ui_reached}" -ge 2 ] || fail "the UI requests reached ${ui_reached} replica(s); the Ingress did not spread them"

echo "== the worker-only pod drains the queue, and the API pods do not"
kubectl -n sindri scale deployment/sindri-worker --replicas=0 >/dev/null
kubectl -n sindri wait --for=delete pod -l "${WORKER_SELECTOR}" --timeout=120s >/dev/null
job="$(api -X POST "https://${INGRESS_HOST}/api/v1/gc" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')"
test -n "${job}" || fail "POST /api/v1/gc returned no job id"
job_state() { api "https://${INGRESS_HOST}/api/v1/jobs/${job}" | sed -n 's/.*"state":"\([a-z]*\)".*/\1/p'; }
sleep 20
state="$(job_state)"
# A collection already running would be returned instead (the dedupe key), so
# "running" here can also mean one was in flight when the worker stopped.
test "${state}" = queued || fail "with no worker pod, job ${job} is ${state}, want queued: did an API pod claim it?"
kubectl -n sindri scale deployment/sindri-worker --replicas=1 >/dev/null
for _ in $(seq 1 60); do
  state="$(job_state)"
  [ "${state}" = succeeded ] && break
  sleep 2
done
test "${state}" = succeeded || fail "the worker pod did not finish job ${job}: ${state}"

echo "HA gate passed: upgraded ${PREVIOUS} to three API pods and a worker, spread a chunked push over ${reached} replicas, kept a push alive across a rolling restart (${sent} chunks), and drained the queue from the worker pod only"

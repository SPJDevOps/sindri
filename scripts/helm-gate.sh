#!/usr/bin/env bash
# Helm gate: the chart installs, serves, and upgrades in kind, by the commands
# docs/deploy/helm.md writes.
#
#   ./scripts/helm-gate.sh
#
# Needs Docker, kind, kubectl, and helm. The values and the commands are read
# out of the page, between its <!-- helm:... --> markers, so the page cannot
# drift from what passed.
#
# Two things differ from the page, because the chart and the image are not in a
# registry until a release: the chart reference becomes ./charts/sindri, and
# the image is built from this checkout and loaded into kind. Postgres and MinIO
# are throwaway deployments here, standing in for the ones an operator brings.
#
# crane runs from a pinned image on kind's Docker network and reaches Sindri on
# a NodePort. An upgrade must replace the pod and still serve every blob of the
# image pushed before it. Several replicas are scripts/ha-gate.sh's job.
#
# The page's Ingress then runs on a real ingress-nginx, with TLS ending there. An
# image must push and pull through it, and upload locations must stay relative.
# As a control, removing the page's body-size annotation must make a push fail,
# which shows that the traffic really crosses the Ingress and that the page's
# setting is what allows it.
#
# SINDRI_GATE_IMAGE tests an image that is already built.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=lib/kind-deps.sh
source "${ROOT}/scripts/lib/kind-deps.sh"
DOC="${ROOT}/docs/deploy/helm.md"
CHART="${ROOT}/charts/sindri"
CLUSTER="sindri-helm-gate"
NODE="${CLUSTER}-control-plane"
CRANE_IMAGE="gcr.io/go-containerregistry/crane@sha256:ce0d9cffa63d62c547b7df1cad9875fe90e8f7e2413870f0b50ca03839f56901"
CURL_IMAGE="curlimages/curl:8.11.1"
SOURCE_IMAGE="alpine:3.20"
# Its last release: the project is archived, which the page says.
INGRESS_NGINX="controller-v1.15.1"
INGRESS_HOST="sindri.example.com"
IMAGE="${SINDRI_GATE_IMAGE:-}"
WORK="$(mktemp -d)"

cleanup() {
  kind delete cluster --name "${CLUSTER}" >/dev/null 2>&1 || true
  rm -rf "${WORK}"
}
trap cleanup EXIT
cleanup
mkdir -p "${WORK}"

fail() { echo "helm gate: $*" >&2; exit 1; }
for tool in docker kind kubectl helm; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done

# block NAME: the fenced block between <!-- helm:NAME --> and its closing marker.
block() {
  awk -v begin="<!-- helm:$1 -->" -v end="<!-- /helm:$1 -->" \
    '$0==begin{f=1;next}$0==end{f=0}f' "${DOC}" | sed '1d;$d'
}

echo "== extracting the page's values and commands"
cd "${WORK}"
block values > values.yaml
block ingress > ingress.yaml
block tls > tls.sh
test -s tls.sh || fail "the page has no tls block"
for name in install upgrade; do
  block "${name}" > "${name}.sh"
  grep -q 'oci://ghcr.io/spjdevops/charts/sindri --version ' "${name}.sh" \
    || fail "the ${name} block does not install the published chart"
done
for f in values.yaml ingress.yaml; do test -s "${f}" || fail "${f} is empty"; done

# local_chart TAG: the published chart reference becomes this checkout's chart.
local_chart() {
  sed -E -i.bak "s#oci://ghcr.io/spjdevops/charts/sindri --version [^ ]+#${CHART} --set image.repository=sindri --set image.tag=$1 --set image.pullPolicy=Never#" "$2"
}
local_chart gate install.sh
local_chart gate-upgraded upgrade.sh

echo "== the chart refuses what it must refuse"
refuses() { # WHAT PATTERN ARGS...
  local what="$1" pattern="$2" out
  shift 2
  if out="$(helm template s "${CHART}" "$@" 2>&1)"; then fail "${what} rendered"; fi
  grep -q -- "${pattern}" <<<"${out}" || fail "${what} failed for another reason: ${out}"
}
refuses "no configuration" "config.database is required"
refuses "no token" "config.auth.static_token is required" \
  --set config.database=x --set config.storage=s3://b
refuses "the filesystem backend with no volume" "persistence.enabled must be true" \
  --set config.database=x --set config.storage=/var/lib/sindri --set config.auth.static_token=y
refuses "several replicas on the filesystem backend" "need config.storage on the S3 backend" \
  --set config.database=x --set config.storage=/var/lib/sindri --set config.auth.static_token=y \
  --set persistence.enabled=true --set replicaCount=2
refuses "a worker Deployment on the filesystem backend" "need config.storage on the S3 backend" \
  --set config.database=x --set config.storage=/var/lib/sindri --set config.auth.static_token=y \
  --set persistence.enabled=true --set workerDeployment.enabled=true
refuses "a worker Deployment with the worker off" "needs config.worker.enabled" \
  --values values.yaml --set workerDeployment.enabled=true --set config.worker.enabled=false

echo "== the admission webhook drains before it stops (SIN-158)"
admission_args=(--set config.database=x --set config.storage=s3://b --set config.auth.static_token=y
  --set admission.enabled=true --set admission.tokenSecret.name=t --show-only templates/admission-deployment.yaml)
renders() { # WHAT PATTERN ARGS...: the admission Deployment must match PATTERN
  local what="$1" pattern="$2" out
  shift 2
  out="$(helm template s "${CHART}" "${admission_args[@]}" "$@" 2>&1)" || fail "${what}: ${out}"
  grep -Eq -- "${pattern}" <<<"${out}" || fail "${what}: the admission Deployment does not match ${pattern}"
}
lacks() { # WHAT PATTERN ARGS...
  local what="$1" pattern="$2" out
  shift 2
  out="$(helm template s "${CHART}" "${admission_args[@]}" "$@" 2>&1)" || fail "${what}: ${out}"
  if grep -Eq -- "${pattern}" <<<"${out}"; then fail "${what}: the admission Deployment matches ${pattern}"; fi
}
renders "Kubernetes 1.30 sleeps 10 s" 'seconds: 10$' --kube-version 1.30.0
renders "Kubernetes 1.30 allows a grace of 45 s" 'terminationGracePeriodSeconds: 45$' --kube-version 1.30.0
lacks "Kubernetes 1.29 has no sleep action" 'preStop' --kube-version 1.29.0
lacks "shutdownDelaySeconds=0 has no sleep" 'preStop' --kube-version 1.30.0 --set shutdownDelaySeconds=0
renders "shutdownDelaySeconds=30 sleeps 30 s" 'seconds: 30$' --kube-version 1.30.0 --set shutdownDelaySeconds=30
renders "a short grace is raised to delay plus 20 s" 'terminationGracePeriodSeconds: 30$' --kube-version 1.30.0 --set terminationGracePeriodSeconds=5
renders "a long grace is kept" 'terminationGracePeriodSeconds: 120$' --kube-version 1.30.0 --set terminationGracePeriodSeconds=120
renders "the webhook drains although the API Deployment does not roll" 'seconds: 10$' --kube-version 1.30.0 \
  --set config.storage=/var/lib/sindri --set persistence.enabled=true

echo "== the Ingress publishes no operational path"
routed="$(helm template s "${CHART}" --values values.yaml --values ingress.yaml --show-only templates/ingress.yaml)"
grep -q 'path: /v2' <<<"${routed}" || fail "the Ingress does not route /v2"
if grep -E 'path: /(metrics|healthz|readyz)' <<<"${routed}"; then fail "the Ingress publishes an operational path"; fi

if [[ -z "${IMAGE}" ]]; then
  echo "== building the Sindri image from this checkout"
  docker build -q -t sindri:gate --build-arg VERSION=helm-gate "${ROOT}" >/dev/null
  IMAGE=sindri:gate
fi
docker tag "${IMAGE}" sindri:gate
docker tag "${IMAGE}" sindri:gate-upgraded

echo "== creating the kind cluster"
kind create cluster --name "${CLUSTER}" --wait 120s >/dev/null
export KUBECONFIG="${WORK}/kubeconfig"
kind get kubeconfig --name "${CLUSTER}" > "${KUBECONFIG}"
kind load docker-image --name "${CLUSTER}" sindri:gate sindri:gate-upgraded >/dev/null

kind_deps

echo "== installing, by the page's commands"
bash -euo pipefail install.sh

kubectl -n sindri expose deployment sindri --type=NodePort --name=gate --port=8080 >/dev/null
PORT="$(kubectl -n sindri get service gate -o jsonpath='{.spec.ports[0].nodePort}')"
TARGET="${NODE}:${PORT}/gate/alpine:1"

NODE_IP="$(docker inspect -f '{{.NetworkSettings.Networks.kind.IPAddress}}' "${NODE}")"
mkdir -p "${WORK}/crane"
chmod 777 "${WORK}/crane"
crane() {
  docker run --rm -i --network kind --add-host "${INGRESS_HOST}:${NODE_IP}" \
    -e DOCKER_CONFIG=/cfg -v "${WORK}/crane:/cfg" "${CRANE_IMAGE}" --insecure "$@"
}
# curl_ingress ARGS...: curl on kind's network, resolving the Ingress host. -k
# because the certificate is self-signed here.
curl_ingress() {
  docker run --rm --network kind --add-host "${INGRESS_HOST}:${NODE_IP}" "${CURL_IMAGE}" -ks "$@"
}
printf '%s' "${SINDRI_TOKEN}" | crane auth login "${NODE}:${PORT}" -u admin --password-stdin

# validate_pull REF: read every layer of the two real images back, by digest.
# `crane validate` on the whole index always fails on this image, also straight
# from Docker Hub: its attestation manifests have in-toto JSON layers, and crane
# expects gzip.
validate_pull() {
  local platform digest
  for platform in linux/amd64 linux/arm64; do
    digest="$(crane --platform "${platform}" digest "$1")"
    crane validate --remote "${1%:1}@${digest}"
  done
}

echo "== pushing and pulling an image through the release"
crane copy "${SOURCE_IMAGE}" "${TARGET}"
source_digest="$(crane digest "${SOURCE_IMAGE}")"
before="$(crane digest "${TARGET}")"
test "${before}" = "${source_digest}" || fail "pushed ${source_digest}, but Sindri serves ${before}"
validate_pull "${TARGET}"

pod_before="$(kubectl -n sindri get pods -l app.kubernetes.io/name=sindri -o jsonpath='{.items[0].metadata.uid}')"
pod_before_name="$(kubectl -n sindri get pods -l app.kubernetes.io/name=sindri -o jsonpath='{.items[0].metadata.name}')"

echo "== upgrading, by the page's commands"
bash -euo pipefail upgrade.sh
# On S3 the upgrade rolls: the new pod is ready before the old one stops, which
# then drains for shutdownDelaySeconds and more.
kubectl -n sindri wait --for=delete "pod/${pod_before_name}" --timeout=120s >/dev/null

pods="$(kubectl -n sindri get pods -l app.kubernetes.io/name=sindri -o jsonpath='{range .items[*]}{.metadata.uid}{"\n"}{end}')"
test "$(wc -l <<<"${pods}" | tr -d ' ')" = 1 || fail "expected one pod after the upgrade, got: ${pods}"
test "${pods}" != "${pod_before}" || fail "the upgrade did not replace the pod"
running="$(kubectl -n sindri get deployment sindri -o jsonpath='{.spec.template.spec.containers[0].image}')"
test "${running}" = "sindri:gate-upgraded" || fail "the upgrade runs ${running}"

echo "== the image survived the upgrade"
after="$(crane digest "${TARGET}")"
test "${before}" = "${after}" || fail "digest changed across the upgrade: ${before} then ${after}"
validate_pull "${TARGET}"

echo "== installing ingress-nginx (${INGRESS_NGINX})"
kubectl label node "${NODE}" ingress-ready=true >/dev/null
kubectl apply -f "https://raw.githubusercontent.com/kubernetes/ingress-nginx/${INGRESS_NGINX}/deploy/static/provider/kind/deploy.yaml" >/dev/null
kubectl -n ingress-nginx rollout status deployment/ingress-nginx-controller --timeout=300s >/dev/null
# The webhook's certificate comes from these jobs. They may already be gone;
# wait_ingress_webhook then waits until the webhook really answers.
kubectl -n ingress-nginx wait --for=condition=complete job --all --timeout=120s >/dev/null 2>&1 || true
wait_ingress_webhook

echo "== enabling the Ingress, by the page's commands"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=${INGRESS_HOST}" \
  -addext "subjectAltName=DNS:${INGRESS_HOST}" -keyout privkey.pem -out fullchain.pem 2>/dev/null
bash -euo pipefail tls.sh >/dev/null
sed -i.bak 's/--values values.yaml/--values values.yaml --values ingress.yaml/' upgrade.sh
grep -q -- '--values ingress.yaml' upgrade.sh || fail "could not add the Ingress values to the upgrade"
bash -euo pipefail upgrade.sh >/dev/null

for _ in $(seq 1 60); do
  [ "$(curl_ingress -o /dev/null -w '%{http_code}' "https://${INGRESS_HOST}/v2/")" = 401 ] && break
  sleep 2
done
code="$(curl_ingress -o /dev/null -w '%{http_code}' "https://${INGRESS_HOST}/v2/")"
test "${code}" = 401 || fail "the Ingress does not reach Sindri: /v2/ answered ${code}"

echo "== through the Ingress: locations stay relative, and the operational paths are hidden"
location="$(curl_ingress -D - -o /dev/null -u "admin:${SINDRI_TOKEN}" -X POST \
  "https://${INGRESS_HOST}/v2/gate/ingress/blobs/uploads/" | tr -d '\r' | sed -n 's/^[Ll]ocation: //p')"
[[ "${location}" == /v2/gate/ingress/blobs/uploads/* ]] \
  || fail "an upload location through the Ingress is '${location}', want a relative path"
for path in metrics healthz readyz; do
  code="$(curl_ingress -o /dev/null -w '%{http_code}' "https://${INGRESS_HOST}/${path}")"
  test "${code}" = 404 || fail "the Ingress serves /${path} with ${code}, want 404"
done

echo "== pushing and pulling through the Ingress"
INGRESS_TARGET="${INGRESS_HOST}/gate/ingress:1"
printf '%s' "${SINDRI_TOKEN}" | crane auth login "${INGRESS_HOST}" -u admin --password-stdin
crane copy "${SOURCE_IMAGE}" "${INGRESS_TARGET}"
through="$(crane digest "${INGRESS_TARGET}")"
test "${through}" = "${source_digest}" || fail "pushed ${source_digest} through the Ingress, but it serves ${through}"
validate_pull "${INGRESS_TARGET}"

echo "== control: without the page's body-size annotation, a push must fail"
kubectl -n sindri annotate ingress sindri nginx.ingress.kubernetes.io/proxy-body-size- >/dev/null
# The controller reloads its configuration asynchronously.
sleep 10
if crane copy "${SOURCE_IMAGE}" "${INGRESS_HOST}/gate/control:1" >/dev/null 2>&1; then
  fail "a push succeeded without the body-size annotation, so the check above proves nothing"
fi

echo "Helm gate passed: installed, pushed and pulled ${before}, upgraded, served it again, and did the same through ingress-nginx"

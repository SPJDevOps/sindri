#!/usr/bin/env bash
# Admission gate (SIN-40): the Kubernetes admission webhook on a real kind
# cluster, by the commands docs/kubernetes-admission.md writes.
#
#   ./scripts/admission-gate.sh
#
# Needs Docker, kind, kubectl, helm, openssl, jq, and curl. The values and the
# commands come from the pages' <!-- helm:... --> markers, as in helm-gate.sh.
#
# The story, in order. The kind API server is configured from the start by the
# page's "Authenticate the API server" blocks (a client certificate for the
# Service, the admission configuration, the kubeadm patch). Steps 1 to 5 run with
# the chart setting off and show that configuring the API server first changes
# nothing. Step 7 runs with it on. Not covered: applying the kubeadm block to a
# cluster that is already running.
#   1. Install Sindri from this checkout's chart and image, push an image to a
#      hosted repository, issue the read token, and turn admission on. Both
#      admission pods must become Ready (the HTTPS probe works).
#   2. Label the namespace shop sindri.dev/environment=prod and apply a
#      Deployment that names the image by tag. Its pod is refused, and the
#      ReplicaSet's event says the digest is not approved for prod.
#   3. Promote the digest. The pod runs, and its image ends @sha256:<digest>.
#      The Decisions page shows the refusal, then the approval, for that digest.
#   4. An image from another registry is refused in shop. The same image runs in
#      a namespace with no label.
#   5. helm upgrade with the same values: the reused certificate still matches
#      the webhooks' caBundle, and a new pod is still admitted.
#   6. Turn client authentication on. A call straight to the webhook without a
#      certificate is answered 200 before and 403 after; a governed pod is still
#      admitted and pinned, and both webhook pods stay Ready. With a different
#      `names` value a governed pod is refused; restoring the page's value fixes it.
#   7. Scale Sindri to zero. A new pod in shop is refused (fail closed), and a
#      metadata-only update of the running pod still passes.
#
# What differs from the page, because the chart and the image are not in a
# registry until a release: the chart reference becomes ./charts/sindri, the
# image is built from this checkout and loaded into kind, and registry.example.com
# becomes localhost:30500, a NodePort the kubelet reaches over plain HTTP.
#
# SINDRI_GATE_IMAGE tests an image that is already built; KEEP_CLUSTER=1 leaves
# the cluster up; SINDRI_GATE_FORWARD_PORT moves the local port-forward off 8080.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=lib/kind-deps.sh
source "${ROOT}/scripts/lib/kind-deps.sh"
DOC="${ROOT}/docs/kubernetes-admission.md"
HELM_DOC="${ROOT}/docs/deploy/helm.md"
CHART="${ROOT}/charts/sindri"
CLUSTER="sindri-admission-gate"
NODE="${CLUSTER}-control-plane"
CRANE_IMAGE="gcr.io/go-containerregistry/crane@sha256:ce0d9cffa63d62c547b7df1cad9875fe90e8f7e2413870f0b50ca03839f56901"
SOURCE_IMAGE="alpine:3.20"
CURL_IMAGE="curlimages/curl:8.11.1@sha256:c1fe1679c34d9784c1b0d1e5f62ac0a79fca01fb6377cdd33e90473c6f9f9a69"
NODE_PORT=30500
REGISTRY="localhost:${NODE_PORT}"
FORWARD_PORT="${SINDRI_GATE_FORWARD_PORT:-8080}"
IMAGE="${SINDRI_GATE_IMAGE:-}"
WORK="$(mktemp -d)"
PIDS=()

cleanup() {
  set +e
  for p in "${PIDS[@]:-}"; do [ -n "${p}" ] && kill "${p}" 2>/dev/null; done
  if [ "${KEEP_CLUSTER:-}" = 1 ]; then
    echo "kept the cluster: export KUBECONFIG=${WORK}/kubeconfig" >&2
  else
    kind delete cluster --name "${CLUSTER}" >/dev/null 2>&1
    rm -rf "${WORK}"
  fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

fail() { echo "admission gate: $*" >&2; exit 1; }
for tool in docker kind kubectl helm openssl jq curl; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done
if curl -s -o /dev/null --max-time 2 "http://localhost:${FORWARD_PORT}/"; then
  fail "something is listening on localhost:${FORWARD_PORT}; stop it and rerun"
fi
kind delete cluster --name "${CLUSTER}" >/dev/null 2>&1 || true

# block DOC NAME: the fenced block between <!-- helm:NAME --> and its closing marker.
block() {
  awk -v begin="<!-- helm:$2 -->" -v end="<!-- /helm:$2 -->" '$0==begin{f=1;next}$0==end{f=0}f' "$1" | sed '1d;$d'
}

echo "== extracting the pages' blocks"
cd "${WORK}"
block "${HELM_DOC}" values > values.yaml
block "${HELM_DOC}" install > install.sh
for name in admission-token admission-values admission-install admission-label \
  admission-deployment admission-events admission-promote admission-pinned \
  admission-client-pki admission-client-config admission-client-kubeadm admission-client-check admission-client-configmap \
  admission-client-values admission-client-install; do
  block "${DOC}" "${name}" > "${name}.txt"
  [ -s "${name}.txt" ] || fail "docs/kubernetes-admission.md has no ${name} block"
done
mv admission-values.txt admission.yaml
mv admission-client-values.txt admission-client.yaml
local_chart() { # FILE: the published chart reference becomes this checkout's chart
  sed -E -i.bak "s#oci://ghcr.io/spjdevops/charts/sindri --version [^ ]+#${CHART} --set image.repository=sindri --set image.tag=gate --set image.pullPolicy=Never#" "$1"
  grep -q -- "--set image.tag=gate" "$1" || fail "could not point $1 at this checkout's chart"
}
local_chart install.sh
local_chart admission-install.txt
local_chart admission-client-install.txt
# The page's host stands for the one pods pull from; here, the NodePort.
sed -i.bak "s#registry.example.com#${REGISTRY}#g" admission.yaml admission-deployment.txt
grep -q "${REGISTRY}" admission.yaml || fail "the values block does not name registry.example.com"

if [[ -z "${IMAGE}" ]]; then
  echo "== building the Sindri image from this checkout"
  docker build -q -t sindri:gate --build-arg VERSION=admission-gate "${ROOT}" >/dev/null
  IMAGE=sindri:gate
fi
docker tag "${IMAGE}" sindri:gate

echo "== making the API server's client certificate, and configuring the API server with it"
# The page says to copy four files, and never the CA's key, to
# /etc/kubernetes/sindri-admission on the control-plane node. Here a directory
# with those four is mounted into the kind node instead.
mkdir pki apiserver
chmod 755 apiserver
(cd pki && bash -euo pipefail ../admission-client-pki.txt >/dev/null 2>&1 && bash -euo pipefail ../admission-client-config.txt)
[ -s pki/client-ca.crt ] || fail "the page's blocks did not make client-ca.crt"
for f in client.crt client.key admission-config.yaml kubeconfig.yaml; do
  [ -s "pki/${f}" ] || fail "the page's blocks did not make ${f}"
  cp "pki/${f}" apiserver/
done
{
  cat <<YAML
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraMounts:
      - hostPath: ${WORK}/apiserver
        containerPath: /etc/kubernetes/sindri-admission
kubeadmConfigPatches:
  - |
YAML
  sed 's/^/    /' admission-client-kubeadm.txt
} > kind.yaml

echo "== creating the kind cluster"
kind create cluster --name "${CLUSTER}" --config kind.yaml --wait 120s >/dev/null
export KUBECONFIG="${WORK}/kubeconfig"
kind get kubeconfig --name "${CLUSTER}" > "${KUBECONFIG}"
kind load docker-image --name "${CLUSTER}" sindri:gate >/dev/null
kind_deps

echo "== 1. install Sindri, push an image, issue the token, turn admission on"
bash -euo pipefail install.sh >/dev/null
export SINDRI_URL="http://localhost:${FORWARD_PORT}"
forward() { # (re)start the port-forward to Sindri and wait for it
  local p
  for p in "${PIDS[@]:-}"; do [ -n "${p}" ] && kill "${p}" 2>/dev/null || true; done
  PIDS=()
  kubectl -n sindri port-forward service/sindri "${FORWARD_PORT}:8080" >/dev/null 2>&1 &
  PIDS+=("$!")
  for _ in $(seq 1 100); do curl -fsS "${SINDRI_URL}/readyz" >/dev/null 2>&1 && return 0; sleep 0.3; done
  fail "Sindri is not ready through the port-forward"
}
forward
bash -euo pipefail admission-token.txt
kubectl -n sindri get secret sindri-admission-token >/dev/null || fail "the token block made no Secret"

bash -euo pipefail admission-install.txt >/dev/null
ready="$(kubectl -n sindri get deployment sindri-admission -o jsonpath='{.status.readyReplicas}')"
test "${ready}" = 2 || fail "expected 2 ready admission pods, got '${ready}'"
echo "  both admission pods are Ready"
forward
# The kubelet pulls from Sindri over a NodePort, which is plain HTTP on localhost.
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
mkdir -p crane
chmod 777 crane
crane() {
  docker run --rm -i --network kind -e DOCKER_CONFIG=/cfg -v "${WORK}/crane:/cfg" "${CRANE_IMAGE}" --insecure "$@"
}
printf '%s' "${SINDRI_TOKEN}" | crane auth login "${NODE_IP}:${NODE_PORT}" -u admin --password-stdin >/dev/null 2>&1
crane copy "${SOURCE_IMAGE}" "${NODE_IP}:${NODE_PORT}/shop/api:1" >/dev/null 2>&1
DIGEST="$(crane digest "${NODE_IP}:${NODE_PORT}/shop/api:1")"
[[ "${DIGEST}" =~ ^sha256:[0-9a-f]{64}$ ]] || fail "no digest for the pushed image: ${DIGEST}"
export DIGEST SINDRI_TOKEN
echo "  pushed shop/api:1 as ${DIGEST}"
ca_before="$(kubectl get mutatingwebhookconfiguration sindri-admission-sindri -o jsonpath='{.webhooks[0].clientConfig.caBundle}')"
[ -n "${ca_before}" ] || fail "the webhook has no caBundle"

decisions_page() { # DIGEST SENTENCE: the UI page lists a decision; the recorder flushes every second
  local status="" _
  for _ in $(seq 1 20); do
    status="$(curl -sS -o decisions.html -w '%{http_code}' -H "Authorization: Bearer ${SINDRI_TOKEN}" \
      "${SINDRI_URL}/ui/decisions?digest=$1" 2>/dev/null || true)"
    [ "${status}" = 200 ] && grep -qF -- "$1 $2" decisions.html && return 0
    sleep 0.5
  done
  case "${status}" in
    200) DECISIONS_HINT="the page answered but does not list '$1 $2'" ;;
    401|403) DECISIONS_HINT="the token was not accepted by the UI" ;;
    404) DECISIONS_HINT="the page was not found" ;;
    *) DECISIONS_HINT="no usable answer; is the port-forward up?" ;;
  esac
  DECISIONS_STATUS="${status:-none}"
  return 1
}

echo "== 2. a governed namespace refuses an image Sindri has not approved"
bash -euo pipefail admission-label.txt >/dev/null
# The kubelet needs a credential to pull from Sindri.
kubectl -n shop create secret docker-registry sindri-pull --docker-server="${REGISTRY}" \
  --docker-username=admin --docker-password="${SINDRI_TOKEN}" >/dev/null
kubectl -n shop patch serviceaccount default -p '{"imagePullSecrets":[{"name":"sindri-pull"}]}' >/dev/null
kubectl apply -f admission-deployment.txt >/dev/null
refused=""
for _ in $(seq 1 60); do
  refused="$(bash -euo pipefail admission-events.txt 2>/dev/null || true)"
  grep -q 'is not approved for prod' <<<"${refused}" && break
  sleep 2
done
grep -q 'is not approved for prod' <<<"${refused}" || fail "no refusal event; got: ${refused}"
grep -q "${DIGEST}" <<<"${refused}" || fail "the refusal does not name the digest the tag pointed at: ${refused}"
test -z "$(kubectl -n shop get pods -o name)" || fail "a pod exists although it was refused"
echo "  $(grep 'Error creating' <<<"${refused}" | head -1)"
decisions_page "${DIGEST}" 'is not approved for prod' || fail "/ui/decisions does not list the refusal for ${DIGEST} (HTTP ${DECISIONS_STATUS}): ${DECISIONS_HINT}"
echo "  the Decisions page lists the refusal"

echo "== 3. promote the digest, and the pod runs pinned"
bash -euo pipefail admission-promote.txt >/dev/null
pinned="$(bash -euo pipefail admission-pinned.txt | tail -1)"
echo "  ${pinned}"
decisions_page "${DIGEST}" 'is approved for prod' || fail "/ui/decisions does not list the approval for ${DIGEST} (HTTP ${DECISIONS_STATUS}): ${DECISIONS_HINT}"
echo "  the Decisions page lists the approval"
[[ "${pinned}" == "${REGISTRY}/shop/api@${DIGEST}" ]] || fail "the pod's image is '${pinned}', want ${REGISTRY}/shop/api@${DIGEST}"

echo "== 4. another registry is refused in shop, and runs where no label governs"
pod() { # NAMESPACE NAME IMAGE
  kubectl apply -f - <<YAML
apiVersion: v1
kind: Pod
metadata: {name: $2, namespace: $1}
spec:
  containers: [{name: c, image: "$3", command: [sleep, "3600"]}]
YAML
}
if out="$(pod shop foreign "${SOURCE_IMAGE}" 2>&1)"; then fail "a foreign image was admitted in shop"; fi
grep -q 'is not from Sindri; namespace shop accepts only images from' <<<"${out}" || fail "the foreign refusal reads: ${out}"
echo "  ${out##*denied the request: }"
kubectl create namespace free >/dev/null
pod free foreign "${SOURCE_IMAGE}" >/dev/null
kubectl -n free wait --for=condition=Ready pod/foreign --timeout=180s >/dev/null || fail "the pod in the unlabelled namespace did not run"
echo "  the same image runs in the unlabelled namespace free"

echo "== 5. helm upgrade with the same values keeps the webhook working"
bash -euo pipefail admission-install.txt >/dev/null
ca_after="$(kubectl get mutatingwebhookconfiguration sindri-admission-sindri -o jsonpath='{.webhooks[0].clientConfig.caBundle}')"
test "${ca_before}" = "${ca_after}" || fail "the upgrade changed the caBundle"
secret_ca="$(kubectl -n sindri get secret sindri-admission-tls -o jsonpath='{.data.ca\.crt}')"
test "${secret_ca}" = "${ca_after}" || fail "the served certificate's CA does not match the caBundle"
kubectl -n shop delete pod -l app=api --wait=true >/dev/null
kubectl -n shop rollout status deployment/api --timeout=120s >/dev/null || fail "no pod was admitted after the upgrade"
pinned="$(bash -euo pipefail admission-pinned.txt | tail -1)"
[[ "${pinned}" == "${REGISTRY}/shop/api@${DIGEST}" ]] || fail "after the upgrade the image is '${pinned}'"
echo "  the certificate was reused, and the replacement pod was admitted pinned"

echo "== 6. client authentication: refuse callers that are not the API server"
# A pod outside every governed namespace calls the webhook as another pod in the
# cluster would: directly, with no client certificate.
REVIEW='{"request":{"uid":"u1","kind":{"kind":"Pod"},"namespace":"free","object":{"spec":{"containers":[]}}}}'
direct_call() { # NAME: the HTTP status the webhook gives a call without a certificate
  # Right after a rollout, kube-proxy can still send a new connection to a pod
  # that is gone, so the probe times out instead of getting an answer. That says
  # nothing about the webhook, so the probe is bounded and tried again. Only an
  # HTTP status ends the loop; a probe that never gets one fails the gate.
  local n
  for n in 1 2 3 4 5; do
    kubectl -n free run "$1-${n}" --image="${CURL_IMAGE}" --restart=Never --command -- \
      curl -ksS --connect-timeout 5 --max-time 10 -o /dev/null -w '%{http_code}' -X POST \
      -H 'Content-Type: application/json' -d "${REVIEW}" https://sindri-admission.sindri.svc/mutate >/dev/null
    if kubectl -n free wait --for=jsonpath='{.status.phase}'=Succeeded "pod/$1-${n}" --timeout=90s >/dev/null 2>&1; then
      kubectl -n free logs "$1-${n}"
      kubectl -n free delete pod "$1-${n}" --wait=false >/dev/null
      return 0
    fi
    echo "  the probe $1-${n} got no answer (attempt ${n} of 5)" >&2
    kubectl -n free delete pod "$1-${n}" --wait=false >/dev/null
  done
  fail "the direct call $1 never got an HTTP answer from the webhook"
}
settle() { # wait until the admission rollout is over and its old pods are gone
  local n="" _
  kubectl -n sindri rollout status deployment/sindri-admission --timeout=180s >/dev/null || fail "the admission rollout did not finish"
  for _ in $(seq 1 60); do
    n="$(kubectl -n sindri get pods -l app.kubernetes.io/name=sindri-admission -o json |
      jq '[.items[] | select(.metadata.deletionTimestamp)] | length')"
    [ "${n}" = 0 ] && break
    sleep 2
  done
  [ "${n}" = 0 ] || fail "${n} old admission pods are still terminating"
  sleep 5 # kube-proxy removes the old endpoints a moment after the pods go
}
code="$(direct_call direct-off)"
[ "${code}" = 200 ] || fail "with the setting off a call without a certificate got ${code}, want 200"
echo "  setting off: a direct call without a certificate gets ${code}"
checked="$(bash -euo pipefail admission-client-check.txt)" || fail "the page's check found no API server with the flag"
grep -Eq "^kube-apiserver-${NODE} +true " <<<"${checked}" || fail "the page's check does not list a ready API server with the flag"
echo "  the page's check finds the API server Ready with the flag"
# The page's block reads client-ca.crt from the current directory, where the pki block put it.
(cd pki && bash -euo pipefail ../admission-client-configmap.txt >/dev/null)
bash -euo pipefail admission-client-install.txt >/dev/null
settle
ready="$(kubectl -n sindri get deployment sindri-admission -o jsonpath='{.status.readyReplicas}')"
test "${ready}" = 2 || fail "with client authentication on, expected 2 ready admission pods, got '${ready}'"
echo "  both admission pods are Ready"
code="$(direct_call direct-on)"
[ "${code}" = 403 ] || fail "with the setting on a call without a certificate got ${code}, want 403"
echo "  setting on: the same call gets ${code}"
kubectl -n shop delete pod -l app=api --wait=true >/dev/null
kubectl -n shop rollout status deployment/api --timeout=120s >/dev/null || fail "no pod was admitted with client authentication on"
pinned="$(bash -euo pipefail admission-pinned.txt | tail -1)"
[[ "${pinned}" == "${REGISTRY}/shop/api@${DIGEST}" ]] || fail "with client authentication on the image is '${pinned}'"
echo "  the API server is accepted: a replacement pod was admitted pinned"
# Control: a name the API server's certificate does not carry refuses it.
wrong="$(sed "s#--wait#--set 'admission.clientCA.names={not-the-apiserver}' --wait#" admission-client-install.txt)"
bash -euo pipefail <<<"${wrong}" >/dev/null
settle
if out="$(pod shop wrongname "${REGISTRY}/shop/api:1" 2>&1)"; then fail "a pod was admitted although the API server's name is not accepted"; fi
# The webhook's own sentence must be in the error, so a timeout does not pass for a refusal.
grep -q 'accepts only callers with a client certificate from its configured CA' <<<"${out}" || fail "the refusal for a wrong name reads: ${out}"
echo "  a different names value refuses the API server: ${out##*failed to call webhook: }"
bash -euo pipefail admission-client-install.txt >/dev/null
settle
pod shop restored "${REGISTRY}/shop/api:1" >/dev/null || fail "the page's names value did not restore admission"
echo "  the page's value restores it"

echo "== 7. with Sindri down, a new pod is refused and an update to a running pod is not"
kubectl -n sindri scale deployment/sindri --replicas=0 >/dev/null
kubectl -n sindri wait --for=delete pod -l app.kubernetes.io/name=sindri --timeout=120s >/dev/null 2>&1 || true
if out="$(pod shop closed "${REGISTRY}/shop/api:1" 2>&1)"; then fail "a pod was admitted while Sindri was down"; fi
grep -q 'denied the request' <<<"${out}" || fail "the fail-closed refusal reads: ${out}"
grep -q 'Sindri could not be reached\|Sindri answered' <<<"${out}" || fail "the refusal does not say Sindri failed: ${out}"
echo "  ${out##*denied the request: }"
running="$(kubectl -n shop get pod -l app=api -o jsonpath='{.items[0].metadata.name}')"
kubectl -n shop label pod "${running}" gate=metadata-only >/dev/null || fail "a metadata-only update was refused while Sindri was down"
echo "  a label update of the running pod passed"

echo "PASS: the admission webhook refused an unapproved tag, pinned an approved one, refused a foreign registry, survived a helm upgrade, authenticated the API server, and failed closed"

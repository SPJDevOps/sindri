#!/usr/bin/env bash
# vLLM on Kubernetes gate (SIN-139): the Kubernetes manifests of
# docs/clients/vllm.md, applied on a kind cluster whose CNI enforces
# NetworkPolicy, against Sindri installed from this checkout's Helm chart.
#
#   ./scripts/vllm-kind-gate.sh
#
# The story it proves, in the order a team does it:
#   1. Sindri is installed from the chart, with the page's three repositories.
#   2. A model is downloaded on the connected side and uploaded into Sindri, by
#      the page's download and upload blocks, unchanged.
#   3. The page's Deployment runs vLLM in the cluster. Its PVC starts empty, so
#      every byte the init container puts there came from Sindri; vLLM then
#      serves a completion offline from that cache.
#   4. The page's NetworkPolicy shuts every way out but Sindri and DNS. Calico
#      enforces it. A pod it selects cannot reach huggingface.co, stats.vllm.ai
#      or an address; as a control, a pod it does not select can.
#   5. The pod is deleted. The replacement's init container finds the revision
#      already on the PVC and vLLM serves again.
#
# What differs from the page, because this is a laptop and not a GPU cluster:
#   * the vLLM image is the CPU build, the nvidia.com/gpu limit is removed, and
#     VLLM_CPU_KVCACHE_SPACE=1 is set: without it CPU vLLM sizes its KV cache at
#     about 90% of the machine and fails to start on a laptop;
#   * the commit and the token are the real ones, as the page tells you to do;
#   * Sindri's chart reference is this checkout's, and its image is built here.
#   * publicUrl is the port-forward the upload goes through, not the Ingress host.
# The gate prints the substituted Deployment's diff against the page's.
#
# Needs Docker, kind, kubectl, helm, python3, and network access to
# huggingface.co and the image registries. SINDRI_GATE_IMAGE tests an image
# that is already built; VLLM_IMAGE overrides the CPU image; HF_VENV may name a
# venv with huggingface_hub and pyyaml. KEEP_CLUSTER=1 leaves the cluster up.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=lib/kind-deps.sh
source "${ROOT}/scripts/lib/kind-deps.sh"
DOC="${ROOT}/docs/clients/vllm.md"
HELM_DOC="${ROOT}/docs/deploy/helm.md"
CHART="${ROOT}/charts/sindri"
CLUSTER="sindri-vllm-kind"
CALICO_VERSION="v3.33.1"
CALICO_SHA256="3368e62807b949438842e31f46c9b6df741731b4c755d0a622dd062b2cb20495"
# Off Calico's default 192.168.0.0/16, which is a common LAN range: a pod
# network overlapping the host's LAN breaks the route to it.
POD_SUBNET="10.244.0.0/16"
CURL_IMAGE="curlimages/curl:8.11.1"
IMAGE="${SINDRI_GATE_IMAGE:-}"
case "$(uname -m)" in
  arm64 | aarch64) ARCH_TAG="arm64" ;;
  x86_64 | amd64) ARCH_TAG="x86_64" ;;
  *) echo "unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac
VLLM_IMAGE="${VLLM_IMAGE:-vllm/vllm-openai-cpu:v0.34.0-${ARCH_TAG}}"
FORWARD_PORT=8080 # the page's upload block talks to localhost:8080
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

fail() { echo "vllm kind gate: $*" >&2; exit 1; }
for tool in docker kind kubectl helm python3 curl; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done
if curl -s -o /dev/null --max-time 2 "http://localhost:${FORWARD_PORT}/"; then
  fail "something is listening on localhost:${FORWARD_PORT}, where the page's upload block expects Sindri; stop it and rerun"
fi
kind delete cluster --name "${CLUSTER}" >/dev/null 2>&1 || true
# The node holds a second copy of the vLLM image, and MinIO stages each upload
# before it commits it: short of space, MinIO answers 507 halfway through.
free_gib="$(docker run --rm --entrypoint df "${CURL_IMAGE}" -k / 2>/dev/null | awk 'NR==2{print int($4/1048576)}')" || true
[ "${free_gib:-0}" -ge "${MIN_FREE_GIB:-25}" ] ||
  fail "Docker's disk has ${free_gib:-an unknown number of} GiB free; this gate needs ${MIN_FREE_GIB:-25} (docker system df shows what to reclaim)"
echo "== Docker's disk has ${free_gib} GiB free"

# block DOC NAME: the fenced block between <!-- NAME --> and its closing marker.
block() {
  awk -v begin="<!-- $2 -->" -v end="<!-- /$2 -->" '$0==begin{f=1;next}$0==end{f=0}f' "$1" | sed '1d;$d'
}
cd "${WORK}"
echo "== extracting the pages' blocks"
for name in download upload k8s-deployment k8s-networkpolicy; do
  block "${DOC}" "vllm:${name}" > "${name}.txt"
  [ -s "${name}.txt" ] || fail "docs/clients/vllm.md has no ${name} block"
done
for name in values install; do
  block "${HELM_DOC}" "helm:${name}" > "helm-${name}.txt"
  [ -s "helm-${name}.txt" ] || fail "docs/deploy/helm.md has no ${name} block"
done
sed -E -i.bak "s#oci://ghcr.io/spjdevops/charts/sindri --version [^ ]+#${CHART} --set image.repository=sindri --set image.tag=gate --set image.pullPolicy=Never#" helm-install.txt
grep -q -- "--set image.tag=gate" helm-install.txt || fail "could not point the install block at this checkout's chart"
# The page's install block reads values.yaml; the three repositories of the
# vLLM page go in a second values file, merged over it by --values.
mv helm-values.txt values.yaml
sed -i.bak 's#--values values.yaml#--values values.yaml --values repos.yaml#' helm-install.txt
# publicUrl becomes the address the upload block uses, the port-forward: an
# upload must go to publicUrl, because the answers carry absolute URLs built
# from it and hf refuses one on another host (ADR 37, decision 12). Downloads
# carry none, so vLLM reads through the cluster address all the same.
cat > repos.yaml <<YAML
config:
  publicUrl: http://localhost:${FORWARD_PORT}
  repos:
    internal-models: { protocol: huggingface }
    hf:              { upstream: huggingface }
    models:          { members: [internal-models, hf] }
YAML

echo "== python clients"
if [ -n "${HF_VENV:-}" ]; then
  PY="${HF_VENV}/bin/python"
else
  python3 -m venv venv
  venv/bin/pip install --quiet huggingface_hub pyyaml
  PY="${WORK}/venv/bin/python"
fi
VENV_BIN="$(dirname "${PY}")"
[ -x "${VENV_BIN}/hf" ] || fail "${VENV_BIN} has no hf command"

if [[ -z "${IMAGE}" ]]; then
  echo "== building the Sindri image from this checkout"
  docker build -q -t sindri:gate --build-arg VERSION=vllm-kind-gate "${ROOT}" >/dev/null
  IMAGE=sindri:gate
fi
docker tag "${IMAGE}" sindri:gate

echo "== kind with no CNI, then Calico ${CALICO_VERSION}, which enforces NetworkPolicy"
cat > kind.yaml <<YAML
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  disableDefaultCNI: true
  podSubnet: ${POD_SUBNET}
YAML
kind create cluster --name "${CLUSTER}" --config kind.yaml >/dev/null
export KUBECONFIG="${WORK}/kubeconfig"
kind get kubeconfig --name "${CLUSTER}" > "${KUBECONFIG}"
curl -fsSL -o calico.yaml "https://raw.githubusercontent.com/projectcalico/calico/${CALICO_VERSION}/manifests/calico.yaml"
echo "${CALICO_SHA256}  calico.yaml" | shasum -a 256 -c --quiet - || fail "calico.yaml does not match its pinned checksum"
"${PY}" - "${POD_SUBNET}" <<'PY'
import sys
s = open("calico.yaml").read()
old = '            # - name: CALICO_IPV4POOL_CIDR\n            #   value: "192.168.0.0/16"\n'
assert s.count(old) == 1, "the manifest's CALICO_IPV4POOL_CIDR lines moved"
s = s.replace(old, f'            - name: CALICO_IPV4POOL_CIDR\n              value: "{sys.argv[1]}"\n')
open("calico.yaml", "w").write(s)
PY
kubectl apply -f calico.yaml >/dev/null
kubectl -n kube-system rollout status daemonset/calico-node --timeout=600s >/dev/null
kubectl wait --for=condition=Ready nodes --all --timeout=300s >/dev/null
echo "  calico-node ready; nodes ready"
# Only Sindri's image, which is in no registry, is loaded. The node pulls the
# others itself: kind load would export the multi-gigabyte vLLM image to a tar
# and import it, holding several copies on Docker's disk at once.
kind load docker-image --name "${CLUSTER}" sindri:gate >/dev/null

kind_deps

echo "== 1. install Sindri by the Helm page's commands, with the vLLM page's repositories"
bash -euo pipefail helm-install.txt >/dev/null
kubectl -n sindri port-forward service/sindri "${FORWARD_PORT}:8080" >/dev/null 2>&1 &
PIDS+=("$!")
for _ in $(seq 1 50); do curl -fsS "http://localhost:${FORWARD_PORT}/readyz" >/dev/null 2>&1 && break; sleep 0.2; done
curl -fsS "http://localhost:${FORWARD_PORT}/readyz" >/dev/null || fail "Sindri is not ready through the port-forward"
AUTH=(-H "Authorization: Bearer ${SINDRI_TOKEN}")
curl -fsS "${AUTH[@]}" "http://localhost:${FORWARD_PORT}/api/v1/repositories" |
  "${PY}" -c 'import json,sys; r={x["name"]:x["type"] for x in json.load(sys.stdin)["items"]}; assert r=={"internal-models":"hosted","hf":"proxy","models":"virtual"}, r; print("  repositories:", r)'

echo "== 2. the page's download (connected side) and upload blocks, unchanged"
run_block() { # run_block name [env...]: the page's block in a clean environment
  local name="$1"; shift
  env -i HOME="${WORK}/home" PATH="${VENV_BIN}:/usr/bin:/bin:/usr/local/bin:/opt/homebrew/bin" \
    SINDRI_TOKEN="${SINDRI_TOKEN}" "$@" bash -euo pipefail "${name}.txt" > "${name}.out" 2>&1 ||
    { cat "${name}.out" >&2; fail "the page's ${name} block failed"; }
}
mkdir -p home
run_block download HF_HOME="${WORK}/connected-hf-home"
run_block upload
COMMIT="$(curl -fsS "${AUTH[@]}" "http://localhost:${FORWARD_PORT}/huggingface/models/api/models/acme/smollm2/revision/main" |
  "${PY}" -c 'import json,sys; print(json.load(sys.stdin)["sha"])')"
[[ "${COMMIT}" =~ ^[0-9a-f]{40}$ ]] || fail "no commit for acme/smollm2: ${COMMIT}"
echo "  acme/smollm2 uploaded to internal-models at ${COMMIT}, served through models"

echo "== 3. the page's NetworkPolicy, unchanged, and whether Calico enforces it"
kubectl apply -f k8s-networkpolicy.txt >/dev/null
# probe LABEL URL: the HTTP status a pod with that app label gets, or 000. The
# pod runs to completion and its log is read once: kubectl run --rm -i can
# print a short-lived pod's output twice.
probe() {
  local name="probe-$RANDOM" code
  kubectl run "${name}" --labels="app=$1" --image="${CURL_IMAGE}" --restart=Never --command -- \
    curl -s -o /dev/null -w '%{http_code}' --max-time 8 "$2" >/dev/null
  kubectl wait --for=jsonpath='{.status.phase}'=Succeeded "pod/${name}" --timeout=120s >/dev/null 2>&1 ||
    kubectl wait --for=jsonpath='{.status.phase}'=Failed "pod/${name}" --timeout=5s >/dev/null 2>&1 || true
  code="$(kubectl logs "${name}" 2>/dev/null || true)"
  kubectl delete pod "${name}" --wait=false >/dev/null 2>&1 || true
  [[ "${code}" =~ ^[0-9]{3}$ ]] || fail "probe of $2 printed '${code}', not one HTTP status"
  echo "${code}"
}
expect_blocked() {
  local code; code="$(probe vllm "$1")"
  [ "${code}" = 000 ] || fail "a pod the policy selects reached $1 (HTTP ${code})"
  echo "  app=vllm: $1 unreachable"
}
expect_blocked https://huggingface.co
expect_blocked https://stats.vllm.ai
expect_blocked http://1.1.1.1
code="$(probe vllm http://sindri.sindri.svc.cluster.local:8080/readyz)"
[ "${code}" = 200 ] || fail "a pod the policy selects cannot reach Sindri (HTTP ${code})"
echo "  app=vllm: Sindri reachable (HTTP ${code})"
# The control: the cluster can reach the Hub, so the policy is what stops vLLM.
code="$(probe not-vllm https://huggingface.co)"
[[ "${code}" =~ ^[1-5][0-9][0-9]$ ]] || fail "the control pod cannot reach huggingface.co either (${code}), so the blocks above prove nothing"
echo "  control, app=not-vllm: huggingface.co answers HTTP ${code}"

echo "== 4. the page's Deployment, with the substitutions listed in this script's header"
"${PY}" - "${VLLM_IMAGE}" "${COMMIT}" "${SINDRI_TOKEN}" <<'PY'
import sys, yaml
image, commit, token = sys.argv[1:]
src = open("k8s-deployment.txt").read()
placeholder = "0123456789abcdef0123456789abcdef01234567"
assert src.count(placeholder) == 2, "the page's commit placeholder moved"
docs = list(yaml.safe_load_all(src.replace(placeholder, commit)))
secret, deployment = docs[1], docs[3]
assert secret["kind"] == "Secret" and deployment["kind"] == "Deployment"
secret["stringData"]["token"] = token
pod = deployment["spec"]["template"]["spec"]
for c in pod["initContainers"] + pod["containers"]:
    assert c["image"] == "vllm/vllm-openai:v0.34.0", c["image"]
    c["image"] = image
limits = pod["containers"][0]["resources"]["limits"]
assert limits.pop("nvidia.com/gpu") == 1
if not limits:
    del pod["containers"][0]["resources"]
pod["containers"][0]["env"].append({"name": "VLLM_CPU_KVCACHE_SPACE", "value": "1"})
with open("k8s-deployment.yaml", "w") as f:
    yaml.safe_dump_all(docs, f, sort_keys=False)
PY
diff <("${PY}" -c 'import sys,yaml; yaml.safe_dump_all(yaml.safe_load_all(open("k8s-deployment.txt")), sys.stdout, sort_keys=False)') \
  k8s-deployment.yaml | grep '^[<>]' | sed 's/token: .*/token: <the gate'"'"'s token>/; s/^/  /' || true
kubectl apply -f k8s-deployment.yaml >/dev/null
START=$(date +%s)
kubectl rollout status deployment/vllm --timeout=1200s >/dev/null || {
  kubectl describe pod -l app=vllm | tail -30 >&2
  kubectl logs -l app=vllm --all-containers --tail=40 >&2
  fail "vLLM did not become ready"
}
POD="$(kubectl get pod -l app=vllm -o jsonpath='{.items[0].metadata.name}')"
echo "  ready in $(( $(date +%s) - START )) s; the PVC was empty, so the init container fetched every file from Sindri:"
kubectl exec "${POD}" -c vllm -- sh -c 'cd /root/.cache/huggingface/hub && find . -path "*/snapshots/*" -type l -o -path "*/snapshots/*" -type f' |
  sed 's/^/    /'
complete() { # complete POD: a completion asked inside the pod, which must name Paris
  kubectl exec "$1" -c vllm -- python3 -c '
import json, urllib.request
req = urllib.request.Request("http://localhost:8000/v1/completions",
    data=json.dumps({"model": "acme/smollm2", "prompt": "The capital of France is", "max_tokens": 8, "temperature": 0}).encode(),
    headers={"Content-Type": "application/json"})
print(json.load(urllib.request.urlopen(req, timeout=120))["choices"][0]["text"])'
}
text="$(complete "${POD}")"
[[ "${text}" == *Paris* ]] || fail "no completion naming Paris: ${text}"
echo "  completion: The capital of France is${text}"
# The serving container itself, not only a probe pod, has no way out.
kubectl exec "${POD}" -c vllm -- python3 -c '
import urllib.request
for url in ["https://huggingface.co", "https://stats.vllm.ai"]:
    try:
        urllib.request.urlopen(url, timeout=6)
    except Exception as e:
        if hasattr(e, "code"):
            raise SystemExit(f"the vLLM container reached {url}: HTTP {e.code}")
        print("  vLLM container:", url, "unreachable")
    else:
        raise SystemExit(f"the vLLM container reached {url}")' || fail "the vLLM container is not shut in"

echo "== 5. a new pod on the same PVC: the init container finds the revision and vLLM serves again"
kubectl delete pod "${POD}" --wait=true >/dev/null
START=$(date +%s)
kubectl rollout status deployment/vllm --timeout=900s >/dev/null || fail "the replacement pod did not become ready"
POD="$(kubectl get pod -l app=vllm -o jsonpath='{.items[0].metadata.name}')"
echo "  replacement ready in $(( $(date +%s) - START )) s"
text="$(complete "${POD}")"
[[ "${text}" == *Paris* ]] || fail "the replacement pod gave no completion naming Paris: ${text}"
echo "  completion: The capital of France is${text}"
echo "  init container's log: $(kubectl logs "${POD}" -c seed-cache 2>&1 | tail -1)"

echo "PASS: vLLM's Kubernetes manifests ran on kind with Calico, against Sindri from the Helm chart"

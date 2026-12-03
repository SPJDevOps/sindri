#!/usr/bin/env bash
# M15 gate, download half: huggingface_hub, transformers and datasets against a
# virtual Hugging Face repository that proxies huggingface.co, and a hosted
# organisation that shadows the proxy. Upload is not part of this gate: it is
# served in a later release (SIN-130).
#
#   make up && make build && ./scripts/huggingface-gate.sh
#
# Serves deploy/compose/sindri.yaml, the file `make run` serves, on a fresh
# database and data directory on :8080. Needs network access to huggingface.co:
# the proxy steps really go there. The clients come from a Python venv holding
# huggingface_hub, transformers and datasets: set HF_VENV to one, or this script
# makes one in a temp directory, which takes a while.
#
# Nothing sets HF_HUB_DISABLE_XET: Sindri speaks no Xet, and the clients must
# download without it (ADR 37 decision 4).
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "${ROOT}"
BIN=./bin/sindri
export SINDRI_TOKEN="${SINDRI_TOKEN:-sindri-dev-token}"
PG_CONTAINER="${PG_CONTAINER:-sindri-dev-postgres-1}"
PG_PORT="${SINDRI_PG_PORT:-55432}"
HOST="localhost:8080"
BASE="http://${HOST}"
MODEL="hf-internal-testing/tiny-random-bert"
DATASET="nyu-mll/glue"

fail() { echo "FAIL: $*" >&2; exit 1; }

wait_ready() {
  for _ in $(seq 1 50); do
    curl -fsS "$1/readyz" >/dev/null 2>&1 && return 0
    sleep 0.2
  done
  echo "server at $1 did not become ready" >&2
  return 1
}

if curl -s -o /dev/null --max-time 2 "${BASE}/readyz"; then
  fail "something is already listening on ${HOST}; stop it and rerun"
fi

WORK="$(mktemp -d)"
PIDS=()
cleanup() {
  for p in "${PIDS[@]:-}"; do kill "${p}" 2>/dev/null || true; done
  rm -rf "${WORK}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# Built before HOME is redirected below: go would otherwise fill the temp
# directory with a read-only module cache.
go build -o "${WORK}/hfseed" ./scripts/hfseed

echo "== python clients"
if [ -n "${HF_VENV:-}" ]; then
  PY="${HF_VENV}/bin/python"
  [ -x "${PY}" ] || fail "HF_VENV=${HF_VENV} has no bin/python"
else
  python3 -m venv "${WORK}/venv"
  "${WORK}/venv/bin/pip" install --quiet huggingface_hub transformers datasets
  PY="${WORK}/venv/bin/python"
fi
"${PY}" -c 'import huggingface_hub, transformers, datasets; print("huggingface_hub", huggingface_hub.__version__, "transformers", transformers.__version__, "datasets", datasets.__version__)'

echo "== serve deploy/compose/sindri.yaml on a fresh database and data directory"
DBNAME="sindri_m15_hf"
docker exec -e PGOPTIONS='--client-min-messages=warning' "${PG_CONTAINER}" psql -q -v ON_ERROR_STOP=1 -U sindri -d sindri \
  -c "DROP DATABASE IF EXISTS ${DBNAME}" -c "CREATE DATABASE ${DBNAME}" >/dev/null
export SINDRI_DATA_DIR="${WORK}/data"
mkdir -p "${SINDRI_DATA_DIR}"
DB_URL="postgres://sindri:sindri@127.0.0.1:${PG_PORT}/${DBNAME}?sslmode=disable"
# The same file `make run` serves, with its database pointed at the fresh one.
# It stays beside the original so its relative paths still resolve.
CONFIG="${ROOT}/deploy/compose/.huggingface-gate.yaml"
sed "s#/sindri?sslmode=disable#/${DBNAME}?sslmode=disable#" deploy/compose/sindri.yaml > "${CONFIG}"
trap 'rm -f "${CONFIG}"; cleanup' EXIT
grep -q "/${DBNAME}?" "${CONFIG}" || fail "could not point the config at ${DBNAME}"
"${BIN}" serve --config "${CONFIG}" > "${WORK}/sindri.log" 2>&1 &
PIDS+=("$!")
wait_ready "${BASE}" || { cat "${WORK}/sindri.log" >&2; exit 1; }

AUTH=(-H "Authorization: Bearer ${SINDRI_TOKEN}")
status() { curl -s -o /dev/null -w '%{http_code}' "${AUTH[@]}" "$1"; }

# The environment every client below runs in: its own cache, the endpoint, the
# token. HOME is the temp directory so no user configuration is read.
export HOME="${WORK}/home"
mkdir -p "${HOME}"
export HF_HOME="${WORK}/hf-home"
export HF_ENDPOINT="${BASE}/huggingface/models"
export HF_TOKEN="${SINDRI_TOKEN}"
export HF_HUB_DISABLE_TELEMETRY=1
export HF_HUB_DISABLE_PROGRESS_BARS=1
export DO_NOT_TRACK=1

echo "== 1. whoami-v2 and the model documents through the virtual repository"
"${PY}" - <<PY
from huggingface_hub import HfApi
api = HfApi()
who = api.whoami()
assert who["type"] == "user" and who["orgs"] == [], who
info = api.model_info("${MODEL}")
assert info.sha and len(info.sha) == 40, info
files = [e.path for e in api.list_repo_tree("${MODEL}", recursive=True) if hasattr(e, "size")]
assert "config.json" in files, files
assert api.file_exists("${MODEL}", "config.json")
assert not api.file_exists("${MODEL}", "does-not-exist.txt")
refs = api.list_repo_refs("${MODEL}")
assert any(b.name == "main" for b in refs.branches), refs
print("  whoami, model_info, list_repo_tree, file_exists, list_repo_refs: ok (commit", info.sha[:12] + ")")
PY

echo "== 2. hf_hub_download and snapshot_download of ${MODEL}"
"${PY}" - <<PY
import json
from huggingface_hub import hf_hub_download, snapshot_download
p = hf_hub_download("${MODEL}", "config.json")
assert "model_type" in json.load(open(p)), p
d = snapshot_download("${MODEL}")
import os
names = set()
for root, _, fs in os.walk(d):
    names.update(os.path.relpath(os.path.join(root, f), d) for f in fs)
assert "config.json" in names and len(names) >= 5, names
print("  hf_hub_download and snapshot_download:", len(names), "files")
PY

echo "== 3. AutoConfig and AutoTokenizer"
"${PY}" - <<PY
from transformers import AutoConfig, AutoTokenizer
cfg = AutoConfig.from_pretrained("${MODEL}")
tok = AutoTokenizer.from_pretrained("${MODEL}")
assert cfg.model_type == "bert", cfg
assert tok("hello world")["input_ids"], tok
print("  AutoConfig and AutoTokenizer: ok")
PY

echo "== 4. load_dataset of ${DATASET} (cola)"
"${PY}" - <<PY
from datasets import load_dataset
ds = load_dataset("${DATASET}", "cola", split="train")
assert len(ds) > 1000 and "sentence" in ds.column_names, ds
print("  load_dataset:", len(ds), "rows")
PY

echo "== 5. the second read is the cache's: a GET carries a length, a first one does not"
CFG_URL="${BASE}/huggingface/models/${MODEL}/resolve/main/config.json"
curl -fsS -D "${WORK}/h.txt" -o /dev/null "${AUTH[@]}" "${CFG_URL}"
grep -qi '^content-length:' "${WORK}/h.txt" || fail "a cached file answered with no Content-Length"
if grep -qi '^x-xet\|^link:' "${WORK}/h.txt"; then fail "the response carries Xet headers"; fi
status "${BASE}/huggingface/models/api/models/${MODEL}/revision/main" | grep -qx 200 || fail "revision document is not 200"
curl -fsS "${AUTH[@]}" "${BASE}/huggingface/models/api/models/${MODEL}/tree/main?recursive=true" | grep -q xet && fail "the tree carries xetHash"
echo "  ok"

echo "== 6. a hosted organisation shadows the proxy through the virtual repository"
"${WORK}/hfseed" -dev -database "${DB_URL}" -data "${SINDRI_DATA_DIR}" -repo internal-models -id "hf-internal-testing/hosted-only" >"${WORK}/commit.txt"
COMMIT="$(cat "${WORK}/commit.txt")"
[ "${#COMMIT}" -eq 40 ] || fail "hfseed printed ${COMMIT}"
[ "$(status "${BASE}/huggingface/models/api/models/hf-internal-testing/hosted-only/revision/main")" = 200 ] || fail "the hosted model is not served"
[ "$(status "${BASE}/huggingface/models/api/models/${MODEL}/revision/main")" = 404 ] ||
  fail "${MODEL} is served through the virtual repository although its organisation is hosted here"
[ "$(status "${BASE}/huggingface/hf/api/models/${MODEL}/revision/main")" = 200 ] || fail "the proxy itself stopped serving ${MODEL}"
HF_HOME="${WORK}/hf-home-2" "${PY}" - <<PY
import json
from huggingface_hub import hf_hub_download
from huggingface_hub.errors import RepositoryNotFoundError
p = hf_hub_download("hf-internal-testing/hosted-only", "config.json")
assert json.load(open(p)) == {"hosted": True}, p
try:
    hf_hub_download("${MODEL}", "config.json")
except RepositoryNotFoundError:
    print("  hosted org served; the proxy's model in the same org is not")
else:
    raise SystemExit("FAIL: a proxied model of a hosted organisation was served")
PY

echo "== 7. uploads are refused with the Hub's shape until they exist"
code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "${AUTH[@]}" "${BASE}/huggingface/models/api/repos/create" -d '{}')"
[ "${code}" = 405 ] || fail "POST api/repos/create = ${code}, want 405"

echo "PASS: huggingface gate"

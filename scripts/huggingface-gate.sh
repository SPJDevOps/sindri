#!/usr/bin/env bash
# M15 gate: huggingface_hub, transformers and datasets against a virtual Hugging
# Face repository that proxies huggingface.co, upload into a hosted repository
# over LFS, and a hosted organisation that shadows the proxy.
#
#   make up && make build && ./scripts/huggingface-gate.sh
#
# HF_GATE_LARGE_GIB=3 adds a step that uploads and downloads a file of that many
# gibibytes through the real binary, and reports the server's peak resident set.
# It needs that much disk three times over and is off by default.
#
# Serves deploy/compose/sindri.yaml, the file `make run` serves, on a fresh
# database and data directory on :8080. Needs network access to huggingface.co:
# the proxy steps really go there. The clients come from a Python venv holding
# huggingface_hub, transformers and datasets: set HF_VENV to one, or this script
# makes one in a temp directory, which takes a while.
#
# Downloads run without HF_HUB_DISABLE_XET: Sindri speaks no Xet, and the clients
# must download without it (ADR 37 decision 4). Uploads set it, as the docs say:
# Xet upload is served from v1.11.0 (SIN-136).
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

# ---- upload ----
#
# Uploads go to the hosted repository itself, never to the virtual one, and turn
# Xet off. Downloads keep using the virtual repository.
HOSTED="${BASE}/huggingface/internal-models"
VIRTUAL="${BASE}/huggingface/models"
up() { env HF_ENDPOINT="${HOSTED}" HF_HUB_DISABLE_XET=1 "$@"; }
count() { docker exec "${PG_CONTAINER}" psql -tA -U sindri -d "${DBNAME}" -c "$1"; }
UPID="hf-internal-testing/hosted-only"

echo "== 6. create_repo and upload_folder into the hosted repository (a small model and a file on the LFS path)"
SRC="${WORK}/src"
mkdir -p "${SRC}/onnx"
printf '{"hosted": true}' > "${SRC}/config.json"
printf 'tokens\n' > "${SRC}/vocab.txt"
# A model card with a metadata block: huggingface_hub asks validate-yaml about it before the commit.
printf -- '---\nlicense: apache-2.0\ntags: [gate]\n---\n# widget\n' > "${SRC}/README.md"
"${PY}" - <<PY
import os
# 12 MiB, past the 10 MiB threshold, so preupload answers lfs; random, so it is not a single repeated block.
open("${SRC}/model.bin", "wb").write(os.urandom(12 << 20))
open("${SRC}/onnx/model.onnx", "wb").write(os.urandom(2 << 20))
PY
up "${PY}" - <<PY
import json
from huggingface_hub import HfApi
api = HfApi()
url = api.create_repo("${UPID}", exist_ok=True)
assert str(url).endswith("/huggingface/internal-models/models/${UPID}"), url
api.create_repo("${UPID}", exist_ok=True)   # idempotent
info = api.upload_folder(folder_path="${SRC}", repo_id="${UPID}", commit_message="first")
assert len(info.oid) == 40, info
open("${WORK}/c1.txt", "w").write(info.oid)
tree = {e.path: e for e in api.list_repo_tree("${UPID}", recursive=True) if hasattr(e, "size")}
assert set(tree) == {"config.json", "vocab.txt", "README.md", "model.bin", "onnx/model.onnx"}, tree
assert tree["model.bin"].lfs is not None and tree["config.json"].lfs is None, tree
print("  create_repo twice, upload_folder:", info.oid[:12], "model.bin is LFS, config.json is not")
PY
C1="$(cat "${WORK}/c1.txt")"
[ "${#C1}" -eq 40 ] || fail "upload_folder returned ${C1}"
[ "$(count "SELECT count(*) FROM hf_staged_blobs")" = 0 ] || fail "staged blobs remain after the commit"

echo "== 7. upload_file with parent_commit: the head moves, a stale parent is a 412"
up "${PY}" - <<PY
from huggingface_hub import HfApi
from huggingface_hub.errors import HfHubHTTPError
api = HfApi()
c1 = open("${WORK}/c1.txt").read()
info = api.upload_file(path_or_fileobj=b"second file", path_in_repo="notes.txt", repo_id="${UPID}", parent_commit=c1)
assert info.oid != c1
open("${WORK}/c2.txt", "w").write(info.oid)
try:
    api.upload_file(path_or_fileobj=b"third file", path_in_repo="more.txt", repo_id="${UPID}", parent_commit=c1)
except HfHubHTTPError as e:
    assert e.response.status_code == 412, e
    print("  parent_commit at the head: ok; at an old commit:", e.response.status_code)
else:
    raise SystemExit("FAIL: a stale parent_commit was accepted")
assert api.repo_info("${UPID}").sha == info.oid, "the refused commit moved the branch"
PY

echo "== 8. a download through the virtual repository is byte for byte what was uploaded"
HF_HOME="${WORK}/hf-home-3" HF_ENDPOINT="${VIRTUAL}" "${PY}" - <<PY
import hashlib, os
from huggingface_hub import snapshot_download
def sha(p):
    h = hashlib.sha256()
    with open(p, "rb") as f:
        for b in iter(lambda: f.read(1 << 20), b""):
            h.update(b)
    return h.hexdigest()
d = snapshot_download("${UPID}")
for rel in ["config.json", "vocab.txt", "README.md", "model.bin", "onnx/model.onnx"]:
    assert sha(os.path.join(d, rel)) == sha(os.path.join("${SRC}", rel)), rel
assert open(os.path.join(d, "notes.txt"), "rb").read() == b"second file"
print("  snapshot_download of the hosted model through the virtual repository: 6 files")
PY

echo "== 9. the same bytes again are the same commit, and nothing is stored twice"
BLOBS="$(count "SELECT count(*) FROM blobs")"
up "${PY}" - <<PY
from huggingface_hub import HfApi
api = HfApi()
api.create_repo("hf-internal-testing/hosted-copy", exist_ok=True)
info = api.upload_folder(folder_path="${SRC}", repo_id="hf-internal-testing/hosted-copy")
c1 = open("${WORK}/c1.txt").read()
assert info.oid == c1, f"the same tree is commit {info.oid}, want {c1}"
print("  the same tree uploaded to another id is the same commit", info.oid[:12])
PY
AFTER="$(count "SELECT count(*) FROM blobs")"
# Only the manifest of the copy's own commit can be new; it is the same manifest, so none is.
[ "${AFTER}" = "${BLOBS}" ] || fail "a second upload of identical bytes stored ${BLOBS} -> ${AFTER} blobs"
echo "  blobs: ${BLOBS} before, ${AFTER} after"

echo "== 10. a rotation of the signing key does not stop the next upload"
"${BIN}" huggingface rotate-signing-key --server "${BASE}" | grep -q "signing key .* is current; 2 keys verify" || fail "rotate-signing-key did not report two keys"
up "${PY}" - <<PY
from huggingface_hub import HfApi
info = HfApi().upload_file(path_or_fileobj=b"after the rotation", path_in_repo="rotated.txt", repo_id="${UPID}")
print("  upload after a rotation:", info.oid[:12])
PY

echo "== 11. the hf command uploads too, and a proxy or virtual repository refuses an upload"
mkdir -p "${WORK}/cli"
printf 'from the cli' > "${WORK}/cli/readme.txt"
up "$(dirname "${PY}")/hf" upload "hf-internal-testing/hosted-cli" "${WORK}/cli" --quiet >/dev/null 2>"${WORK}/hf-cli.err" || { cat "${WORK}/hf-cli.err" >&2; fail "hf upload failed"; }
for repo in hf models; do
  code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "${AUTH[@]}" "${BASE}/huggingface/${repo}/api/repos/create" -d '{"name":"x","organization":"acme"}')"
  [ "${code}" = 405 ] || fail "POST api/repos/create on ${repo} = ${code}, want 405"
done
# Without HF_HUB_DISABLE_XET a client with hf_xet is told what to set.
code="$(curl -s -o "${WORK}/xet.txt" -w '%{http_code}' "${AUTH[@]}" "${HOSTED}/api/models/${UPID}/xet-write-token/main")"
[ "${code}" = 405 ] && grep -q "HF_HUB_DISABLE_XET=1" "${WORK}/xet.txt" || fail "xet-write-token = ${code}: $(cat "${WORK}/xet.txt")"
echo "  hf upload ok; proxy and virtual answer 405; the Xet token names HF_HUB_DISABLE_XET=1"

echo "== 12. a hosted organisation shadows the proxy through the virtual repository"
[ "$(status "${VIRTUAL}/api/models/${UPID}/revision/main")" = 200 ] || fail "the hosted model is not served"
[ "$(status "${VIRTUAL}/api/models/${MODEL}/revision/main")" = 404 ] ||
  fail "${MODEL} is served through the virtual repository although its organisation is hosted here"
[ "$(status "${BASE}/huggingface/hf/api/models/${MODEL}/revision/main")" = 200 ] || fail "the proxy itself stopped serving ${MODEL}"
HF_HOME="${WORK}/hf-home-2" "${PY}" - <<PY
import json
from huggingface_hub import hf_hub_download
from huggingface_hub.errors import RepositoryNotFoundError
p = hf_hub_download("${UPID}", "config.json")
assert json.load(open(p)) == {"hosted": True}, p
try:
    hf_hub_download("${MODEL}", "config.json")
except RepositoryNotFoundError:
    print("  hosted org served; the proxy's model in the same org is not")
else:
    raise SystemExit("FAIL: a proxied model of a hosted organisation was served")
PY

if [ -n "${HF_GATE_LARGE_GIB:-}" ]; then
  echo "== 13. a ${HF_GATE_LARGE_GIB} GiB file through the real binary"
  BIGSRC="${WORK}/big"
  mkdir -p "${BIGSRC}"
  "${PY}" - <<PY
import os
# A random mebibyte with a counter over its start, so no two blocks are equal and the file is quick to make.
block = bytearray(os.urandom(1 << 20))
with open("${BIGSRC}/big.bin", "wb") as f:
    for i in range(${HF_GATE_LARGE_GIB} * 1024):
        block[:8] = i.to_bytes(8, "big")
        f.write(block)
PY
  SERVER_PID="${PIDS[0]}"
  : > "${WORK}/rss.txt"
  ( while kill -0 "${SERVER_PID}" 2>/dev/null; do ps -o rss= -p "${SERVER_PID}" >> "${WORK}/rss.txt"; sleep 0.2; done ) &
  SAMPLER=$!
  PIDS+=("${SAMPLER}")
  start="$(date +%s)"
  up "${PY}" - <<PY
from huggingface_hub import HfApi
api = HfApi()
api.create_repo("hf-internal-testing/hosted-big", exist_ok=True)
info = api.upload_folder(folder_path="${BIGSRC}", repo_id="hf-internal-testing/hosted-big")
print("  uploaded", info.oid[:12])
PY
  echo "  upload took $(( $(date +%s) - start )) s"
  grep "hugging face upload completed" "${WORK}/sindri.log" | tail -1 | sed 's/^/  server log: /'
  grep -q "hugging face upload completed" "${WORK}/sindri.log" || fail "the server logged no completion of the multipart upload"
  start="$(date +%s)"
  HF_HOME="${WORK}/hf-home-big" HF_ENDPOINT="${VIRTUAL}" "${PY}" - <<PY
import hashlib
from huggingface_hub import hf_hub_download
def sha(p):
    h = hashlib.sha256()
    with open(p, "rb") as f:
        for b in iter(lambda: f.read(8 << 20), b""):
            h.update(b)
    return h.hexdigest()
p = hf_hub_download("hf-internal-testing/hosted-big", "big.bin")
assert sha(p) == sha("${BIGSRC}/big.bin"), "the downloaded file differs from the uploaded one"
print("  downloaded through the virtual repository, sha256 equal")
PY
  echo "  download took $(( $(date +%s) - start )) s"
  kill "${SAMPLER}" 2>/dev/null || true
  echo "  server peak RSS during upload and download: $(( $(sort -n "${WORK}/rss.txt" | tail -1) / 1024 )) MiB (baseline $(( $(head -1 "${WORK}/rss.txt") / 1024 )) MiB) for a ${HF_GATE_LARGE_GIB} GiB file"
  rm -rf "${BIGSRC}" "${WORK}/hf-home-big"
fi

echo "== 14. an administrator removes a repository id and releases the organisation's claim"
curl -fsS -X DELETE "${AUTH[@]}" "${BASE}/api/v1/repositories/internal-models/huggingface/models%2Fhf-internal-testing%2Fhosted-copy" | grep -q '"commits_removed":1' || fail "deleting hosted-copy"
[ "$(curl -s -o /dev/null -w '%{http_code}' -X DELETE "${AUTH[@]}" "${BASE}/api/v1/repositories/internal-models/claims/hf-internal-testing")" = 409 ] ||
  fail "released an organisation that still holds commits"
for id in hosted-only hosted-cli hosted-big; do
  curl -s -o /dev/null -X DELETE "${AUTH[@]}" "${BASE}/api/v1/repositories/internal-models/huggingface/models%2Fhf-internal-testing%2F${id}"
done
curl -fsS -X DELETE "${AUTH[@]}" "${BASE}/api/v1/repositories/internal-models/claims/hf-internal-testing" | grep -q '"released"' || fail "releasing the organisation"
[ "$(status "${VIRTUAL}/api/models/${MODEL}/revision/main")" = 200 ] ||
  fail "${MODEL} is not served through the virtual repository after the claim was released"
echo "  the id was deleted, the claim released, and the proxy's model is served again"

echo "== 15. the Python scripts on docs/clients/huggingface.md run as written"
# Taken from the page between its markers and run unchanged, in an environment
# without the gate's HF_ variables, so each script must set its own endpoint,
# token and Xet switch. It runs after step 14 because the download script reads
# hf-internal-testing/tiny-random-bert through the proxy. The scripts get an
# unreachable HTTPS proxy, so one that forgot its endpoint cannot quietly reach
# huggingface.co instead: only Sindri, on localhost, is exempt.
DOC="${ROOT}/docs/clients/huggingface.md"
doc_block() {
  awk -v begin="<!-- hf:$1 -->" -v end="<!-- /hf:$1 -->" \
    '$0==begin{f=1;next}$0==end{f=0}f' "${DOC}" | sed '1d;$d'
}
DOCRUN="${WORK}/docrun"
mkdir -p "${DOCRUN}/model-dir"
for name in python-download python-upload; do
  doc_block "${name}" > "${DOCRUN}/${name}.py"
  [ -s "${DOCRUN}/${name}.py" ] || fail "docs/clients/huggingface.md has no ${name} block"
done
printf '{"model_type": "bert"}\n' > "${DOCRUN}/model-dir/config.json"
head -c 4096 /dev/urandom > "${DOCRUN}/weights.bin"
for name in python-download python-upload; do
  ( cd "${DOCRUN}" &&
    env -u HF_ENDPOINT -u HF_TOKEN -u HF_HUB_DISABLE_XET HF_HOME="${WORK}/hf-home-docs" \
      HTTPS_PROXY=http://127.0.0.1:9 HTTP_PROXY=http://127.0.0.1:9 NO_PROXY=localhost,127.0.0.1 \
      "${PY}" "${name}.py" > "${name}.out" 2>&1 ) || { cat "${DOCRUN}/${name}.out" >&2; fail "the ${name} script on the docs page failed"; }
  echo "  ${name}: ok ($(tail -1 "${DOCRUN}/${name}.out"))"
done

echo "PASS: huggingface gate"

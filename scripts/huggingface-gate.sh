#!/usr/bin/env bash
# M15 gate: huggingface_hub, transformers and datasets against a virtual Hugging
# Face repository that proxies huggingface.co, upload into a hosted repository
# over Xet (and over LFS for clients that do not speak Xet), and a hosted
# organisation that shadows the proxy.
#
#   make up && make build && ./scripts/huggingface-gate.sh
#
# HF_GATE_LARGE_GIB=3 adds a step that uploads (over Xet) and downloads a file of
# that many gibibytes through the real binary, and reports the server's peak
# resident set.
# It needs that much disk three times over and is off by default.
#
# Serves deploy/compose/sindri.yaml, the file `make run` serves, on a fresh
# database and data directory on :8080. Needs network access to huggingface.co:
# the proxy steps really go there. The clients come from a Python venv holding
# huggingface_hub, transformers and datasets: set HF_VENV to one, or this script
# makes one in a temp directory, which takes a while. The older-client step
# uses HF_VENV_133 (huggingface_hub 1.33.0, hf_xet 1.6.0) and HF_VENV_036
# (huggingface_hub 0.36.2, hf_xet 1.1.10) when set, else makes them.
#
# Downloads never use Xet: Sindri serves downloads through its own read routes
# (ADR 37 decision 4). Uploads run with Xet on, the clients' default, from
# v1.11.0 (SIN-136); the server log proves which path each step took, and one
# step sets HF_HUB_DISABLE_XET=1 to keep the LFS path proven.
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
"${PY}" -c 'from importlib.metadata import version; print("  huggingface_hub", version("huggingface_hub"), "hf_xet", version("hf_xet"))' || fail "the python clients lack huggingface_hub or hf_xet"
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
# Uploads go to the hosted repository itself, never to the virtual one, and use
# Xet, the clients' default. upl() is the LFS path. Downloads keep using the
# virtual repository.
HOSTED="${BASE}/huggingface/internal-models"
VIRTUAL="${BASE}/huggingface/models"
up() { env HF_ENDPOINT="${HOSTED}" "$@"; }
upl() { env HF_ENDPOINT="${HOSTED}" HF_HUB_DISABLE_XET=1 "$@"; }
# The server logs one JSON line per request. mark() notes where the log ends;
# the counters below read what a step added after it.
LOG="${WORK}/sindri.log"
LOGMARK=0
mark() { LOGMARK="$(wc -l < "${LOG}" | tr -d ' ')"; }
logged() { tail -n +"$((LOGMARK + 1))" "${LOG}"; }
# calls METHOD PATH-FRAGMENT [STATUS]: requests since mark() with that method, a path
# containing the fragment, and (default 200) that status.
calls() { logged | grep -c "\"method\":\"$1\",\"path\":\"[^\"]*$2[^\"]*\",\"status\":${3:-200}" || true; }
xorbs() { calls POST /cas/v1/xorbs/default/; }
shards() { calls POST /cas/v2/shards; }
cas_lines() { logged | grep -c '"path":"[^"]*/cas/' || true; }
lfs_lines() { logged | grep -c '"path":"[^"]*/lfs/\|"path":"[^"]*/info/lfs/' || true; }
want() { [ "$2" = "$3" ] || fail "$1: got $2, want $3"; }
want_ge() { [ "$2" -ge "$3" ] || fail "$1: got $2, want at least $3"; }
count() { docker exec "${PG_CONTAINER}" psql -tA -U sindri -d "${DBNAME}" -c "$1"; }
UPID="hf-internal-testing/hosted-only"

echo "== 6. create_repo and upload_folder into the hosted repository over Xet (a small model and a file past the inline limit)"
SRC="${WORK}/src"
mkdir -p "${SRC}/onnx"
printf '{"hosted": true}' > "${SRC}/config.json"
printf 'tokens\n' > "${SRC}/vocab.txt"
# A model card with a metadata block: huggingface_hub asks validate-yaml about it before the commit.
printf -- '---\nlicense: apache-2.0\ntags: [gate]\n---\n# widget\n' > "${SRC}/README.md"
"${PY}" - <<PY
import os
# 12 MiB, past the 10 MiB threshold, so preupload answers lfs and the client uploads it over Xet; random, so it is not a single repeated block.
open("${SRC}/model.bin", "wb").write(os.urandom(12 << 20))
open("${SRC}/onnx/model.onnx", "wb").write(os.urandom(2 << 20))
PY
mark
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
want_ge "step 6 Xet token requests" "$(calls GET /xet-write-token/)" 1
want_ge "step 6 xorb uploads" "$(xorbs)" 1
want_ge "step 6 shard uploads" "$(shards)" 1
want "step 6 LFS requests (Xet is on)" "$(lfs_lines)" 0
echo "  over Xet: $(xorbs) xorb POST(s), $(shards) shard POST(s), no LFS request"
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
history = api.list_repo_commits("${UPID}")
assert [c.commit_id for c in history] == [info.oid, c1], history
assert history[1].title == "first" and history[0].authors and history[0].created_at, history
print("  list_repo_commits: the two commits, newest first")
# 52 more on a branch, so that the client follows the link to a second page.
api.create_branch("${UPID}", branch="history")
for i in range(52):
    api.upload_file(path_or_fileobj=str(i).encode(), path_in_repo="n.txt", repo_id="${UPID}", revision="history")
assert len(api.list_repo_commits("${UPID}", revision="history")) == 54, "the second page is missing"
print("  list_repo_commits: 54 commits over two pages")
api.delete_branch("${UPID}", branch="history")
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
mark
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
# The cache from step 6 knows every xorb: the copy sends its shard and no xorb.
want "step 9 xorb uploads of the copy" "$(xorbs)" 0
want_ge "step 9 shard uploads of the copy" "$(shards)" 1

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
# Over the 10 MiB at which hf_xet and the hub client choose Xet, so the hf command is proven over it.
"${PY}" -c 'import os, sys; open(sys.argv[1], "wb").write(os.urandom(12 << 20))' "${WORK}/cli/weights.bin"
mark
up "$(dirname "${PY}")/hf" upload "hf-internal-testing/hosted-cli" "${WORK}/cli" --quiet >/dev/null 2>"${WORK}/hf-cli.err" || { cat "${WORK}/hf-cli.err" >&2; fail "hf upload failed"; }
want_ge "step 11 hf upload xorbs" "$(xorbs)" 1
for repo in hf models; do
  code="$(curl -s -o /dev/null -w '%{http_code}' -X POST "${AUTH[@]}" "${BASE}/huggingface/${repo}/api/repos/create" -d '{"name":"x","organization":"acme"}')"
  [ "${code}" = 405 ] || fail "POST api/repos/create on ${repo} = ${code}, want 405"
done
# The write token carries what hf_xet needs; the read token is never served.
code="$(curl -s -D "${WORK}/xet-h.txt" -o "${WORK}/xet.txt" -w '%{http_code}' "${AUTH[@]}" "${HOSTED}/api/models/${UPID}/xet-write-token/main")"
[ "${code}" = 200 ] || fail "xet-write-token = ${code}: $(cat "${WORK}/xet.txt")"
for h in x-xet-access-token x-xet-cas-url x-xet-token-expiration; do
  grep -qi "^${h}:" "${WORK}/xet-h.txt" || fail "xet-write-token carries no ${h}"
done
code="$(curl -s -o /dev/null -w '%{http_code}' "${AUTH[@]}" "${HOSTED}/api/models/${UPID}/xet-read-token/main")"
[ "${code}" = 405 ] || fail "xet-read-token = ${code}, want 405"
echo "  hf upload ok; proxy and virtual answer 405; xet-write-token answers 200 with its three headers; xet-read-token answers 405"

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

# Random bytes in a file: gate_file PATH MIB.
gate_file() { "${PY}" -c 'import os, sys; open(sys.argv[1], "wb").write(os.urandom(int(sys.argv[2]) << 20))' "$1" "$2"; }

echo "== 13. Xet dedup: the same bytes at a new path send no xorb, a changed first mebibyte sends one"
gate_file "${WORK}/base.bin" 12
"${PY}" -c '
import os, sys
data = open(sys.argv[1], "rb").read()
open(sys.argv[2], "wb").write(os.urandom(1 << 20) + data[1 << 20:])' "${WORK}/base.bin" "${WORK}/changed.bin"
mark
up "${PY}" -c '
import sys
from huggingface_hub import HfApi
HfApi().upload_file(path_or_fileobj=sys.argv[1], path_in_repo=sys.argv[2], repo_id=sys.argv[3])' "${WORK}/base.bin" base.bin "${UPID}"
want_ge "step 13 first upload xorbs" "$(xorbs)" 1
mark
up "${PY}" -c '
import sys
from huggingface_hub import HfApi
HfApi().upload_file(path_or_fileobj=sys.argv[1], path_in_repo=sys.argv[2], repo_id=sys.argv[3])' "${WORK}/base.bin" same-bytes.bin "${UPID}"
want "step 13 xorbs for the same bytes at a new path" "$(xorbs)" 0
want_ge "step 13 shards for the same bytes at a new path" "$(shards)" 1
mark
up "${PY}" -c '
import sys
from huggingface_hub import HfApi
HfApi().upload_file(path_or_fileobj=sys.argv[1], path_in_repo=sys.argv[2], repo_id=sys.argv[3])' "${WORK}/changed.bin" changed.bin "${UPID}"
want "step 13 xorbs for a file with one changed mebibyte" "$(xorbs)" 1
echo "  same bytes at a new path: shard only; first mebibyte changed: exactly one new xorb"

echo "== 14. another actor with a machine token and the same cache sends no xorb"
ACTOR_TOKEN="$(curl -fsS -X POST "${AUTH[@]}" -H 'Content-Type: application/json' "${BASE}/api/v1/tokens" \
  -d '{"name":"hf-gate-actor","role":"write","repository":"internal-models"}' | "${PY}" -c 'import json, sys; print(json.load(sys.stdin)["token"])')" ||
  fail "minting the machine token failed"
[ -n "${ACTOR_TOKEN}" ] || fail "no machine token was minted"
mark
up env HF_TOKEN="${ACTOR_TOKEN}" "${PY}" -c '
import sys
from huggingface_hub import HfApi
HfApi().upload_file(path_or_fileobj=sys.argv[1], path_in_repo=sys.argv[2], repo_id=sys.argv[3])' "${WORK}/base.bin" actor.bin "${UPID}"
want "step 14 xorbs of the second actor" "$(xorbs)" 0
want_ge "step 14 shards of the second actor" "$(shards)" 1
"${PY}" -c '
import sys
from huggingface_hub import HfApi
names = {e.path for e in HfApi().list_repo_tree(sys.argv[1], recursive=True) if hasattr(e, "size")}
assert "actor.bin" in names, names' "${UPID}" || fail "the second actor's commit did not place actor.bin"
echo "  machine token upload: shard only, and the commit placed actor.bin"

echo "== 15. a commit refused by a stale parent leaves xorbs staged; a retry with a fresh cache sends the xorb again and succeeds"
gate_file "${WORK}/retry.bin" 12
C_OLD="$(cat "${WORK}/c1.txt")"
cat > "${WORK}/stale.py" <<'PY'
import sys
from huggingface_hub import HfApi
from huggingface_hub.errors import HfHubHTTPError
path, parent = sys.argv[1], sys.argv[2]
repo = sys.argv[3]
if parent:
    try:
        HfApi().upload_file(path_or_fileobj=path, path_in_repo="retry.bin", repo_id=repo, parent_commit=parent)
    except HfHubHTTPError as e:
        assert e.response.status_code == 412, e
        print("  refused:", e.response.status_code)
    else:
        raise SystemExit("FAIL: a stale parent_commit was accepted")
else:
    HfApi().upload_file(path_or_fileobj=path, path_in_repo="retry.bin", repo_id=repo)
    assert "retry.bin" in HfApi().list_repo_files(repo), "retry.bin is not in the tree"
    print("  committed")
PY
mark
up env HF_HOME="${WORK}/hf-home-retry" "${PY}" "${WORK}/stale.py" "${WORK}/retry.bin" "${C_OLD}" "${UPID}"
want "step 15 xorbs of the refused attempt" "$(xorbs)" 1
want_ge "step 15 shards of the refused attempt" "$(shards)" 1
mark
up env HF_HOME="${WORK}/hf-home-retry2" "${PY}" "${WORK}/stale.py" "${WORK}/retry.bin" "" "${UPID}"
want "step 15 xorbs of the retry with a fresh cache" "$(xorbs)" 1
want_ge "step 15 shards of the retry" "$(shards)" 1
echo "  the staged xorb was posted again (200) and the retry committed"

DOC="${ROOT}/docs/clients/huggingface.md"
doc_block() {
  awk -v begin="<!-- hf:$1 -->" -v end="<!-- /hf:$1 -->" \
    '$0==begin{f=1;next}$0==end{f=0}f' "${DOC}" | sed '1d;$d'
}
echo "== 16. expired staging: the client fails naming cas/v2/shards, and clearing its Xet cache is the remedy"
gate_file "${WORK}/expire.bin" 12
cat > "${WORK}/expire.py" <<'PY'
import sys
from huggingface_hub import HfApi
from huggingface_hub.errors import HfHubHTTPError
path, parent, mode = sys.argv[1], sys.argv[2], sys.argv[4]
try:
    HfApi().upload_file(path_or_fileobj=path, path_in_repo="expire.bin", repo_id=sys.argv[3], parent_commit=parent or None)
except Exception as e:
    msg = str(e)
    if mode == "stale":
        assert isinstance(e, HfHubHTTPError) and e.response.status_code == 412, repr(e)
        print("  staged, then refused:", e.response.status_code)
    else:
        assert "400" in msg and "cas/v2/shards" in msg, msg
        print("  failed as documented:", msg.splitlines()[0][:160])
else:
    if mode != "ok":
        raise SystemExit("FAIL: the upload succeeded in mode " + mode)
    print("  committed")
PY
EXP_HOME="${WORK}/hf-home-expire"
up env HF_HOME="${EXP_HOME}" "${PY}" "${WORK}/expire.py" "${WORK}/expire.bin" "${C_OLD}" "${UPID}" stale
[ "$(count "SELECT count(*) FROM hf_staged_xorbs")" -ge 1 ] || fail "no xorb was staged"
count "UPDATE hf_staged_xorbs SET expires_at = now() - interval '1 minute'" >/dev/null
mark
up env HF_HOME="${EXP_HOME}" "${PY}" "${WORK}/expire.py" "${WORK}/expire.bin" "" "${UPID}" fail
want "step 16 xorbs while the cache believes they are staged" "$(xorbs)" 0
want "step 16 successful shards" "$(shards)" 0
ls -d "${EXP_HOME}"/xet/http___localhost-* >/dev/null 2>&1 || fail "the client has no Xet cache directory for this endpoint"
doc_block xet-cache-clear > "${WORK}/xet-cache-clear.sh"
[ -s "${WORK}/xet-cache-clear.sh" ] || fail "docs/clients/huggingface.md has no xet-cache-clear block"
env -u HF_XET_CACHE HF_ENDPOINT="${HOSTED}" HF_HOME="${EXP_HOME}" bash "${WORK}/xet-cache-clear.sh"
if ls -d "${EXP_HOME}"/xet/http___localhost-* >/dev/null 2>&1; then fail "the documented command left the endpoint's Xet cache directory"; fi
mark
up env HF_HOME="${EXP_HOME}" "${PY}" "${WORK}/expire.py" "${WORK}/expire.bin" "" "${UPID}" ok
want "step 16 xorbs after clearing the cache" "$(xorbs)" 1
want_ge "step 16 shards after clearing the cache" "$(shards)" 1
echo "  400 on cas/v2/shards with the cache kept; the same upload succeeds once the endpoint's cache directory is removed"

echo "== 17. an expired write token is refreshed through the token route before any CAS call"
gate_file "${WORK}/refresh.bin" 12
mark
"${PY}" - "${HOSTED}" "${WORK}/refresh.bin" "${UPID}" > "${WORK}/refresh.out" <<'PY'
import sys, time
import hf_xet
hosted, path, repo = sys.argv[1:4]
if not hasattr(hf_xet, "XetSession"):
    from importlib.metadata import version
    raise SystemExit("FAIL: hf_xet " + version("hf_xet") + " has no XetSession; step 17 needs hf_xet 1.8 or newer")
import os
s = hf_xet.XetSession()
with s.new_upload_commit(endpoint=f"{hosted}/cas", token="stale", token_expiry_unix_secs=int(time.time()) - 60,
        token_refresh_url=f"{hosted}/api/models/{repo}/xet-write-token/main",
        token_refresh_headers={"Authorization": "Bearer " + os.environ["HF_TOKEN"]}) as c:
    h = c.start_upload_file(path, sha256=hf_xet.COMPUTE_SHA256)
print("  result:", h.result())
PY
cat "${WORK}/refresh.out"
[ "$(calls GET /xet-write-token/)" -ge 1 ] || fail "the stale token was never refreshed"
logged > "${WORK}/refresh.log"
first="$(grep -m1 -n '/xet-write-token/\|/cas/' "${WORK}/refresh.log" || true)"
case "${first}" in *xet-write-token*) ;; *) fail "a CAS call came before the token refresh: ${first}" ;; esac
want_ge "step 17 shards after a refresh" "$(shards)" 1
echo "  token route called first, then the shard went through"
echo "== 18. with HF_HUB_DISABLE_XET=1 the same upload goes over LFS and never touches /cas/"
gate_file "${WORK}/lfs.bin" 12
mark
upl env HF_HOME="${WORK}/hf-home-lfs" "${PY}" -c '
import sys
from huggingface_hub import HfApi
info = HfApi().upload_file(path_or_fileobj=sys.argv[1], path_in_repo="lfs.bin", repo_id=sys.argv[2])
assert any(e.path == "lfs.bin" and e.lfs is not None for e in HfApi().list_repo_tree(sys.argv[2])), "lfs.bin is not LFS"' "${WORK}/lfs.bin" "${UPID}"
want "step 18 CAS requests with Xet off" "$(cas_lines)" 0
want_ge "step 18 LFS requests" "$(lfs_lines)" 1
want_ge "step 18 LFS batch requests" "$(calls POST /info/lfs/objects/batch)" 1
echo "  LFS batch used, no /cas/ request"

echo "== 19. older clients: 1.33.0 with hf_xet 1.6.0 uploads over Xet, 0.36.2 with hf_xet 1.1.10 over LFS"
old_venv() { # old_venv ENVVAR DIR PIP-SPECS...
  local have="${!1:-}" dir="$2"; shift 2
  if [ -n "${have}" ]; then echo "${have}"; return; fi
  python3 -m venv "${WORK}/${dir}" >&2 || return 1
  "${WORK}/${dir}/bin/pip" install --quiet "$@" >&2 || return 1
  echo "${WORK}/${dir}"
}
V133="$(old_venv HF_VENV_133 venv133 huggingface_hub==1.33.0 hf_xet==1.6.0)" || fail "could not make the 1.33.0 venv"
V036="$(old_venv HF_VENV_036 venv036 huggingface_hub==0.36.2 hf_xet==1.1.10)" || fail "could not make the 0.36.2 venv"
cat > "${WORK}/old.py" <<'PY'
import hashlib, sys
import huggingface_hub
from importlib.metadata import version
from huggingface_hub import HfApi, hf_hub_download
path, name, repo, virtual = sys.argv[1:5]
want_hub, want_xet = sys.argv[6:8]
assert (version("huggingface_hub"), version("hf_xet")) == (want_hub, want_xet), (version("huggingface_hub"), version("hf_xet"), "want", want_hub, want_xet)
HfApi().upload_file(path_or_fileobj=path, path_in_repo=name, repo_id=repo)
p = hf_hub_download(repo, name, endpoint=virtual, cache_dir=sys.argv[5])
def sha(f):
    return hashlib.sha256(open(f, "rb").read()).hexdigest()
assert sha(p) == sha(path), "downloaded bytes differ"
history = HfApi().list_repo_commits(repo)
assert history[0].title and history[0].created_at and history[-1].title == "first", history
print("  huggingface_hub", huggingface_hub.__version__, "uploaded and downloaded", name)
PY
gate_file "${WORK}/old133.bin" 12
mark
up env HF_HOME="${WORK}/hf-home-133" "${V133}/bin/python" "${WORK}/old.py" "${WORK}/old133.bin" old133.bin "${UPID}" "${VIRTUAL}" "${WORK}/hf-cache-133" 1.33.0 1.6.0
want_ge "step 19 1.33.0 xorbs" "$(xorbs)" 1
want_ge "step 19 1.33.0 shards" "$(shards)" 1
want "step 19 1.33.0 LFS requests" "$(lfs_lines)" 0
gate_file "${WORK}/old036.bin" 12
mark
up env HF_HOME="${WORK}/hf-home-036" "${V036}/bin/python" "${WORK}/old.py" "${WORK}/old036.bin" old036.bin "${UPID}" "${VIRTUAL}" "${WORK}/hf-cache-036" 0.36.2 1.1.10
want "step 19 0.36.2 CAS requests" "$(cas_lines)" 0
want_ge "step 19 0.36.2 LFS requests" "$(lfs_lines)" 1
want_ge "step 19 0.36.2 LFS batch requests" "$(calls POST /info/lfs/objects/batch)" 1
echo "  1.33.0 over Xet (shards and xorbs), 0.36.2 over LFS (batch, no /cas/)"

if [ -n "${HF_GATE_LARGE_GIB:-}" ]; then
  echo "== 20. a ${HF_GATE_LARGE_GIB} GiB file through the real binary, uploaded over Xet"
  BIGSRC="${WORK}/big"
  mkdir -p "${BIGSRC}"
  "${PY}" - <<PY
import os
# Fresh random bytes throughout: Xet deduplicates chunks, so a repeated block would upload as one xorb.
with open("${BIGSRC}/big.bin", "wb") as f:
    for i in range(${HF_GATE_LARGE_GIB} * 1024):
        f.write(os.urandom(1 << 20))
PY
  SERVER_PID="${PIDS[0]}"
  : > "${WORK}/rss.txt"
  ( while kill -0 "${SERVER_PID}" 2>/dev/null; do ps -o rss= -p "${SERVER_PID}" >> "${WORK}/rss.txt"; sleep 0.2; done ) &
  SAMPLER=$!
  PIDS+=("${SAMPLER}")
  start="$(date +%s)"
  mark
  up "${PY}" - <<PY
from huggingface_hub import HfApi
api = HfApi()
api.create_repo("hf-internal-testing/hosted-big", exist_ok=True)
info = api.upload_folder(folder_path="${BIGSRC}", repo_id="hf-internal-testing/hosted-big")
print("  uploaded", info.oid[:12])
PY
  echo "  upload took $(( $(date +%s) - start )) s"
  want_ge "large upload xorbs" "$(xorbs)" 1
  want_ge "large upload shards" "$(shards)" 1
  want "large upload LFS requests" "$(lfs_lines)" 0
  echo "  over Xet: $(xorbs) xorb POST(s), $(shards) shard POST(s)"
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

echo "== 21. an administrator removes a repository id and releases the organisation's claim"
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

echo "== 22. the Python scripts on docs/clients/huggingface.md run as written"
# Taken from the page between its markers and run unchanged, in an environment
# without the gate's HF_ variables, so each script must set its own endpoint
# and token (Xet needs no switch). It runs after step 21 because the download script reads
# hf-internal-testing/tiny-random-bert through the proxy. The scripts get an
# unreachable HTTPS proxy, so one that forgot its endpoint cannot quietly reach
# huggingface.co instead: only Sindri, on localhost, is exempt.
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

#!/usr/bin/env bash
# M15 gate: vLLM serving models from a Sindri virtual Hugging Face repository
# with no route to the internet (SIN-137).
#
#   make up && make build && ./scripts/vllm-gate.sh
#
# Cases, each checked by one completion from a real vLLM container:
#   (a) a model warmed through the proxy is served after the proxy's upstream is
#       cut, to a vLLM with an empty cache;
#   (b) a model downloaded on the "connected side" and uploaded to a hosted
#       repository is served through the virtual one;
#   (c) a warm cache with HF_HUB_OFFLINE=1 makes no request to Sindri.
#
# VLLM_GATE_SHARDED_MODEL=Qwen/Qwen2.5-3B-Instruct adds a realistic model, one the
# Hub ships as model.safetensors.index.json and shards (SIN-139): warmed through
# the proxy and served after the cut, then carried, uploaded and served from the
# hosted repository, with times and Sindri's peak RSS printed. It downloads the
# model from the Hub twice (about 12 GB for that one), needs about 20 GB of free
# disk, and Docker with 12 GB of memory: it runs in bfloat16.
#
# How the network is held shut:
#   * vLLM runs on an --internal Docker network, which has no route out. A probe
#     container on it must fail to reach huggingface.co, stats.vllm.ai and an IP.
#   * Its only way out is a relay container that forwards one port to Sindri on
#     the host. The relay counts connections, so (c) can assert zero.
#   * Sindri's own upstream is cut by restarting it with HTTPS_PROXY pointed at a
#     proxy that refuses everything and logs every attempt. After the cut, (a)
#     and (b) assert that log did not grow: Sindri did not even try the Hub.
#
# The blocks of docs/clients/vllm.md run unchanged, through a `docker` shim that
# puts `docker run` on the isolated network and drops -p, since an internal
# network publishes no ports. A second relay publishes vLLM's port instead.
#
# Needs network access to huggingface.co (the model is warmed and downloaded
# from the real Hub) and about 4 GB of disk for the vLLM image. Set VLLM_IMAGE to
# override the image, which defaults to the CPU build for this machine's
# architecture. HF_VENV may name a venv with huggingface_hub and pyyaml; without
# it the script makes one, which takes a moment.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "${ROOT}"
BIN=./bin/sindri
export SINDRI_TOKEN="${SINDRI_TOKEN:-sindri-dev-token}"
PG_CONTAINER="${PG_CONTAINER:-sindri-dev-postgres-1}"
PG_PORT="${SINDRI_PG_PORT:-55432}"
HOST="localhost:8080"
BASE="http://${HOST}"
DOC="${ROOT}/docs/clients/vllm.md"

case "$(uname -m)" in
  arm64 | aarch64) ARCH_TAG="arm64" ;;
  x86_64 | amd64) ARCH_TAG="x86_64" ;;
  *) echo "unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac
export VLLM_IMAGE="${VLLM_IMAGE:-vllm/vllm-openai-cpu:v0.34.0-${ARCH_TAG}}"

NET="sindri-vllm-gate-net"
RELAY_IN="sindri-vllm-gate-relay-in"
RELAY_OUT="sindri-vllm-gate-relay-out"
VOLUME="vllm-models" # the volume the page's blocks mount

fail() { echo "FAIL: $*" >&2; exit 1; }

wait_ready() {
  for _ in $(seq 1 50); do
    curl -fsS "$1/readyz" >/dev/null 2>&1 && return 0
    sleep 0.2
  done
  echo "server at $1 did not become ready" >&2
  return 1
}

command -v docker >/dev/null || fail "docker is required"
docker info >/dev/null 2>&1 || fail "the docker daemon is not reachable"
if curl -s -o /dev/null --max-time 2 "${BASE}/readyz"; then
  fail "something is already listening on ${HOST}; stop it and rerun"
fi
if curl -s -o /dev/null --max-time 2 "http://127.0.0.1:8000/health"; then
  fail "something is already listening on 127.0.0.1:8000, the port the page publishes vLLM on"
fi
docker volume inspect "${VOLUME}" >/dev/null 2>&1 && fail "the docker volume ${VOLUME} exists: the page's blocks use it, so remove it first or the gate would delete your data"
docker container inspect vllm >/dev/null 2>&1 && fail "a container named vllm exists: the page's blocks use that name, so remove it first"

WORK="$(mktemp -d)"
PIDS=()
CONFIG="${ROOT}/deploy/compose/.vllm-gate.yaml"
cleanup() {
  set +e
  for p in "${PIDS[@]:-}"; do [ -n "${p}" ] && kill "${p}" 2>/dev/null; done
  docker rm -f vllm "${RELAY_IN}" "${RELAY_OUT}" >/dev/null 2>&1
  docker network rm "${NET}" >/dev/null 2>&1
  docker volume rm "${VOLUME}" >/dev/null 2>&1
  rm -f "${CONFIG}"
  # vLLM runs as root and wrote into the bind-mounted seeded cache, so those files
  # are not ours to delete: remove them from a container, then the rest from here.
  docker run --rm -v "${WORK}:/w" --entrypoint rm "${VLLM_IMAGE}" -rf /w/docrun >/dev/null 2>&1
  rm -rf "${WORK}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
# A run that failed halfway leaves these behind: clear them before starting.
docker rm -f "${RELAY_IN}" "${RELAY_OUT}" >/dev/null 2>&1 || true
docker network rm "${NET}" >/dev/null 2>&1 || true

echo "== python clients"
if [ -n "${HF_VENV:-}" ]; then
  PY="${HF_VENV}/bin/python"
  [ -x "${PY}" ] || fail "HF_VENV=${HF_VENV} has no bin/python"
else
  python3 -m venv "${WORK}/venv"
  "${WORK}/venv/bin/pip" install --quiet huggingface_hub pyyaml
  PY="${WORK}/venv/bin/python"
fi
VENV_BIN="$(dirname "${PY}")"
"${PY}" -c 'import huggingface_hub, yaml; print("huggingface_hub", huggingface_hub.__version__)'
[ -x "${VENV_BIN}/hf" ] || fail "${VENV_BIN} has no hf command: huggingface_hub 1.x or later is needed"

echo "== vLLM image ${VLLM_IMAGE}"
docker image inspect "${VLLM_IMAGE}" >/dev/null 2>&1 || docker pull --quiet "${VLLM_IMAGE}" >/dev/null
echo "  present"

echo "== an isolated network, and the two relays that are its only doors"
docker network create --internal "${NET}" >/dev/null
# A TCP forwarder in the vLLM image's own Python, so no other image is pulled. It
# prints one line per connection, which is how the gate counts requests.
cat > "${WORK}/relay.py" <<'PY'
import socket, sys, threading

listen_port, target_host, target_port = int(sys.argv[1]), sys.argv[2], int(sys.argv[3])

def pipe(src, dst):
    try:
        while True:
            data = src.recv(65536)
            if not data:
                break
            dst.sendall(data)
    except OSError:
        pass
    finally:
        for s in (src, dst):
            try:
                s.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass

def handle(client):
    try:
        upstream = socket.create_connection((target_host, target_port), timeout=10)
    except OSError as e:
        print("refused", e, flush=True)
        client.close()
        return
    upstream.settimeout(None)
    threading.Thread(target=pipe, args=(client, upstream), daemon=True).start()
    pipe(upstream, client)

server = socket.socket()
server.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
server.bind(("0.0.0.0", listen_port))
server.listen(128)
while True:
    client, _ = server.accept()
    print("conn", flush=True)
    threading.Thread(target=handle, args=(client,), daemon=True).start()
PY
# Create, connect, then start: the relay must see the isolated network's DNS from
# its first instruction, and sit on the default bridge too, which is its way out.
# The inbound relay answers to host.docker.internal on the isolated network, so a
# container there reaches Sindri under the name the page uses.
docker create --name "${RELAY_IN}" --add-host gate-target:host-gateway \
  -v "${WORK}/relay.py:/relay.py:ro" --entrypoint python3 "${VLLM_IMAGE}" \
  -u /relay.py 8080 gate-target 8080 >/dev/null
docker network connect --alias host.docker.internal "${NET}" "${RELAY_IN}"
docker start "${RELAY_IN}" >/dev/null
# The outbound relay publishes vLLM's port on the host and forwards it to the
# container named vllm on the isolated network.
docker create --name "${RELAY_OUT}" -p 127.0.0.1:8000:8000 \
  -v "${WORK}/relay.py:/relay.py:ro" --entrypoint python3 "${VLLM_IMAGE}" \
  -u /relay.py 8000 vllm 8000 >/dev/null
docker network connect "${NET}" "${RELAY_OUT}"
docker start "${RELAY_OUT}" >/dev/null

echo "== the network is shut: a container on it reaches Sindri's relay and nothing else"
docker run --rm -i --network "${NET}" --entrypoint python3 "${VLLM_IMAGE}" - <<'PY' || fail "the isolated network is not isolated"
import socket, urllib.error, urllib.request
for url in ["https://huggingface.co", "https://stats.vllm.ai", "http://1.1.1.1"]:
    try:
        urllib.request.urlopen(url, timeout=6)
    except urllib.error.HTTPError as e:
        # An HTTP answer, even an error, means a server was reached.
        raise SystemExit("reached " + url + " from the isolated network: HTTP " + str(e.code))
    except Exception as e:
        print("  unreachable:", url, type(e).__name__)
    else:
        raise SystemExit("reached " + url + " from the isolated network")
print("  host.docker.internal resolves to", socket.gethostbyname("host.docker.internal"))
PY

echo "== serve deploy/compose/sindri.yaml on a fresh database and data directory"
DBNAME="sindri_m15_vllm"
docker exec -e PGOPTIONS='--client-min-messages=warning' "${PG_CONTAINER}" psql -q -v ON_ERROR_STOP=1 -U sindri -d sindri \
  -c "DROP DATABASE IF EXISTS ${DBNAME}" -c "CREATE DATABASE ${DBNAME}" >/dev/null
export SINDRI_DATA_DIR="${WORK}/data"
mkdir -p "${SINDRI_DATA_DIR}"
sed "s#/sindri?sslmode=disable#/${DBNAME}?sslmode=disable#" deploy/compose/sindri.yaml > "${CONFIG}"
grep -q "/${DBNAME}?" "${CONFIG}" || fail "could not point the config at ${DBNAME}"

# The refusing proxy that stands in for "huggingface.co is unreachable" once
# Sindri is restarted behind it. It never forwards, and logs each attempt.
CUT_LOG="${WORK}/cut-proxy.log"
: > "${CUT_LOG}"
cat > "${WORK}/cut_proxy.py" <<'PY'
import socketserver, sys

log = open(sys.argv[2], "a", buffering=1)

class Refuse(socketserver.StreamRequestHandler):
    def handle(self):
        line = self.rfile.readline().decode("latin-1").strip()
        log.write(line + "\n")
        self.wfile.write(b"HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")

class Server(socketserver.ThreadingTCPServer):
    allow_reuse_address = True
    daemon_threads = True

Server(("127.0.0.1", int(sys.argv[1])), Refuse).serve_forever()
PY
CUT_PORT="$("${PY}" -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')"

SERVER_PID=""
start_sindri() { # start_sindri [env assignments...]
  env "$@" "${BIN}" serve --config "${CONFIG}" >> "${WORK}/sindri.log" 2>&1 &
  SERVER_PID=$!
  PIDS+=("${SERVER_PID}")
  wait_ready "${BASE}" || { cat "${WORK}/sindri.log" >&2; exit 1; }
}
stop_sindri() {
  kill "${SERVER_PID}" 2>/dev/null || true
  wait "${SERVER_PID}" 2>/dev/null || true
  SERVER_PID=""
}
start_sindri NO_PROXY_UNUSED=1

AUTH=(-H "Authorization: Bearer ${SINDRI_TOKEN}")
VIRTUAL="${BASE}/huggingface/models"
status() { curl -s -o /dev/null -w '%{http_code}' "${AUTH[@]}" "$1"; }
# Requests Sindri has logged for the Hugging Face routes, and connections its
# relay has carried: the two counters (c) must leave alone.
sindri_hf_requests() { grep -c '"msg":"request".*"path":"/huggingface/' "${WORK}/sindri.log" || true; }
relay_conns() { docker logs "${RELAY_IN}" 2>&1 | grep -c '^conn' || true; }
cut_attempts() { wc -l < "${CUT_LOG}" | tr -d ' '; }

# The docker shim: `docker run` joins the isolated network and publishes nothing.
mkdir -p "${WORK}/shim"
REAL_DOCKER="$(command -v docker)"
cat > "${WORK}/shim/docker" <<SHIM
#!/usr/bin/env bash
if [ "\${1:-}" = run ]; then
  shift
  args=()
  while [ \$# -gt 0 ]; do
    case "\$1" in
      -p | --publish | --add-host) shift ;;
      -p=* | --publish=* | --add-host=*) ;;
      *) args+=("\$1") ;;
    esac
    shift
  done
  exec "${REAL_DOCKER}" run --network "${NET}" "\${args[@]}"
fi
exec "${REAL_DOCKER}" "\$@"
SHIM
chmod +x "${WORK}/shim/docker"

# Run one block of the page, unchanged, in a clean environment: the token and
# the venv's tools, and nothing of this script's own HF_ settings.
doc_block() {
  awk -v begin="<!-- vllm:$1 -->" -v end="<!-- /vllm:$1 -->" \
    '$0==begin{f=1;next}$0==end{f=0}f' "${DOC}" | sed '1d;$d'
}
DOCRUN="${WORK}/docrun"
mkdir -p "${DOCRUN}"
for name in serve offline download upload preseed check k8s-deployment k8s-networkpolicy; do
  doc_block "${name}" > "${DOCRUN}/${name}.txt"
  [ -s "${DOCRUN}/${name}.txt" ] || fail "docs/clients/vllm.md has no ${name} block"
done
run_block() { # run_block name [env assignments...]; output to ${DOCRUN}/name.out
  local name="$1"
  shift
  local runner=bash
  [ "${name}" = preseed ] && runner="${PY}"
  # perl's alarm is the portable timeout: macOS has no timeout(1), and the alarm
  # survives exec. A block that outlives BLOCK_TIMEOUT is killed and fails.
  ( cd "${DOCRUN}" &&
    perl -e 'alarm shift; exec @ARGV' "${BLOCK_TIMEOUT:-900}" \
    env -i HOME="${WORK}/home" PATH="${WORK}/shim:${VENV_BIN}:/usr/bin:/bin:/usr/local/bin:/opt/homebrew/bin" \
      SINDRI_TOKEN="${SINDRI_TOKEN}" VLLM_IMAGE="${VLLM_IMAGE}" "$@" \
      ${runner} "${DOCRUN}/${name}.txt" > "${DOCRUN}/${name}.out" 2>&1 ) || {
    cat "${DOCRUN}/${name}.out" >&2
    docker logs --tail 60 vllm >&2 2>&1 || true
    fail "the ${name} block of the page failed or ran past ${BLOCK_TIMEOUT:-900} s"
  }
}
mkdir -p "${WORK}/home"
expect_completion() { # expect_completion name: the block's last output is a completion about Paris
  grep -q '"choices"' "${DOCRUN}/$1.out" && grep -q 'Paris' "${DOCRUN}/$1.out" ||
    { cat "${DOCRUN}/$1.out" >&2; fail "$1: no completion naming Paris"; }
  echo "  completion: $(grep -o '"text":"[^"]*"' "${DOCRUN}/$1.out" | head -1)"
}

echo "== (a) warm the proxy: vLLM serves HuggingFaceTB/SmolLM2-135M-Instruct through the virtual repository"
run_block serve
expect_completion serve
docker stop vllm >/dev/null

echo "== (c) a warm cache with HF_HUB_OFFLINE=1 makes no request to Sindri"
REQ_BEFORE="$(sindri_hf_requests)"
CONN_BEFORE="$(relay_conns)"
run_block offline
expect_completion offline
REQ_AFTER="$(sindri_hf_requests)"
CONN_AFTER="$(relay_conns)"
[ "${CONN_AFTER}" = "${CONN_BEFORE}" ] || fail "an offline vLLM opened $(( CONN_AFTER - CONN_BEFORE )) connection(s) to Sindri"
[ "${REQ_AFTER}" = "${REQ_BEFORE}" ] || fail "Sindri logged $(( REQ_AFTER - REQ_BEFORE )) Hugging Face request(s) from an offline vLLM"
echo "  relay connections ${CONN_BEFORE} -> ${CONN_AFTER}; Sindri's Hugging Face requests ${REQ_BEFORE} -> ${REQ_AFTER}"
# The control: the same two counters do move when vLLM is not offline.
[ "${CONN_BEFORE}" -gt 0 ] && [ "${REQ_BEFORE}" -gt 20 ] || fail "the counters did not move during the warming run, so a zero proves nothing (${CONN_BEFORE}, ${REQ_BEFORE})"
docker rm -f vllm >/dev/null

# The opt-in sharded model (see the header). Sindri's peak RSS is sampled while
# it moves the model; SERVER_PID is the binary itself, since env execs it.
SHARDED="${VLLM_GATE_SHARDED_MODEL:-}"
SHARDED_NAME="acme/$(basename "${SHARDED:-none}" | tr '[:upper:]' '[:lower:]')"
RSS_PID=""
rss_start() {
  : > "${WORK}/rss.txt"
  ( while kill -0 "${SERVER_PID}" 2>/dev/null; do ps -o rss= -p "${SERVER_PID}" >> "${WORK}/rss.txt"; sleep 0.5; done ) &
  RSS_PID=$!
  PIDS+=("${RSS_PID}")
}
rss_peak() { # Sindri's peak RSS since rss_start, in MiB
  kill "${RSS_PID}" 2>/dev/null || true
  echo "$(( $(sort -n "${WORK}/rss.txt" | tail -1) / 1024 )) MiB"
}
expect_sharded() { # expect_sharded DIR: an index and model-*-of-* shards
  [ -s "$1/model.safetensors.index.json" ] && compgen -G "$1/model-*-of-*.safetensors" >/dev/null ||
    fail "${SHARDED} is not sharded as the Hub ships it: no index and model-*-of-* shards in $1"
  echo "  $(compgen -G "$1/model-*-of-*.safetensors" | wc -l | tr -d ' ') shards and an index, $(du -sh "$1" | cut -f1)"
}
if [ -n "${SHARDED}" ]; then
  # The whole repository, not --include patterns: vLLM also fetches README.md,
  # .gitattributes and the like, and a file the cache lacks sends Sindri to the
  # Hub once the upstream is cut.
  echo "== (s) warm the proxy with ${SHARDED}: hf download of the whole repository through the virtual one"
  rss_start
  start="$(date +%s)"
  HF_HOME="${WORK}/warm-hf-home" HF_ENDPOINT="${VIRTUAL}" HF_TOKEN="${SINDRI_TOKEN}" \
    "${VENV_BIN}/hf" download "${SHARDED}" --local-dir "${WORK}/warm-dir" --quiet >/dev/null
  expect_sharded "${WORK}/warm-dir"
  echo "  warmed in $(( $(date +%s) - start )) s; Sindri peak RSS $(rss_peak)"
  rm -rf "${WORK}/warm-dir" "${WORK}/warm-hf-home"
fi

echo "== cut the proxy's upstream: restart Sindri behind a proxy that refuses and logs everything"
stop_sindri
"${PY}" "${WORK}/cut_proxy.py" "${CUT_PORT}" "${CUT_LOG}" &
PIDS+=("$!")
sleep 1
start_sindri HTTPS_PROXY="http://127.0.0.1:${CUT_PORT}" HTTP_PROXY="http://127.0.0.1:${CUT_PORT}" NO_PROXY=localhost,127.0.0.1,::1
# An uncached model proves the cut works and that the refusing proxy sees the attempt.
code="$(status "${VIRTUAL}/api/models/hf-internal-testing/tiny-random-bert/revision/main")"
[ "${code}" != 200 ] || fail "an uncached model was served with the upstream cut"
[ "$(cut_attempts)" -ge 1 ] || fail "Sindri's attempt at the Hub did not reach the refusing proxy, so the cut is not observed"
grep -q 'huggingface.co' "${CUT_LOG}" || fail "the refused attempts do not name huggingface.co: $(cat "${CUT_LOG}")"
echo "  an uncached model answers ${code}; the refusing proxy logged: $(head -1 "${CUT_LOG}")"
CUT_BEFORE="$(cut_attempts)"

echo "== (a) with the upstream cut, a vLLM with an empty cache serves the warmed model"
docker volume rm "${VOLUME}" >/dev/null
run_block serve
expect_completion serve
[ "$(cut_attempts)" = "${CUT_BEFORE}" ] || fail "Sindri tried the Hub $(( $(cut_attempts) - CUT_BEFORE )) time(s) while serving the warmed model: $(tail -n +$((CUT_BEFORE + 1)) "${CUT_LOG}")"
echo "  Sindri made no attempt at the Hub (${CUT_BEFORE} attempts before, $(cut_attempts) after)"
docker rm -f vllm >/dev/null
docker volume rm "${VOLUME}" >/dev/null

echo "== (b) carry and upload: hf download on the connected side, hf upload into the hosted repository, vLLM serves it"
# The connected side reaches huggingface.co directly, with no Sindri variable.
run_block download HF_HOME="${WORK}/connected-hf-home"
[ -s "${DOCRUN}/model-dir/model.safetensors" ] || fail "the download block left no model.safetensors"
run_block upload
run_block serve MODEL=acme/smollm2
expect_completion serve
[ "$(cut_attempts)" = "${CUT_BEFORE}" ] || fail "Sindri tried the Hub during (b): $(tail -n +$((CUT_BEFORE + 1)) "${CUT_LOG}")"
# The model came from the hosted repository, whose organisation the proxy does not answer for.
[ "$(status "${VIRTUAL}/api/models/acme/smollm2/revision/main")" = 200 ] || fail "acme/smollm2 is not served through the virtual repository"
echo "  acme/smollm2 served from the hosted repository; the Hub was not tried (${CUT_BEFORE} attempts still)"
docker rm -f vllm >/dev/null

if [ -n "${SHARDED}" ]; then
  echo "== (s) with the upstream cut, a vLLM with an empty cache serves ${SHARDED} from the proxy's cache"
  docker volume rm "${VOLUME}" >/dev/null 2>&1 || true
  rss_start
  start="$(date +%s)"
  run_block serve MODEL="${SHARDED}" DTYPE=bfloat16
  expect_completion serve
  echo "  empty cache to completion in $(( $(date +%s) - start )) s; Sindri peak RSS $(rss_peak)"
  [ "$(cut_attempts)" = "${CUT_BEFORE}" ] || fail "Sindri tried the Hub while serving ${SHARDED}: $(tail -n +$((CUT_BEFORE + 1)) "${CUT_LOG}")"
  docker rm -f vllm >/dev/null
  docker volume rm "${VOLUME}" >/dev/null

  echo "== (s) carry ${SHARDED} across, upload it as ${SHARDED_NAME}, and serve it from the hosted repository"
  rm -rf "${DOCRUN}/model-dir"
  # Several GB straight from the Hub, unauthenticated and so rate-limited: give it
  # an hour, not the BLOCK_TIMEOUT that catches a stuck vLLM.
  BLOCK_TIMEOUT="${SHARDED_DOWNLOAD_TIMEOUT:-3600}" \
    run_block download MODEL="${SHARDED}" HF_HOME="${WORK}/connected-hf-home-sharded"
  expect_sharded "${DOCRUN}/model-dir"
  rss_start
  start="$(date +%s)"
  run_block upload NAME="${SHARDED_NAME}"
  echo "  uploaded in $(( $(date +%s) - start )) s; Sindri peak RSS $(rss_peak)"
  rss_start
  start="$(date +%s)"
  run_block serve MODEL="${SHARDED_NAME}" DTYPE=bfloat16
  expect_completion serve
  echo "  empty cache to completion in $(( $(date +%s) - start )) s; Sindri peak RSS $(rss_peak)"
  [ "$(cut_attempts)" = "${CUT_BEFORE}" ] || fail "Sindri tried the Hub while serving ${SHARDED_NAME}"
  docker rm -f vllm >/dev/null
  docker volume rm "${VOLUME}" >/dev/null
  rm -rf "${DOCRUN}/model-dir" "${WORK}/connected-hf-home-sharded"
fi

echo "== the page's other blocks: the pre-seeding script, the check, and the Kubernetes YAML"
run_block preseed
grep -q '^pin vLLM to --revision [0-9a-f]\{40\}$' "${DOCRUN}/preseed.out" || { cat "${DOCRUN}/preseed.out" >&2; fail "preseed did not print a commit to pin"; }
[ -s "$(ls -d "${DOCRUN}"/seeded-cache/hub/models--HuggingFaceTB--SmolLM2-135M-Instruct/snapshots/*/config.json | head -1)" ] || fail "preseed left no cached config.json"
# The seeded cache alone serves vLLM, offline, which is what the init container's volume does.
SEEDED="${DOCRUN}/seeded-cache"
SEED_COMMIT="$(sed -n 's/^pin vLLM to --revision //p' "${DOCRUN}/preseed.out")"
docker rm -f vllm >/dev/null 2>&1 || true
docker run -d --name vllm --network "${NET}" --security-opt seccomp=unconfined --cap-add SYS_NICE --shm-size=2g \
  -v "${SEEDED}:/root/.cache/huggingface" -e HF_HUB_OFFLINE=1 -e VLLM_NO_USAGE_STATS=1 -e VLLM_CPU_KVCACHE_SPACE=1 \
  "${VLLM_IMAGE}" HuggingFaceTB/SmolLM2-135M-Instruct --revision "${SEED_COMMIT}" --dtype float32 --max-model-len 512 --enforce-eager >/dev/null
until curl -sf http://localhost:8000/health >/dev/null; do
  docker container inspect vllm >/dev/null 2>&1 && [ "$(docker inspect -f '{{.State.Running}}' vllm)" = true ] ||
    { docker logs --tail 40 vllm >&2; fail "vLLM did not start from the pre-seeded cache"; }
  sleep 5
done
curl -sf http://localhost:8000/v1/completions -H 'Content-Type: application/json' \
  -d '{"model": "HuggingFaceTB/SmolLM2-135M-Instruct", "prompt": "The capital of France is", "max_tokens": 8, "temperature": 0}' > "${DOCRUN}/seeded.out"
grep -q Paris "${DOCRUN}/seeded.out" || fail "no completion naming Paris from the pre-seeded cache"
echo "  vLLM served from the pre-seeded cache alone, offline"
docker rm -f vllm >/dev/null
run_block check
grep -q '"sha":"[0-9a-f]\{40\}"' "${DOCRUN}/check.out" || { cat "${DOCRUN}/check.out" >&2; fail "check did not print a revision with a sha"; }
echo "  preseed: $(tail -1 "${DOCRUN}/preseed.out"); check: ok"
"${PY}" - "${DOCRUN}/k8s-deployment.txt" "${DOCRUN}/k8s-networkpolicy.txt" <<'PY'
import sys, yaml

deployment = list(yaml.safe_load_all(open(sys.argv[1])))
kinds = [d["kind"] for d in deployment]
assert kinds == ["ConfigMap", "Secret", "PersistentVolumeClaim", "Deployment"], kinds
assert deployment[3]["spec"]["strategy"] == {"type": "Recreate"}, "a ReadWriteOnce volume needs the Recreate strategy"
pod = deployment[3]["spec"]["template"]["spec"]
init, main = pod["initContainers"][0], pod["containers"][0]
assert any("secretKeyRef" in e.get("valueFrom", {}) for e in init["env"]), "the init container reads the token from a Secret"
assert {"name": "HF_HUB_OFFLINE", "value": "1"} in main["env"], "the serving container runs offline"
mounts = {m["mountPath"] for m in main["volumeMounts"]}
assert {"/root/.cache/huggingface", "/dev/shm"} <= mounts, mounts
assert {"/root/.cache/huggingface"} <= {m["mountPath"] for m in init["volumeMounts"]}, "the init container seeds the cache"
dshm = next(v for v in pod["volumes"] if v["name"] == "dshm")
assert dshm["emptyDir"]["medium"] == "Memory", dshm
assert deployment[0]["data"]["HF_ENDPOINT"].endswith("/huggingface/models"), deployment[0]["data"]
revisions = {c["args"][2] if c is main else c["command"][4] for c in (main, init)}
assert len(revisions) == 1 and len(revisions.pop()) == 40, "both containers pin the same 40-character revision"

policy = list(yaml.safe_load_all(open(sys.argv[2])))
assert [p["kind"] for p in policy] == ["NetworkPolicy"], policy
spec = policy[0]["spec"]
assert spec["policyTypes"] == ["Egress"] and len(spec["egress"]) == 2, spec
ports = sorted(p["port"] for rule in spec["egress"] for p in rule["ports"])
assert ports == [53, 53, 8080], ports
print("  Kubernetes YAML parses and has the parts the page names")
PY
echo "PASS: vllm gate"

#!/usr/bin/env bash
# Client gate: podman, crane, uv and Poetry against Sindri. It runs the blocks
# in docs/clients/oci.md and docs/clients/pip.md as the pages show them, so a
# client the UI and the docs name (SIN-138) is one a gate has used.
#
#   make up && make build && ./scripts/clients-gate.sh
#
# Serves a fresh database and data directory with a random token. podman and
# crane run in containers, so neither needs installing; uv and poetry must be
# on PATH. Every client also runs once with a wrong token, which must fail:
# the control that shows a pass came from Sindri and not from a cache.
#
# On Docker Desktop the containers reach the host as host.docker.internal.
# On Linux set LISTEN=0.0.0.0:8080 so the bridge network can reach the server.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "${ROOT}"
PG_CONTAINER="${PG_CONTAINER:-sindri-dev-postgres-1}"
PG_PORT="${SINDRI_PG_PORT:-55432}"
DB="sindri_clients"
LISTEN="${LISTEN:-127.0.0.1:8080}"
BASE="http://127.0.0.1:8080"
REGISTRY_HOST="${REGISTRY_HOST:-host.docker.internal:8080}"
PODMAN_IMAGE="${PODMAN_IMAGE:-quay.io/podman/stable:v5.7@sha256:577f17b483cc572d0998fd743e8c7690524c34d877d5a54d6fcc1a453cf9de45}"
CRANE_IMAGE="${CRANE_IMAGE:-gcr.io/go-containerregistry/crane:debug@sha256:e78770b31258a3846f878036d9c1f63fbe4c871f9f56990bf77fd95c013e3c1b}"
OCI_PAGE="docs/clients/oci.md"
PIP_PAGE="docs/clients/pip.md"

fail() { echo "FAIL: $*" >&2; exit 1; }
step() { echo; echo "== $*"; }

# block PAGE NAME prints the fenced code between <!-- NAME --> and <!-- /NAME -->.
block() {
  local out
  out="$(awk -v begin="<!-- $2 -->" -v end="<!-- /$2 -->" \
    '$0==begin{f=1;next} $0==end{f=0} f' "$1" | sed '1d;$d')"
  [[ -n "${out}" ]] || fail "$1 has no block $2"
  printf '%s\n' "${out}"
}

# must_fail DESCRIPTION COMMAND... runs a negative control. It must fail, and
# fail because Sindri refused the credential, not for some other reason.
# Poetry words a 401 as "Authorization error accessing <url>", podman as
# "invalid username/password".
must_fail() {
  local what="$1"; shift
  if "$@" >"${WORK}/control.log" 2>&1; then
    cat "${WORK}/control.log" >&2
    fail "control passed but should have failed: ${what}"
  fi
  if ! grep -q -i -E '401|unauthori[sz]ed|authori[sz]ation error|invalid username/password' "${WORK}/control.log"; then
    cat "${WORK}/control.log" >&2
    fail "control failed, but not because the credential was refused: ${what}"
  fi
  echo "  control ok: ${what} is refused"
}

for tool in uv poetry docker curl python3; do
  command -v "${tool}" >/dev/null || fail "${tool} is not on PATH"
done
if curl -s -o /dev/null --max-time 2 "${BASE}/readyz"; then
  fail "something is already listening on 127.0.0.1:8080; stop it and rerun"
fi

WORK="$(mktemp -d)"
PID=""
cleanup() {
  [[ -n "${PID}" ]] && kill "${PID}" 2>/dev/null || true
  rm -rf "${WORK}"
}
trap cleanup EXIT

step "serving a fresh Sindri on ${LISTEN}"
docker exec -e PGOPTIONS='--client-min-messages=warning' "${PG_CONTAINER}" psql -q -v ON_ERROR_STOP=1 -U sindri -d sindri \
  -c "DROP DATABASE IF EXISTS ${DB}" -c "CREATE DATABASE ${DB}" >/dev/null
SINDRI_TOKEN="$(openssl rand -hex 32)"
export SINDRI_TOKEN
WRONG_TOKEN="$(openssl rand -hex 32)"
cat > "${WORK}/sindri.yaml" <<YAML
listen: ${LISTEN}
storage: ${WORK}/data
database: postgres://sindri:sindri@127.0.0.1:${PG_PORT}/${DB}?sslmode=disable
auth:
  static_token: \${SINDRI_TOKEN}
repos:
  internal: { protocol: pypi }
YAML
./bin/sindri serve --config "${WORK}/sindri.yaml" > "${WORK}/sindri.log" 2>&1 &
PID="$!"
for _ in $(seq 1 50); do
  curl -fsS "${BASE}/readyz" >/dev/null 2>&1 && break
  sleep 0.2
done
curl -fsS "${BASE}/readyz" >/dev/null 2>&1 || { cat "${WORK}/sindri.log" >&2; fail "the server did not become ready"; }

# ---------------------------------------------------------------- PyPI
step "publishing demo-package with twine"
VERSION="1.0.0.post$(date -u +%Y%m%d%H%M%S)"
python3 -m venv "${WORK}/twine"
"${WORK}/twine/bin/pip" install -q --disable-pip-version-check twine build
PATH="${WORK}/twine/bin:${PATH}" CREATE_REPO=0 REPO=internal SINDRI_GATE_VERSION="${VERSION}" \
  ./scripts/pypi-twine-gate.sh > "${WORK}/twine.log" 2>&1 || { cat "${WORK}/twine.log" >&2; fail "publishing with twine"; }
echo "  published demo-package ${VERSION}"
SPEC="demo-package==${VERSION}"

# check_import PYTHON checks the installed version of demo_package.
check_import() {
  local got
  got="$("$@" -c 'import demo_package; print(demo_package.__version__)')"
  [[ "${got}" == "${VERSION}" ]] || fail "installed demo_package ${got}, expected ${VERSION}"
  echo "  imported demo_package ${got}"
}

step "uv $(uv --version | awk '{print $2}'): uv pip install"
block "${PIP_PAGE}" pip:uv-install | sed "s/your-package/${SPEC}/" > "${WORK}/uv-install.sh"
(
  cd "${WORK}" && mkdir uv-install && cd uv-install
  export UV_CACHE_DIR="${WORK}/uv-cache-install" UV_NO_CONFIG=1 UV_PYTHON_DOWNLOADS=never
  uv venv -q .venv
  export VIRTUAL_ENV="${PWD}/.venv"
  bash -eu "${WORK}/uv-install.sh"
  check_import .venv/bin/python
)
(
  cd "${WORK}" && mkdir uv-install-control && cd uv-install-control
  export UV_CACHE_DIR="${WORK}/uv-cache-install-control" UV_NO_CONFIG=1 UV_PYTHON_DOWNLOADS=never
  uv venv -q .venv
  export VIRTUAL_ENV="${PWD}/.venv"
  must_fail "uv pip install with a wrong token" env SINDRI_TOKEN="${WRONG_TOKEN}" bash -eu "${WORK}/uv-install.sh"
)

step "uv: a project with Sindri as its default index"
block "${PIP_PAGE}" pip:uv-project | sed "s/your-package/${SPEC}/" > "${WORK}/uv-project.sh"
uv_project() {
  cd "${WORK}" && mkdir "$1" && cd "$1"
  export UV_CACHE_DIR="${WORK}/uv-cache-$1" UV_PYTHON_DOWNLOADS=never
  uv init -q --bare --no-workspace --name gate-project
}
(
  uv_project uv-project
  bash -eu "${WORK}/uv-project.sh"
  grep -q 'demo-package' uv.lock || fail "uv.lock does not list demo-package"
  if grep -q "${SINDRI_TOKEN}" uv.lock pyproject.toml; then fail "uv wrote the token into the project"; fi
  grep -q '/pypi/internal/simple' uv.lock || fail "uv.lock does not name Sindri's index"
  check_import uv run -q python
)
(
  uv_project uv-project-control
  must_fail "uv add with a wrong token" env SINDRI_TOKEN="${WRONG_TOKEN}" bash -eu "${WORK}/uv-project.sh"
)

step "$(poetry --version): Sindri as the primary source"
block "${PIP_PAGE}" pip:poetry | sed "s/your-package/${SPEC}/" > "${WORK}/poetry.sh"
poetry_project() {
  cd "${WORK}" && mkdir "$1" && cd "$1"
  # A config and cache of its own, no keyring, the environment in the project.
  export POETRY_CONFIG_DIR="${WORK}/poetry-config-$1" POETRY_CACHE_DIR="${WORK}/poetry-cache-$1" \
    POETRY_KEYRING_ENABLED=false POETRY_VIRTUALENVS_IN_PROJECT=true POETRY_NO_INTERACTION=1
  poetry init -q --name gate-project --python '>=3.9'
  printf '\n[tool.poetry]\npackage-mode = false\n' >> pyproject.toml
}
(
  poetry_project poetry
  bash -eu "${WORK}/poetry.sh"
  python3 - <<'PY' || fail "poetry.lock does not resolve demo-package from the sindri source"
import tomllib
lock = tomllib.load(open("poetry.lock", "rb"))
pkg = next(p for p in lock["package"] if p["name"] == "demo-package")
assert pkg["source"]["reference"] == "sindri", pkg.get("source")
PY
  echo "  poetry.lock: demo-package from source sindri"
  check_import .venv/bin/python
)
(
  poetry_project poetry-control
  must_fail "poetry add with a wrong token" env SINDRI_TOKEN="${WRONG_TOKEN}" bash -eu "${WORK}/poetry.sh"
)

# ----------------------------------------------------------------- OCI
# The blocks name 127.0.0.1:8080, which inside a container is the container.
oci_block() { block "${OCI_PAGE}" "$1" | sed "s/127\.0\.0\.1:8080/${REGISTRY_HOST}/g"; }
DOCKER_RUN=(docker run --rm -i --add-host host.docker.internal:host-gateway -e SINDRI_TOKEN)

docker pull -q "${PODMAN_IMAGE}" >/dev/null
docker pull -q "${CRANE_IMAGE}" >/dev/null

step "podman (${PODMAN_IMAGE%@*})"
{
  echo 'set -eu'
  echo 'podman pull -q docker.io/library/alpine:3.20 >/dev/null'
  oci_block oci:podman
  # Pull again with nothing local, so the pull cannot be satisfied from storage.
  echo "podman rmi -a -f >/dev/null"
  echo "podman pull -q --tls-verify=false ${REGISTRY_HOST}/demo/app:1.0 >/dev/null"
  echo "podman image inspect --format '{{.Digest}}' ${REGISTRY_HOST}/demo/app:1.0"
} > "${WORK}/podman.sh"
podman_digest="$("${DOCKER_RUN[@]}" --privileged "${PODMAN_IMAGE}" bash < "${WORK}/podman.sh" | tail -1)"
registry_digest="$(curl -fsS -o /dev/null -D - -u "token:${SINDRI_TOKEN}" \
  -H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json' \
  "${BASE}/v2/demo/app/manifests/1.0" | tr -d '\r' | awk -F': ' 'tolower($1)=="docker-content-digest"{print $2}')"
[[ -n "${registry_digest}" ]] || fail "Sindri has no manifest for demo/app:1.0"
[[ "${podman_digest}" == "${registry_digest}" ]] || fail "podman pulled ${podman_digest}, Sindri serves ${registry_digest}"
echo "  pushed and pulled demo/app:1.0, ${registry_digest}"
must_fail "podman login with a wrong token" \
  env SINDRI_TOKEN="${WRONG_TOKEN}" "${DOCKER_RUN[@]}" --privileged "${PODMAN_IMAGE}" \
  sh -c "echo \"\$SINDRI_TOKEN\" | podman login ${REGISTRY_HOST} -u token --password-stdin --tls-verify=false"

step "crane (${CRANE_IMAGE%@*})"
{
  echo 'set -eu'
  echo 'cd /tmp'
  oci_block oci:crane
  echo 'test -s image.tar'
  echo "crane digest --insecure ${REGISTRY_HOST}/demo/app:1.1"
} > "${WORK}/crane.sh"
crane_digest="$("${DOCKER_RUN[@]}" --entrypoint sh "${CRANE_IMAGE}" < "${WORK}/crane.sh" 2>"${WORK}/crane.log" | tail -1)" \
  || { cat "${WORK}/crane.log" >&2; fail "crane"; }
[[ "${crane_digest}" == sha256:* ]] || fail "crane reported no digest: ${crane_digest}"
echo "  copied and pulled demo/app:1.1, ${crane_digest}"
# crane auth login stores the credential without checking it, so the control is the pull.
must_fail "crane pull with a wrong token" \
  env SINDRI_TOKEN="${WRONG_TOKEN}" "${DOCKER_RUN[@]}" --entrypoint sh "${CRANE_IMAGE}" -c \
  "echo \"\$SINDRI_TOKEN\" | crane auth login ${REGISTRY_HOST} -u token --password-stdin && crane pull --insecure ${REGISTRY_HOST}/demo/app:1.1 /tmp/x.tar"

echo
echo "clients gate passed: uv, poetry, podman and crane against ${BASE}"

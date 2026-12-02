#!/usr/bin/env bash
# The signature gate's gate (SIN-42, ADR 36): real cosign signs an image in a
# local Sindri, and a promotion gated on `signature: {keys: [...]}` passes for
# the signed image and is refused for an unsigned one.
#
#   make up && make build && ./scripts/signature-gate.sh
#
# It runs the blocks of docs/signatures.md as written. Serves a fresh database
# and data directory on 127.0.0.1:8080. oras and cosign run from pinned images,
# in the network namespace of a small forwarder, so that localhost:8080 inside
# them is the server on the host (cosign accepts plain HTTP only for
# localhost). A cosign 3 on PATH is used instead of the image. Containers are removed with their anonymous volumes.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "${ROOT}"
PAGE="${ROOT}/docs/signatures.md"
PG_CONTAINER="${PG_CONTAINER:-sindri-dev-postgres-1}"
PG_PORT="${SINDRI_PG_PORT:-55432}"
DB="sindri_signature_gate"
BASE="http://127.0.0.1:8080"
FWD="sindri-signature-gate"
ORAS_IMAGE="ghcr.io/oras-project/oras:v1.3.0"
COSIGN_IMAGE="ghcr.io/sigstore/cosign/cosign:v3.1.6"
SOCAT_IMAGE="alpine/socat:1.8.0.0"
BUNDLE_TYPE="application/vnd.dev.sigstore.bundle.v0.3+json"

fail() { echo "FAIL: $*" >&2; exit 1; }
step() { printf '\n== %s\n' "$*"; }

for tool in docker jq curl openssl; do
  command -v "${tool}" >/dev/null || fail "${tool} is not on PATH"
done
[ -x ./bin/sindri ] || fail "./bin/sindri is missing; run make build"
if curl -s -o /dev/null --max-time 2 "${BASE}/readyz"; then
  fail "something is already listening on 127.0.0.1:8080; stop it and rerun"
fi

WORK="$(mktemp -d)"
PID=""
cleanup() {
  [[ -n "${PID}" ]] && kill "${PID}" 2>/dev/null || true
  docker rm -fv "${FWD}" >/dev/null 2>&1 || true
  rm -rf "${WORK}"
}
trap cleanup EXIT
docker rm -fv "${FWD}" >/dev/null 2>&1 || true

# block NAME: the lines of the page's <!-- signatures:NAME --> block, fence removed.
block() {
  local out
  out="$(awk -v n="<!-- signatures:$1 -->" -v e="<!-- /signatures:$1 -->" '$0==n{f=1;next}$0==e{f=0}f' "${PAGE}" | sed '1d;$d')"
  [ -n "${out}" ] || fail "${PAGE} has no signatures:$1 block"
  printf '%s\n' "${out}"
}

# runblock NAME: runs a block in this shell. (bash 3.2 on macOS cannot
# `source <(...)`, so it goes through a file.)
runblock() {
  block "$1" > "${WORK}/block-$1.sh"
  # shellcheck disable=SC1090
  source "${WORK}/block-$1.sh"
}

# --- tools ----------------------------------------------------------------------
docker run -d --name "${FWD}" "${SOCAT_IMAGE}" \
  tcp-listen:8080,fork,reuseaddr tcp-connect:host.docker.internal:8080 >/dev/null
mkdir -p "${WORK}/bin" "${WORK}/run" "${WORK}/docker-config"
tool() {
  cat > "${WORK}/bin/$1" <<SHIM
#!/usr/bin/env bash
exec docker run --rm --network container:${FWD} -v "${WORK}/run:/run-dir" -w /run-dir \\
  -v "${WORK}/docker-config:/docker-config" -e DOCKER_CONFIG=/docker-config \\
  -e COSIGN_PASSWORD= "$2" "\$@"
SHIM
  chmod +x "${WORK}/bin/$1"
}
tool oras "${ORAS_IMAGE}"
# A cosign 3 on PATH is used as is; anything else falls back to the pinned image.
if command -v cosign >/dev/null && cosign version 2>&1 | grep -Eq 'GitVersion:[[:space:]]+v3\.'; then
  echo "using $(command -v cosign) ($(cosign version 2>&1 | awk '/GitVersion/{print $2}'))"
  export DOCKER_CONFIG="${WORK}/docker-config"
  export COSIGN_PASSWORD=
else
  echo "using ${COSIGN_IMAGE}"
  tool cosign "${COSIGN_IMAGE}"
fi
export PATH="${WORK}/bin:${PATH}"

# --- the key pair, before the server, because the gate lists the public key ------
cd "${WORK}/run"
step "cosign generates a key pair"
runblock keygen
[ -s cosign.pub ] || fail "cosign wrote no cosign.pub"
KEY_YAML="$(jq -Rs . < cosign.pub)"

# --- the server -----------------------------------------------------------------
docker exec -e PGOPTIONS='--client-min-messages=warning' "${PG_CONTAINER}" psql -q -v ON_ERROR_STOP=1 -U sindri -d sindri \
  -c "DROP DATABASE IF EXISTS ${DB}" -c "CREATE DATABASE ${DB}" >/dev/null

SINDRI_TOKEN="$(openssl rand -hex 32)"
export SINDRI_TOKEN
cat > "${WORK}/sindri.yaml" <<YAML
listen: 127.0.0.1:8080
storage: ${WORK}/data
database: postgres://sindri:sindri@127.0.0.1:${PG_PORT}/${DB}?sslmode=disable
auth:
  static_token: \${SINDRI_TOKEN}
repos:
  docker: { protocol: oci }
lifecycle:
  stages: [dev, prod]
  gates:
    prod:
      - signature: {keys: [${KEY_YAML}]}
YAML

"${ROOT}/bin/sindri" serve --config "${WORK}/sindri.yaml" > "${WORK}/sindri.log" 2>&1 &
PID="$!"
for _ in $(seq 1 50); do
  curl -fsS "${BASE}/readyz" >/dev/null 2>&1 && break
  sleep 0.2
done
curl -fsS "${BASE}/readyz" >/dev/null 2>&1 || { cat "${WORK}/sindri.log" >&2; fail "the server did not become ready"; }

api() { curl -sS -u "token:${SINDRI_TOKEN}" "$@"; }

# --- an image, signed ------------------------------------------------------------
step "push an image and sign it with cosign"
runblock push
runblock sign
[ -n "${DIGEST}" ] || fail "the push block did not set DIGEST"

step "the signature is a Sigstore bundle referrer"
types="$(api "${BASE}/v2/docker/demo/app/referrers/${DIGEST}" | jq -r '[.manifests[].artifactType] | join(",")')"
[ "${types}" = "${BUNDLE_TYPE}" ] \
  || fail "the referrers are [${types}], want [${BUNDLE_TYPE}]; cosign did not push a bundle (see docs/signatures.md)"

step "promotion with the signature passes"
block promote > "${WORK}/block-promote.sh"
promoted="$(source "${WORK}/block-promote.sh")"
echo "${promoted}"
jq -e '.evidence_ids | length == 1' <<<"${promoted}" >/dev/null || fail "the approval names no evidence: ${promoted}"
evidence_id="$(jq -r '.evidence_ids[0]' <<<"${promoted}")"

step "the verification is recorded as Sindri evidence"
ev="$(api "${BASE}/api/v1/subjects/${DIGEST}/evidence" | jq -c --arg id "${evidence_id}" '.items[] | select(.id == $id)')"
echo "${ev}"
[ "$(jq -r '.type' <<<"${ev}")" = signature ] || fail "evidence ${evidence_id} is not signature evidence"
[ "$(jq -r '.metadata.producer' <<<"${ev}")" = sindri ] || fail "evidence is not produced by sindri"
[ "$(jq -r '.metadata.key_id' <<<"${ev}")" != null ] || fail "evidence names no key"

# --- an image nobody signed --------------------------------------------------------
step "an unsigned image is refused"
echo 'unsigned' > unsigned.txt
oras push --plain-http -u token -p "${SINDRI_TOKEN}" localhost:8080/docker/demo/unsigned:1.0 unsigned.txt >/dev/null
UNSIGNED="$(oras resolve --plain-http -u token -p "${SINDRI_TOKEN}" localhost:8080/docker/demo/unsigned:1.0)"
code="$(api -o "${WORK}/refused.json" -w '%{http_code}' -H 'Content-Type: application/json' \
  -d '{"repository":"docker","stage":"prod","reason":"unsigned"}' \
  "${BASE}/api/v1/subjects/${UNSIGNED}/promote")"
cat "${WORK}/refused.json"; echo
[ "${code}" = 409 ] || fail "promoting an unsigned image answered ${code}, want 409"
jq -e '.code == "GATE_FAILED" and (.violations[0].reason | contains("no Sigstore bundle"))' "${WORK}/refused.json" >/dev/null \
  || fail "the refusal does not name the missing signature"

step "a signature from another key is refused"
(cd "${WORK}/run" && mkdir other && cd other && COSIGN_PASSWORD= cosign generate-key-pair >/dev/null 2>&1) \
  || fail "could not generate a second key pair"
echo 'wrongly signed' > wrong.txt
oras push --plain-http -u token -p "${SINDRI_TOKEN}" localhost:8080/docker/demo/wrong:1.0 wrong.txt >/dev/null
WRONG="$(oras resolve --plain-http -u token -p "${SINDRI_TOKEN}" localhost:8080/docker/demo/wrong:1.0)"
cosign sign --key other/cosign.key --use-signing-config=false --tlog-upload=false -y "localhost:8080/docker/demo/wrong@${WRONG}" >/dev/null 2>&1
code="$(api -o "${WORK}/refused.json" -w '%{http_code}' -H 'Content-Type: application/json' \
  -d '{"repository":"docker","stage":"prod","reason":"wrong key"}' \
  "${BASE}/api/v1/subjects/${WRONG}/promote")"
cat "${WORK}/refused.json"; echo
[ "${code}" = 409 ] || fail "promoting an image signed with another key answered ${code}, want 409"
jq -e '.violations[0].reason | contains("does not verify")' "${WORK}/refused.json" >/dev/null \
  || fail "the refusal does not say the signature does not verify"

echo
echo "signature gate passed"

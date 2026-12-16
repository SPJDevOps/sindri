#!/usr/bin/env bash
# The release verification gate (SIN-146, ADR 41): runs the blocks of
# docs/verify.md, unchanged, against a published release, then runs controls
# that must fail: an archive with one changed byte (the checksum and the
# attestation both refuse it), a changed checksums.txt, and the wrong identity
# for an image. Each control is run only after its untampered twin has passed,
# so a failure caused by a missing file or the network is not a pass.
#
#   ./scripts/verify-release-gate.sh [version]
#
# The version has no leading v. The default is the latest GitHub release.
# Needs cosign 3, gh (signed in, or GH_TOKEN set), curl, awk, and sha256sum or
# shasum. The image SBOM block also needs docker with buildx, and is skipped
# without it. The release workflow runs this as its last job.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
PAGE="${ROOT}/docs/verify.md"
REPO="SPJDevOps/sindri"

fail() { echo "FAIL: $*" >&2; exit 1; }
step() { printf '\n== %s\n' "$*"; }

for tool in cosign gh curl awk; do
  command -v "${tool}" >/dev/null || fail "${tool} is not on PATH"
done
command -v sha256sum >/dev/null || command -v shasum >/dev/null || fail "neither sha256sum nor shasum is on PATH"
gh auth status >/dev/null 2>&1 || [[ -n "${GH_TOKEN:-}" ]] || fail "gh is not signed in; run gh auth login or set GH_TOKEN"

VERSION="${1:-}"
if [[ -z "${VERSION}" ]]; then
  VERSION="$(gh release view --repo "${REPO}" --json tagName --jq .tagName)"
  VERSION="${VERSION#v}"
fi
[[ "${VERSION}" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]] || fail "'${VERSION}' is not a version such as 1.14.0 or 1.14.0-rc.1"
export VERSION

step "Checking that v${VERSION} is a signed release"
assets="$(gh release view "v${VERSION}" --repo "${REPO}" --json assets --jq '.assets[].name')" \
  || fail "v${VERSION} is not a release of ${REPO}"
if ! grep -qx 'checksums.txt.sigstore.json' <<<"${assets}"; then
  fail "v${VERSION} is not signed: it has no checksums.txt.sigstore.json. Signing begins with 1.14.0; earlier releases cannot be verified this way"
fi

WORK="$(mktemp -d)"
cleanup() { rm -rf "${WORK}"; }
trap cleanup EXIT
mkdir "${WORK}/run" "${WORK}/scripts"

# block NAME: the lines of the page's <!-- verify:NAME --> block, fence removed.
block() {
  local out
  out="$(awk -v n="<!-- verify:$1 -->" -v e="<!-- /verify:$1 -->" '$0==n{f=1;next}$0==e{f=0}f' "${PAGE}" | sed '1d;$d')"
  [[ -n "${out}" ]] || fail "${PAGE} has no verify:$1 block"
  printf '%s\n' "${out}"
}

# script FILE [NAME ...]: a script of the setup block, then the named blocks.
# A reader runs the same lines in one shell, so each script is one bash
# process in strict mode with VERSION set, as the page tells them to.
script() {
  local file="${WORK}/scripts/$1"
  shift
  { printf 'set -euo pipefail\n'; block setup; for name in "$@"; do block "${name}"; done; } > "${file}"
  printf '%s\n' "${file}"
}

# run DIR SCRIPT: runs a script in a directory; the output is printed.
run() { (cd "$1" && bash "$2"); }

# expect_pass LABEL DIR SCRIPT
expect_pass() {
  step "$1"
  run "$2" "$3" || fail "$1 failed, and it must pass for a genuine release"
}

# expect_fail LABEL DIR SCRIPT REGEX: the script must fail, and the output must
# say why in a way only the tampering explains.
expect_fail() {
  local label="$1" dir="$2" file="$3" why="$4" out rc=0
  step "control: ${label}"
  out="$(run "${dir}" "${file}" 2>&1)" || rc=$?
  if [[ "${rc}" -eq 0 ]]; then
    printf '%s\n' "${out}" >&2
    fail "control '${label}' passed, and it must fail"
  fi
  if ! grep -Eiq "${why}" <<<"${out}"; then
    printf '%s\n' "${out}" >&2
    fail "control '${label}' failed, but not for the expected reason (wanted /${why}/)"
  fi
  echo "failed as required"
}

# The page's blocks, as written.
DOWNLOAD="$(script download.sh download)"
CHECKSUMS="$(script checksums.sh checksums)"
SHA="$(script sha.sh sha)"
PROVENANCE="$(script provenance.sh provenance)"
SBOM_ARCHIVE="$(script sbom-archive.sh sbom-archive)"
IMAGES="$(script images.sh images)"
IMAGE_PROVENANCE="$(script image-provenance.sh image-provenance)"
SBOM_IMAGE="$(script sbom-image.sh sbom-image)"
CHART="$(script chart.sh chart)"

expect_pass "download the archive, checksums.txt, and its bundle" "${WORK}/run" "${DOWNLOAD}"
expect_pass "verify the signature on checksums.txt" "${WORK}/run" "${CHECKSUMS}"
expect_pass "check the archive against checksums.txt" "${WORK}/run" "${SHA}"
expect_pass "verify the archive's provenance" "${WORK}/run" "${PROVENANCE}"
expect_pass "check the archive's SBOM" "${WORK}/run" "${SBOM_ARCHIVE}"
expect_pass "verify both images" "${WORK}/run" "${IMAGES}"
expect_pass "verify the image's provenance" "${WORK}/run" "${IMAGE_PROVENANCE}"
if command -v docker >/dev/null && docker buildx version >/dev/null 2>&1; then
  expect_pass "check the image's SBOM" "${WORK}/run" "${SBOM_IMAGE}"
else
  step "skipping the image SBOM block: docker buildx is not available"
fi
expect_pass "verify the chart" "${WORK}/run" "${CHART}"

# Controls. Each works on a copy of what was downloaded, after the genuine
# files passed the same block above.
# The archive's name comes from the page's own setup block.
ARCHIVE="$(eval "$(block setup)"; printf '%s' "${ARCHIVE}")"
[[ -f "${WORK}/run/${ARCHIVE}" ]] || fail "the setup block names ${ARCHIVE}, which the download block did not fetch"

copy_run() { rm -rf "${WORK}/$1"; cp -R "${WORK}/run" "${WORK}/$1"; }

copy_run tampered-archive
printf 'x' >> "${WORK}/tampered-archive/${ARCHIVE}"
expect_fail "an archive with one byte added fails the checksum" "${WORK}/tampered-archive" "${SHA}" 'FAILED|did not match'
expect_fail "an archive with one byte added has no attestation" "${WORK}/tampered-archive" "${PROVENANCE}" 'no attestations|attestation.*not found|verification failed|failed to verify|404|not found'

copy_run tampered-checksums
printf '%s  %s\n' "$(printf 'tampered' | (sha256sum 2>/dev/null || shasum -a 256) | cut -d' ' -f1)" "extra-file.tar.gz" >> "${WORK}/tampered-checksums/checksums.txt"
expect_fail "a changed checksums.txt fails its signature" "${WORK}/tampered-checksums" "${CHECKSUMS}" 'invalid signature'

# The wrong identity is the right tag's signature checked against another
# release's identity: the block runs unchanged after setup sets IDENTITY.
{ printf 'set -euo pipefail\n'; block setup; printf 'IDENTITY="https://github.com/SPJDevOps/sindri/.github/workflows/release.yml@refs/tags/v0.0.0"\n'; block images; } > "${WORK}/scripts/wrong-identity.sh"
expect_fail "an image checked against the wrong identity" "${WORK}/run" "${WORK}/scripts/wrong-identity.sh" 'expected identit|certificate identity|identity.*match|no matching signatures'

echo
echo "OK: v${VERSION} verifies, and every control failed as required"

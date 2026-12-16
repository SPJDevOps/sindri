# Verifying a release

<!-- commands checked by: scripts/verify-release-gate.sh -->

Every Sindri release is signed, and its provenance is attested, by the GitHub Actions
workflow that built it. Nobody holds a signing key: the workflow signs with a short-lived
certificate tied to its own identity, and the signature is recorded in the public
[Sigstore](https://www.sigstore.dev) log. You check that the file you hold was built by
`release.yml` in this repository, from the tag you expect. ADR 41 explains the choice.

**Signing begins with 1.14.0.** Earlier releases are not signed, and the commands below fail
for them. Verify them by the checksum alone, knowing that proves only that the download was
not damaged, not who built it.

The Windows archives (`.zip`, amd64 and arm64) hold the client commands: `apply`, `diff`,
and `config`. `sindri serve` is not supported on Windows.

## What you need

- [`cosign`](https://docs.sigstore.dev/cosign/system_config/installation/) 3.x
- the [GitHub CLI](https://cli.github.com), signed in (`gh auth login`), for the
  provenance checks
- `curl`, and either `sha256sum` or `shasum`

The blocks below run in bash on Linux and macOS. On Windows, use Git Bash, which
picks the Windows archive; WSL picks the Linux one. Set the version you want to check,
without the `v`, then run the setup block once in the same shell:

```bash
VERSION=1.14.0
```

<!-- verify:setup -->
```bash
OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$(uname -m)" in x86_64|amd64) ARCH=amd64 ;; *) ARCH=arm64 ;; esac
EXT=tar.gz
case "${OS}" in mingw*|msys*|cygwin*) OS=windows EXT=zip ;; esac
ARCHIVE="sindri_${VERSION}_${OS}_${ARCH}.${EXT}"
RELEASE="https://github.com/SPJDevOps/sindri/releases/download/v${VERSION}"
REPO="SPJDevOps/sindri"
WORKFLOW="SPJDevOps/sindri/.github/workflows/release.yml"
IDENTITY="https://github.com/SPJDevOps/sindri/.github/workflows/release.yml@refs/tags/v${VERSION}"
ISSUER="https://token.actions.githubusercontent.com"
```
<!-- /verify:setup -->

`IDENTITY` is the whole point. It names the workflow file and the tag it ran for. A
signature made by any other workflow, any other repository, or any other tag does not match,
however valid it is otherwise.

## A binary archive

Download the archive, the list of checksums, and the signature of that list:

<!-- verify:download -->
```bash
curl -fsSLO "${RELEASE}/${ARCHIVE}"
curl -fsSLO "${RELEASE}/checksums.txt"
curl -fsSLO "${RELEASE}/checksums.txt.sigstore.json"
```
<!-- /verify:download -->

The release signs `checksums.txt`, not each archive. The list names every archive and every
SBOM, so one signature covers them all. Check the signature first:

<!-- verify:checksums -->
```bash
cosign verify-blob \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity "${IDENTITY}" \
  --certificate-oidc-issuer "${ISSUER}" \
  checksums.txt
```
<!-- /verify:checksums -->

It prints `Verified OK`. Then check that your archive is the one the list names:

<!-- verify:sha -->
```bash
awk -v f="${ARCHIVE}" '$2 == f' checksums.txt > "${ARCHIVE}.sha256"
test "$(wc -l < "${ARCHIVE}.sha256")" -eq 1
if command -v sha256sum >/dev/null; then
  sha256sum -c "${ARCHIVE}.sha256"
else
  shasum -a 256 -c "${ARCHIVE}.sha256"
fi
```
<!-- /verify:sha -->

It prints `OK` after the archive's name. The order matters: a checksum list that you have
not verified proves nothing.

## Build provenance

Each archive, and each image and chart below, also carries a
[SLSA build provenance](https://slsa.dev/spec/v1.0/provenance) attestation. It says which
repository, which workflow, and which commit built the file. This checks it against
GitHub's record, for the same workflow and tag:

<!-- verify:provenance -->
```bash
gh attestation verify "${ARCHIVE}" \
  --repo "${REPO}" \
  --signer-workflow "${WORKFLOW}" \
  --source-ref "refs/tags/v${VERSION}"
```
<!-- /verify:provenance -->

An archive that was changed after the build has no attestation, and this fails.

## The SBOM of an archive

Each archive has a software bill of materials in SPDX JSON, named after it. It is listed in
`checksums.txt`, so the signature you verified above covers it:

<!-- verify:sbom-archive -->
```bash
curl -fsSLO "${RELEASE}/${ARCHIVE}.sbom.json"
awk -v f="${ARCHIVE}.sbom.json" '$2 == f' checksums.txt > "${ARCHIVE}.sbom.json.sha256"
test "$(wc -l < "${ARCHIVE}.sbom.json.sha256")" -eq 1
if command -v sha256sum >/dev/null; then
  sha256sum -c "${ARCHIVE}.sbom.json.sha256"
else
  shasum -a 256 -c "${ARCHIVE}.sbom.json.sha256"
fi
grep -q '"spdxVersion"' "${ARCHIVE}.sbom.json"
```
<!-- /verify:sbom-archive -->

## An image

There are two images, `ghcr.io/spjdevops/sindri:<version>` and the one with Trivy,
`ghcr.io/spjdevops/sindri:<version>-trivy`. Each tag is signed by digest, so the signature
covers every platform in the image. Verify by tag, then pin the digest it printed:

<!-- verify:images -->
```bash
for tag in "${VERSION}" "${VERSION}-trivy"; do
  cosign verify \
    --certificate-identity "${IDENTITY}" \
    --certificate-oidc-issuer "${ISSUER}" \
    "ghcr.io/spjdevops/sindri:${tag}"
done
```
<!-- /verify:images -->

Each run prints the checks it made, then the signed payload. The digest to pin is its
`docker-manifest-digest`. The provenance of the image checks the same way as an
archive's:

<!-- verify:image-provenance -->
```bash
gh attestation verify "oci://ghcr.io/spjdevops/sindri:${VERSION}" \
  --repo "${REPO}" \
  --signer-workflow "${WORKFLOW}" \
  --source-ref "refs/tags/v${VERSION}"
```
<!-- /verify:image-provenance -->

The tags `latest` and `latest-trivy` move only for a final release, never for a
pre-release, and carry the same signature as the version tag they point at. Deploy a
version or a digest, not `latest` ([Upgrading](upgrading.md#pinning)).

### The SBOM of an image

The image's SBOM is built into it. BuildKit writes it as an attestation manifest beside
each platform's image, inside the same index the signature covers, so the signature on the
image covers the SBOM too. There is no separate SBOM signature to verify. This needs Docker
with `buildx`, and prints one line per platform:

<!-- verify:sbom-image -->
```bash
docker buildx imagetools inspect "ghcr.io/spjdevops/sindri:${VERSION}" \
  --format '{{ json .SBOM }}' | grep '"spdxVersion"'
```
<!-- /verify:sbom-image -->

## Mirroring into an air-gapped network

On ghcr.io the signature and the provenance are stored beside the image, not inside it. A
tool that copies only the image leaves them behind. Use one that copies referrers too, such
as `oras copy -r`. `gh attestation verify` asks GitHub's API by default; with
`--bundle-from-oci` it reads the attestation from the registry instead.

## The Helm chart

The chart is pushed to `oci://ghcr.io/spjdevops/charts/sindri` with the release's version,
signed by digest and attested by the same workflow:

<!-- verify:chart -->
```bash
cosign verify \
  --certificate-identity "${IDENTITY}" \
  --certificate-oidc-issuer "${ISSUER}" \
  "ghcr.io/spjdevops/charts/sindri:${VERSION}" > /dev/null
gh attestation verify "oci://ghcr.io/spjdevops/charts/sindri:${VERSION}" \
  --repo "${REPO}" \
  --signer-workflow "${WORKFLOW}" \
  --source-ref "refs/tags/v${VERSION}"
```
<!-- /verify:chart -->

## What this does and does not prove

It proves the file was built and signed by the release workflow of `SPJDevOps/sindri` for
that tag, and that it has not changed since. It does not prove the source is free of
mistakes, and it does not say the tag is a version you should run. The signature is
recorded in the public Sigstore log, so a signature made with the workflow's identity
shows up there, whoever made it.

The release is checked this way, by this page's commands, at the end of every release
(`scripts/verify-release-gate.sh`), together with controls that must fail: an archive with
one changed byte, a changed `checksums.txt`, and the wrong identity.

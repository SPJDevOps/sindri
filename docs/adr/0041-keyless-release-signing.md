# 41. Releases are signed keyless, with the release workflow's GitHub identity

- **Status:** Accepted
- **Date:** 2026-12-16
- **Relates to:** [ADR 23](0023-scanning-as-a-queue-job-and-the-open-core-line.md),
  [ADR 28](0028-helm-chart-location-and-publishing.md),
  [ADR 36](0036-signature-verification.md), roadmap Sprint 21

## Context

Sindri sells supply-chain security, and until v1.13.0 its own releases carried an
unsigned `checksums.txt`. Anyone who could replace a release asset could replace the
checksum beside it. The registry tells users to gate images on a signature, so it has to
hold itself to the same rule. A release is four kinds of artifact: archives, two images, a
Helm chart, and the SBOMs. Windows archives join them in 1.14.0 (SIN-58 needs the client
there), so the signing scheme has to cover them without a per-platform step.

## Decision

1. **Signing is keyless, with the identity of the release workflow.** The release job
   asks GitHub for an OIDC token, cosign exchanges it for a short-lived certificate from
   Sigstore's Fulcio, and the signature goes into the public Rekor log. The certificate's
   subject is `https://github.com/SPJDevOps/sindri/.github/workflows/release.yml@refs/tags/v<version>`
   and its issuer is `https://token.actions.githubusercontent.com`. A verifier pins both.
   No signing key exists to store, rotate, or lose. Only jobs that sign are granted
   `id-token: write` and `attestations: write`.

2. **What is signed.**
   - `checksums.txt`, with `cosign sign-blob --bundle`, written as
     `checksums.txt.sigstore.json`. It lists every archive and SBOM, so one signature
     covers them. goreleaser runs this (`signs:`).
   - Both images, by digest, for every tag pushed (`docker_signs:`). The digest is the
     index's, so the signature covers the per-platform manifests and the attestation
     manifests inside it.
   - The Helm chart, by the digest `helm push` prints. The workflow fails if it prints
     none.

3. **Build provenance is attested, in addition.** `actions/attest` writes a SLSA
   provenance attestation for `checksums.txt` (so for each file it lists), for each image
   digest, and for the chart. `push-to-registry` also stores it beside the image, so a
   mirror made with a tool that copies referrers (`oras copy -r`) keeps it. A plain copy of
   the image leaves the signature and the provenance behind. `actions/attest-build-provenance` is now only a wrapper around it.
   Provenance answers a different question from the signature: not "who signed this" but
   "which repository, workflow, and commit built it", which `gh attestation verify`
   checks against GitHub's record.

4. **SBOMs.** syft writes one SPDX SBOM per archive, and checksums cover it. The image's
   SBOM is BuildKit's, an attestation manifest inside the image index that dockers_v2
   already builds. The signature on the index covers it. No second SBOM attestation is
   made for images.

5. **Pre-releases do not move `latest`.** A tag with a pre-release part (`v1.14.0-rc.1`)
   is published as a GitHub pre-release and does not move `latest` or `latest-trivy`.
   Signing can only be tried for real by pushing a tag, and a trial must not move what
   users pull by default.

6. **The release is verified by its own page.** The last job of the release workflow runs
   `scripts/verify-release-gate.sh`, which runs the commands of `docs/verify.md` as
   written against what was just published, and then controls that must fail: a changed
   archive, a changed `checksums.txt`, and the wrong identity. A release that cannot be
   verified fails that job, though its assets are already out.

7. **The Go build cache is off in the release job.** Another workflow, including a pull
   request, may have written a cache. A signed binary must not depend on one.

## Consequences

- **Keyless signing writes the workflow's identity to a public log.** Rekor is public and
  permanent. Every signature records the repository, the workflow path, and the tag in
  the certificate, and nothing can remove it. That is the point for a public project, and
  it is also a fact: a fork that signs this way publishes its repository name. No email
  address or secret is recorded.
- **Signing depends on Sigstore and GitHub being up when a release is cut.** If Fulcio or
  Rekor is down, the release job fails. goreleaser signs the checksum list before it
  uploads the archives, but it pushes an image before it signs it, so a failure there
  can leave an unsigned image tag in the registry, `latest` included for a final release.
  The GitHub release is published before its provenance is attested, so a failure there
  leaves a signed release without provenance, and without its chart.
  The failed job is the signal. A release that failed to sign is repaired by a new patch
  tag, not by re-running the old one.
- **Verification needs trust in the workflow, not in a person.** Anyone who can change
  `release.yml` on a tag, or merge to the default branch and tag it, can produce a valid
  signature. Restricting who may push `v*` tags and change `main` is therefore part of the
  control. It is a repository setting, not something this workflow can enforce, and it
  was not enabled when this was written. The signature proves what built the file, not that the source was reviewed.
- **Each tag gets its own signature.** goreleaser signs once per pushed tag, so a digest
  published as `1.14.0` and `latest` has two signatures. Both verify.
- **Releases before 1.14.0 stay unsigned.** Nothing can be added to them honestly: a
  signature made today would carry today's tag and workflow, not theirs. The docs say so.
- **A verifier can work offline.** The bundle holds the certificate and the log's
  inclusion proof, so `cosign verify-blob --bundle` needs only a Sigstore trusted root,
  which an air-gapped site can carry in.
- **Signing is only proven by a real tag.** It cannot run on a pull request. The first
  real test is a pre-release tag.

## Rejected

- **A long-lived signing key.** One maintainer would hold it. Custody, rotation, and
  the question "was it stolen" all have to be answered for ever, and a leaked key signs
  anything. A key in a repository secret is no safer than the workflow identity and gives
  a verifier nothing to pin but the key, with no statement of what built the file.
- **Signing only the checksums, not the images.** The checksum list covers archives. It
  says nothing about an image, and users deploy the image. Images are signed by digest,
  because that is the one thing a registry cannot change under them.
- **A separate image SBOM attestation.** BuildKit's SBOM is already inside the image
  index, so the image signature covers it. A second attestation would be a second thing to
  keep in step and would verify the same facts. It would only help for a registry that
  drops attestation manifests when it mirrors an image; tools that copy the index (crane,
  oras, `docker buildx imagetools create`) keep them.
- **Signing each archive on its own.** The checksum signature already covers them and
  adds one verification step, not N downloads of N bundles. `gh attestation verify` gives
  the per-file check.
- **Verifying only in the docs.** A page that nothing runs goes stale. The gate runs it.

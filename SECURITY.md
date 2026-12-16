# Security policy

Sindri is a registry: supply-chain security is the product, so a security
report is the most useful thing anyone can send.

## Reporting a vulnerability

Please **do not open a public issue**. Report privately through GitHub:
[Security → Report a vulnerability](https://github.com/SPJDevOps/sindri/security/advisories/new)
on this repository. Reports there are visible only to the maintainers.

Include what you can:

- the version (`sindri version`) and the storage backend
- the protocol and client, with its version and operating system, if one is
  involved
- the steps to reproduce, or a proof of concept
- what an attacker gains, and what they need first

We aim to acknowledge a report within **3 working days** and to agree on a fix
and a disclosure date within **14 days**. We credit reporters in the advisory
unless you ask us not to.

## Supported versions

Only the newest minor release gets security fixes. A fix lands on `main`, and
ships as a patch of that release when it cannot wait for the next one, as
1.13.1 did for 1.13. Older minor releases get no backports, and release
candidates are fixed only by the release that follows them.

| Version | Security fixes |
|---|---|
| newest minor release, at its latest patch | yes |
| any earlier release | no, upgrade |
| release candidates | no, move to the release |

Upgrade one minor release at a time, as [Upgrading](docs/upgrading.md)
describes. Published fixes are listed under
[Security advisories](https://github.com/SPJDevOps/sindri/security/advisories).

## Verifying a release

Releases from 1.14.0 on are signed with Sigstore by the release workflow, and carry
build provenance. Check the archives, images, and chart with the commands in
[Verifying a release](https://spjdevops.github.io/sindri/verify.html)
([docs/verify.md](docs/verify.md)). Earlier releases are not signed.

## What we especially want to hear about

These are the properties the design exists to protect (ARCHITECTURE.md
section 2):

- **Cross-repository reads (invariant I2).** Any way to read a blob,
  manifest, file, evidence document, or UI page through a repository it is not
  placed in, or that the caller may not read. Deduplication means the bytes
  are physically present for everyone, so this is the most serious class.
- **Dependency confusion (invariant I5).** Any way a name claimed by a hosted
  repository is served from a proxy member of a virtual repository.
- **Unverified content.** Any way bytes reach a content-addressed key under a
  digest they do not hash to.
- **A package that is not what Sindri read.** Any upload Sindri accepts whose
  name, version, or manifest a real client then reads differently.
- **A gate that says yes when it should not.** Any way an artifact is promoted
  past missing evidence, a scan above the severity ceiling, or a failed
  signature check, or a pod runs an unapproved image in a namespace the
  admission webhook governs.
- **Garbage collection data loss.** Any way the collector deletes a blob that
  a tag, file, cache entry, evidence, ledger event, or in-flight push still
  needs.
- **Authentication and authorization bypass.** Any route that skips
  `auth.Authorize`, any way an expired or revoked credential keeps working,
  or any way the browser session cookie authorizes a write.
- **Upload URLs and tokens.** Any way a Sindri-signed Hugging Face upload URL
  or token places content, reads it, or works outside the upload it was made for.
- **Ledger tampering.** Any way to change or delete a `lifecycle_events` row.
- **Release integrity.** Any way a file, image, or chart that the release
  workflow did not build passes the checks in "Verifying a release".

## Out of scope

- The quickstart's Compose file. It runs a development identity provider
  that signs in anyone as an administrator, and it says so.
- Denial of service through very large uploads to an authorized write
  credential. Size limits are an operator's configuration.
- Findings that need an administrator's credential to exploit.
- The limits [Kubernetes admission](docs/kubernetes-admission.md#harden-it)
  documents, such as un-governing a namespace by removing its label.

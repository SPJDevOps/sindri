# 36. Signature verification at promotion

- **Status:** Accepted
- **Date:** 2026-12-02
- **Relates to:** [ADR 16](0016-lifecycle-gates-and-evidence-in-v1.md),
  [ADR 29](0029-what-a-scan-covers.md), [ADR 30](0030-severity-gate.md),
  [ADR 32](0032-oci-referrers.md), roadmap M14

## Context

A `signature` gate has meant "some signature evidence is attached" since ADR 16, and
ADR 32 added that a cosign signature pushed to Sindri is found by cosign yet never
satisfies the gate. The pitch says Sindri answers "is exactly this digest approved?";
for a supply-chain registry that has to include "and was it signed by someone we
trust?". This ADR decides how Sindri verifies an OCI signature, and amends ADR 32's
second decision.

## Decision

1. **The library is `github.com/sigstore/sigstore-go`.** It is the Sigstore project's
   verification library: bundle parsing, certificate chain and SCT checks, Rekor
   inclusion proofs, RFC 3161 timestamps, and a TUF client for the public-good trust
   root. It is not in CLAUDE.md's locked choices, so this ADR is the record that the
   table now has an entry: signature verification uses it. It is imported by
   `internal/sigverify` only.

2. **The format is the Sigstore bundle pushed as an OCI referrer.** The referrer's
   `artifactType` is `application/vnd.dev.sigstore.bundle.v0.3+json`, its config is the
   empty descriptor, and its single layer holds the bundle JSON with the same media
   type. This is what cosign v3 pushes by default and cosign v2 pushes with
   `--new-bundle-format`. The legacy format, a `sha256-<hex>.sig` tag holding a simple
   signing payload, is out of scope and the docs say so. Sindri requires exactly one
   layer in such a manifest, and refuses a bundle larger than 1 MiB. cosign 3 signs a
   DSSE envelope holding an in-toto statement with the predicate type
   `https://sigstore.dev/cosign/sign/v1` (found by running it); a bare message signature
   over the digest is accepted too, and a statement with any other predicate type is an
   attestation, not a signature, and is refused. Keyed signing needs
   `--use-signing-config=false --tlog-upload=false` to stay offline.

3. **Sindri verifies at promotion.** Promotion is a write, so this is "validate at write
   time". The work is offline crypto over a few kilobytes, it is always done against the
   gate's current identities and keys, and a result is never stale. A push-time job
   would have to be repeated whenever a gate's keys changed. The bundle blob is read
   before the promotion transaction opens, so no transaction waits on the object store
   (ADR 30); the evidence row is written inside it.

4. **A referrer is still never evidence by itself.** This amends ADR 32 decision 2.
   Pushing a signature does not create a row in `evidence`. When a promotion runs a
   `signature` rule with identities or keys, Sindri reads the referrers it holds, runs
   the verification, and only a success is recorded: `signature` evidence with metadata
   `producer: sindri`, the issuer and subject, or the key fingerprint, `signed_at`, the
   earliest timestamp the verifier checked (a timestamp authority's or the log's), which a
   keyless bundle always has and a key-signed bundle with no log entry does not, so the
   field is absent for that one, and the digest of the bundle manifest. The bundle's
   blob is the evidence body. The evidence id is added to the approval's
   `evidence_ids`, so the ledger shows what satisfied the gate. As with scans
   (ADR 29), evidence without `producer: sindri` never satisfies a verifying rule; it
   is not read by one at all.

5. **Placement decides which referrers count (I2).** Only referrers placed in the
   repository being promoted into are candidates: `manifest_subjects` joined with
   `repository_blobs` for that repository, the query the referrers API uses. A signature
   pushed to another repository for the same digest does not count. The bundle's bytes
   are read through `cas` only after that check.

   The evidence a verification records is placed the same way. It names the signer
   (the issuer and subject, which for a keyless signature can be an email address or a
   CI workflow URI) and its body is the bundle, which are exactly what the referrers API
   shows only to readers of the repository the bundle was pushed to. So the evidence row
   records the repository it was verified in (`evidence.repo_id`, migration 00022,
   additive and nullable; NULL means subject-wide, as for every earlier row and every
   document a client attaches). The evidence list, the evidence download, and the UI
   artifact page show a row with a `repo_id` only to a caller who can read that
   repository, and answer 404 for its bytes otherwise. A bare `signature` presence rule
   reads only subject-wide rows and rows of the repository being promoted into. Ledger
   entries and notifications carry evidence ids only, never the metadata or the bytes.
   Reading a subject through any repository that holds it is not enough.

6. **The gate.** The verifying form is a mapping in the gates list:
   `signature: {identities: [...], keys: [...]}`. An identity is an OIDC issuer plus
   either an exact `subject` or a `subjectRegExp`, which is anchored (`\A(?:...)\z`) so a
   partial match cannot pass. The expression must compile on its own, and the anchored
   form is built from its parsed syntax tree rather than by string concatenation, so no
   expression can close the anchor's group and escape it; keys are PEM public keys of a kind verification can load (RSA of 2048 bits or more, ECDSA on P-256, P-384 or P-521, Ed25519), checked when the gate is loaded or written, so a key that could never verify is refused up front; a key that still fails to load at promotion is a gate violation, not a server error. Any one identity or key
   matching passes. It is stored as `{"signature": {...}}`, a third union member beside
   `evidence` and `scan`. A bare `signature` stays presence-only, and the loader logs a
   deprecation warning for it.

7. **Trust root.** A server-level `signatures:` section names it. `trustedRoot: <path>`
   loads a local `trusted_root.json` and turns network access off, for an air-gapped
   install. Without it Sindri uses sigstore-go's TUF client against the Sigstore
   public-good instance, with the cache in `signatures.tufCacheDir`, which defaults to
   `sindri/sigstore-tuf` under the user cache directory, as `scanning.cacheDir` does.
   The root is fetched lazily on the first promotion that needs it, never at startup, so
   an unreachable TUF mirror does not stop the server, and a failed fetch is retried
   after 30 seconds rather than on every promotion. A root already fetched is kept when a
   refresh fails, but for at most 7 days after its last successful fetch; keeping it
   forever would defeat TUF's freeze protection, which is that a client that cannot
   refresh its metadata stops trusting the old copy. A promotion that needs the root
   while it is unavailable, or older than that, fails closed with the violation
   `no trusted root available`.

8. **What a bundle needs.** A certificate-signed (keyless) bundle needs the root: the
   certificate chain, the SCT when the root lists CT logs, the transparency log entry
   when the root lists Rekor logs, and a timestamp are all checked. A key-signed bundle
   with no transparency log entry needs no root and is verified offline against the
   gate's keys. A key-signed bundle that carries a transparency log entry has that entry
   verified when a root is available; **when no root is available (not configured and
   the network is down), that bundle fails closed** with `no trusted root available to
   verify its transparency log entry`, rather than being accepted with the entry
   ignored. A signature that claims a log entry Sindri cannot check is not treated as
   one that claims none. Another bundle on the same subject can still satisfy the gate.

## Consequences

- A bare message signature, which cosign v2 writes with `--new-bundle-format`, is
  accepted, because those users have no other way to produce a bundle. It proves only
  that the identity (or key) signed bytes whose digest is the subject's: the signature
  carries no statement of what the signer meant by it. A DSSE envelope with cosign's
  sign predicate, cosign 3's default, states that claim in the signed payload, so DSSE
  is the format to recommend and to move to.
- Keyless verification checks the issuer and subject the gate names, nothing else in
  the certificate. A gate that needs more, such as a workflow ref, can use a
  `subjectRegExp`.
- A key rotation is a change to the gate, applied by `serve --config`; the next
  promotion verifies against the new keys, and approvals already in the ledger stand.
- The ledger shows a sindri-produced `signature` evidence id per verifying gate. Because
  that row is ordinary `signature` evidence, a bare `signature` gate on another stage is
  satisfied by it too.
- A promotion pays for reading up to the bundles of one subject's referrers. The number
  verified is capped at the newest 20 per subject and each at 1 MiB. Referrers are taken
  newest first, by the creation time of the referrer manifest's blob, and one that is not
  a well-formed bundle reference (not JSON, not exactly one bundle layer, too large) is
  skipped without counting against the 20, with at most 100 looked at, so a pusher with
  write access cannot hide a real signature behind junk by sheer number without
  also pushing 20 newer verifiable-looking bundles. When some are not checked the
  violation says so (`more than 20 signature referrers; only the newest 20 were
  checked`). This is a denial of service for that subject at worst, never an acceptance.
- Rolling back to 1.8 with a `signature` mapping stored stops that binary from
  starting under `serve --config`, because its rule parser rejects the key (it fails
  closed). Remove verifying gates before rolling back. The new `signatures:` section
  also fails an older binary's strict config loader.
  Without `--config`, a 1.8 binary starts, but a promotion into a stage whose stored gates
  include a signature mapping fails, because its rule parser rejects the mapping.
- The default (online) mode contacts `tuf-repo-cdn.sigstore.dev` from the server. The
  docs say so, and say what to set to avoid it.

## Alternatives rejected

- **Shelling out to cosign.** Another binary to ship and pin, a process per promotion,
  and its failures arrive as text.
- **Cosign's own Go packages.** They pull in a very large dependency tree for a feature
  that needs verification only. sigstore-go is the verification half, maintained by the
  same project for this use.
- **Making a bare `signature` verify.** It has no identities to verify against, and it
  would make every promotion that passes today stop passing on upgrade.
- **Evidence uploaded through the API only.** The client would assert "this is verified"
  or Sindri would verify a document it was handed with no tie to the image; the signature
  cosign pushes is already where it needs to be.
- **A queue job at push time.** It would be stale whenever a gate's keys or identities
  changed, would need a re-run on every change, and would leave a window between push
  and result in which a promotion fails for no reason the client can see.
- **Ignoring a transparency log entry that cannot be checked.** It would turn a failed
  check into a silent pass.

# Signatures

<!-- commands checked by: scripts/signature-gate.sh -->

A `signature` gate can verify a [Sigstore](https://www.sigstore.dev) signature on an
image before Sindri lets it into a stage. Sindri reads the signature that `cosign sign`
pushed next to the image, checks it against the identities or public keys the gate names,
and records what it checked. This page is about OCI images; npm provenance is not covered
yet.

## What Sindri checks, and when

Sindri verifies **at promotion**, not when the signature is pushed. A promotion into a
stage whose gate has a `signature` mapping:

1. lists the signatures placed in the repository you promote into as referrers of the
   image (the [referrers API](clients/referrers.md) lists the same thing),
2. verifies each one with the same code and trust rules as `cosign verify`, offline,
3. passes when one of them verifies against any one identity or key in the gate, and
4. records the check as `signature` evidence whose `producer` is `sindri`, and adds that
   evidence's id to the approval, so the ledger shows what satisfied the gate.

Only signatures pushed to **that repository** count. A signature for the same digest in
another repository does not, however it got there. A signature that is only pushed is not
evidence: nothing is recorded until a promotion verified it. A refused promotion records
nothing.

Verification is against the gate as it stands at the moment of promotion. Changing a gate's
keys or identities needs no re-verification step, and an approval already in the ledger
stands.

## The format cosign must push

Sindri reads **Sigstore bundles pushed as OCI referrers**: a manifest that names the image
as its `subject`, has the artifact type `application/vnd.dev.sigstore.bundle.v0.3+json`, and
holds one layer of the same media type with the bundle JSON. cosign 3 pushes this by default; it needs `--use-signing-config=false --tlog-upload=false` to sign with a key without the public log.

Prefer cosign 3's default, a DSSE envelope whose statement says "this is a signature over
this digest". Sindri also accepts the bare message signature that cosign v2 writes with
`--new-bundle-format`, but that proves only that the identity or key signed bytes with the
image's digest; it carries no statement of what the signer meant by it.

The older cosign format, a tag named `sha256-<hex>.sig` holding a simple signing payload,
is **not supported**, and neither is an attestation (`cosign attest`) as a signature. To
check what your cosign pushed, list the referrers:

```bash
curl -fsS -u "token:$SINDRI_TOKEN" "http://localhost:8080/v2/docker/demo/app/referrers/$DIGEST" \
  | jq -r '.manifests[].artifactType'
```

It should print `application/vnd.dev.sigstore.bundle.v0.3+json`. If it prints
`application/vnd.dev.cosign.artifact.sig.v1+json`, or nothing, update cosign.

## Sign with a key

Generate a key pair. cosign asks for a password; the private half, `cosign.key`, stays with
whoever signs, and the public half, `cosign.pub`, goes into the gate.

<!-- signatures:keygen -->
```bash
cosign generate-key-pair
```
<!-- /signatures:keygen -->

Push an image (this stands in for one) and sign it by digest:

<!-- signatures:push -->
```bash
echo 'hello' > hello.txt
oras push --plain-http -u token -p "$SINDRI_TOKEN" \
  localhost:8080/docker/demo/app:1.0 hello.txt
DIGEST="$(oras resolve --plain-http -u token -p "$SINDRI_TOKEN" localhost:8080/docker/demo/app:1.0)"
```
<!-- /signatures:push -->

<!-- signatures:sign -->
```bash
cosign login localhost:8080 -u token -p "$SINDRI_TOKEN"
cosign sign --key cosign.key --use-signing-config=false --tlog-upload=false -y "localhost:8080/docker/demo/app@$DIGEST"
```
<!-- /signatures:sign -->

This example stays out of the public transparency log with `--tlog-upload=false` so that it
runs offline. Leave that flag out for real use; see [the trust root](#the-trust-root) for
what Sindri then needs.

Name the key in the gate. The value is the PEM text of `cosign.pub`:

```yaml
lifecycle:
  stages: [dev, prod]
  gates:
    prod:
      - signature:
          keys:
            - |
              -----BEGIN PUBLIC KEY-----
              MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE...
              -----END PUBLIC KEY-----
```

A key must be one signatures can be verified with: RSA of 2048 bits or more, ECDSA on P-256,
P-384 or P-521, or Ed25519. Sindri refuses any other key when it loads the gate.

Then promote:

<!-- signatures:promote -->
```bash
curl -fsS -u "token:$SINDRI_TOKEN" -H 'Content-Type: application/json' \
  -d '{"repository":"docker","stage":"prod","reason":"release 1.0"}' \
  "http://localhost:8080/api/v1/subjects/$DIGEST/promote"
```
<!-- /signatures:promote -->

The response lists the evidence the gate read in `evidence_ids`. An image with no signature,
or one signed with another key, is refused with `409 GATE_FAILED` and a violation that says
why:

```json
{
  "code": "GATE_FAILED",
  "message": "promotion to prod refused: signature(key 3f2a91c4): bundle sha256:9d1c...: signature does not verify against any key the gate lists: ...",
  "violations": [
    {
      "rule": "signature(key 3f2a91c4)",
      "reason": "bundle sha256:9d1c...: signature does not verify against any key the gate lists: ..."
    }
  ]
}
```

## Sign without a key (keyless)

With keyless signing the signer proves an identity to a certificate authority (Fulcio),
which issues a short-lived certificate naming the signer. The gate names the identities it
accepts: the OIDC **issuer** that vouched for the signer, and the **subject** the issuer
vouched for. For a GitHub Actions workflow the issuer is
`https://token.actions.githubusercontent.com` and the subject is the workflow's URL and ref.

```yaml
lifecycle:
  stages: [dev, prod]
  gates:
    prod:
      - signature:
          identities:
            # Exactly this identity:
            - issuer: https://accounts.google.com
              subject: release@example.com
            # Or any tag of this workflow in this organisation:
            - issuer: https://token.actions.githubusercontent.com
              subjectRegExp: 'https://github.com/acme/[^/]+/\.github/workflows/release\.yml@refs/tags/.*'
```

Each identity needs an `issuer` and exactly one of `subject` and `subjectRegExp`. A
`subjectRegExp` is **anchored at both ends**: it must match the whole subject, so
`ci@example.com` does not accept `ci@example.com.attacker.example`. Write `.*` where you
mean "anything". Any one identity matching passes.

A keyless signature needs a trust root: the certificate has to chain to Fulcio, and the
signing time comes from the transparency log or a timestamp authority. See the next
section.

You can list identities and keys in one gate; a signature passes on any one of them.

## The trust root

Keyless verification needs the Sigstore **trusted root**: the public keys of the
certificate authority, the transparency log, and the timestamp authority. A key signature
needs none of it, with one exception, below. The `signatures` section of the server
configuration says where the root comes from:

```yaml
signatures:
  trustedRoot: /etc/sindri/sigstore/trusted_root.json   # air-gapped
```

- **Without `trustedRoot`** (the default), Sindri fetches the Sigstore public-good root
  through its TUF repository (`tuf-repo-cdn.sigstore.dev`), and keeps the TUF metadata in
  `signatures.tufCacheDir`, which defaults to `sindri/sigstore-tuf` under the user cache
  directory. It fetches on the first promotion that needs it, never at startup, refreshes
  every 12 hours, and keeps the older root if a refresh fails, for at most 7 days after the
  last successful fetch. Beyond that the promotion is refused with `no trusted root
  available`, because a client that cannot refresh TUF metadata must not trust the old
  copy forever. If the very first fetch fails the promotion is refused the same way, and
  the next attempt waits 30 seconds.
- **With `trustedRoot`**, Sindri reads that `trusted_root.json` and makes no network
  request for verification. This is the setting for an air-gapped install and for a private
  Sigstore deployment. Produce the file with `cosign trusted-root create`, or copy it from
  the deployment. Restart the server to pick up a replaced file.

A key-signed bundle that carries a **transparency log entry** (cosign adds one unless you
pass `--tlog-upload=false`) has that entry verified, so it needs the root too. If no root
is available, that bundle is refused with `no trusted root available to verify its
transparency log entry`; Sindri does not ignore an entry it cannot check. The entry may be a
Rekor v1 entry or a Rekor v2 entry, which carries no integrated time: a key has no validity
window, so the entry is checked against the root but no signing time is required. A bundle without
an entry verifies offline against the keys, always.

## The bare `signature` gate

A gate written as the string `signature` still means what it always meant: signature
**evidence is present** on the subject, attached through
`POST /api/v1/subjects/{digest}/evidence`. It verifies nothing, and a referrer cosign pushed
is not evidence for it. The loader logs a warning for each one, and a later release may
remove it. Replace it with the `signature` mapping above.

A stage can have both a bare `signature` and one mapping. The evidence a verifying gate
records is ordinary `signature` evidence, so it also satisfies a bare gate on another stage of the
same repository. The evidence is tied to the repository it was verified in: it names the signer
and carries the bundle, so only callers who can read that repository see it in the evidence
list, the evidence download, and the artifact page, and another repository holding the same
image neither shows nor counts it.

## Limits

- Sindri verifies at most the newest 20 signature bundles of one image in the repository, newest
  first, and each bundle may be at most 1 MiB. A referrer that is not a well-formed bundle
  reference does not count against the 20, and at most 100 referrers are looked at. When more
  exist the refusal says `more than 20 signature referrers; only the newest 20 were checked`:
  anyone who can push to the repository can add referrers, so remove stale ones.
- Only SHA-256 digests are supported, which is all Sindri stores.
- An image index (a multi-platform image) is signed as one manifest, and the signature is
  checked against the index's digest. cosign signs each platform manifest too with
  `--recursive`; those have their own signatures.
- Verification reads bytes from storage, so a promotion needs the object store as well as
  the database.

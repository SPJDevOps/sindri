# Using Sindri for Hugging Face models and datasets

<!-- commands checked by: scripts/huggingface-gate.sh -->

Sindri serves the Hugging Face Hub's API at `/huggingface/{repo}/`, so that
`huggingface_hub`, `transformers` and `datasets` download from it by setting one
environment variable. This release serves **downloads** from hosted, proxy and virtual
repositories. **Uploads come in a later release**; until then a hosted repository can only
be filled by the server's own tooling.

Hub paths carry a repository id with a slash in it, so each Sindri repository is one
path segment, and the client is pointed at that segment. Declare the repositories in the
configuration file. Hub responses carry absolute links on the server's own origin, so a
server with a Hugging Face repository must be told its own address with `publicUrl`, and
refuses to load without it:

```yaml
publicUrl: http://localhost:8080   # the origin your clients use

repos:
  internal-models: { protocol: huggingface }                  # hosted
  hf:              { upstream: huggingface }                  # proxy of huggingface.co
  models:          { members: [internal-models, hf] }         # virtual
```

## Downloading

Point the client at the repository and give it a token, the bootstrap token or any token
with read access:

```bash
export HF_ENDPOINT=http://localhost:8080/huggingface/models
export HF_TOKEN="$SINDRI_TOKEN"
```

Then use the clients as you would against the Hub:

```bash
hf download hf-internal-testing/tiny-random-bert
```

```python
from huggingface_hub import hf_hub_download, snapshot_download
from transformers import AutoConfig, AutoTokenizer
from datasets import load_dataset

hf_hub_download("hf-internal-testing/tiny-random-bert", "config.json")
snapshot_download("hf-internal-testing/tiny-random-bert")
AutoConfig.from_pretrained("hf-internal-testing/tiny-random-bert")
AutoTokenizer.from_pretrained("hf-internal-testing/tiny-random-bert")
load_dataset("nyu-mll/glue", "cola")
```

Models and datasets are separate namespaces in one repository, as on the Hub. A
revision is a branch, a tag, or a 40-character commit id. Sindri serves every file
itself, from `resolve`, over plain HTTP, and never redirects a client to a storage URL.
It speaks no Xet: downloads need no client setting, and `huggingface_hub` falls back to
ordinary HTTP on its own. Range requests are served, so an interrupted download resumes.

## A proxy of huggingface.co

A proxy repository fetches on a miss and keeps what it fetched. Revisions and file
listings come from the Hub, are re-rendered by Sindri from the few fields it uses, and are
cached: a commit id never changes, so it is cached for good, and a branch or tag name is
re-checked after the preset's `ttl`. A file is fetched once, checked, and then served from
the cache.

- **A cache miss is verified as it streams.** An LFS file must hash to the sha256 the Hub
  names, and a file in git to its git blob id, and both to the listed size. A file that
  does not is never cached, and the connection is cut so the client cannot take a bad
  file for a whole one. A miss streams without a `Content-Length`, which the cache's
  answers carry.
- **A request with `Range` that misses the cache** is passed through to the Hub, not
  verified and not cached, because a part of a file cannot be checked against a whole-file
  hash. Only a full download fills the cache.
- **Redirects.** The Hub sends large files to its CDN. A repository whose upstream is
  `huggingface.co` follows redirects to `huggingface.co`, `*.hf.co` and
  `*.huggingface.co` over HTTPS. A repository pointed at any other upstream, such as a
  mirror, follows redirects within that upstream only. The credential is sent only to the
  upstream's own origin, never to the CDN.

A proxy answers `refs` with `main` only, taken from the revision document, and lists none of
the upstream's tags. That is wrong for an upstream whose default branch has another name.

### Evicting and purging the cache

Cached files are evicted like those of the other proxies: the retention pass (SIN-73) removes a
commit's cached files together with the file listing that justified them once that entry is
older than the repository's `ttl` plus the stale allowance, and the garbage collector then
reclaims the bytes. The next read fetches the commit again. A branch or tag name, and the
gated, private and disabled flags of a repository, are re-checked on the `ttl`.

To purge content at once, for example a gated model cached while `allowGated` was on, delete
its cached files with the management API, one file at a time, escaping the slashes of the
package name and of a nested path:

```bash
curl -X DELETE -H "Authorization: Bearer $SINDRI_TOKEN" \
  "http://localhost:8080/api/v1/repositories/hf/packages/models%2Facme%2Fgemma/versions/$COMMIT/files/onnx%2Fmodel.onnx"
```

Cached files of a proxy are served only through `/huggingface`, where the gated, private and
disabled policy applies on every read: once `allowGated` is cleared, cached gated files are
refused at once even before they are purged. The files of a hosted commit cannot be deleted.

### Air-gapped use

An air-gapped site fills the cache from a connected Sindri, or points the proxy at an
internal mirror of the Hub: `upstream: { url: https://hub-mirror.internal, ttl: 24h }`
with `protocol: huggingface` on the repository. Files already in the cache are served
without contacting the upstream. A branch name past its `ttl` is re-checked, and if the
upstream is unreachable the cached answer is served instead.

### Gated and private models

A proxy refuses a repository the Hub marks gated or private: the client is told the
repository was not found. To fetch one, give the proxy a token and opt in **per
repository**:

```yaml
credentials:
  hf-read: { token: ${HF_READ_TOKEN} }

repos:
  hf:
    upstream: { preset: huggingface, credentials: hf-read, allowGated: true }
```

`allowGated` is the operator's decision, and it replaces each reader's. Sindri fetches
with your token and then serves the files to **everyone who can read that Sindri
repository**, whatever access or licence acceptance each of them has with Hugging Face.
Sindri does not check licence acceptance. Use a fine-grained, read-only token scoped to
the repositories it needs. Files already cached outlive the token: revoking it does not
remove them. `allowGated` is valid on a Hugging Face proxy only, and is refused
anywhere else.

## Hosted organisations and dependency confusion

A hosted repository that holds `acme/widget` claims the whole `acme/` organisation, across
models and datasets. In a virtual repository, a name in a claimed organisation is answered
by the hosted member or not at all: `acme/other` is `404`, and the proxy is never asked,
whatever the Hub holds under that name. This over-claims in the safe direction: an
unrelated organisation on the Hub that shares a short name with yours cannot be pulled
through the same virtual repository. Names compare in ASCII lowercase.

## Hosted repositories and lifecycle

A commit to a hosted repository is one subject, the set of its files' paths, sizes and
sha256 digests, and its id is the first 40 hex characters of that digest. Two uploads of
the same tree are the same commit. Lifecycle promotion moves a whole commit. A commit is
not scanned in this release, so a `scan` gate or a verifying `signature` gate on a stage
such a repository enters can never pass, and `sindri config check` refuses it; use
`approval`, evidence attached by other means, or the bare `signature` gate.

## What is not served yet

Uploads (`hf upload`, `create_repo`, `create_commit`, branches and tags), the Xet
transfer protocol, spaces, and pull-request refs. These answer `405` or `404` in the Hub's
error shape. Hosted upload is next; `huggingface_hub` 2.x with `hf_xet` will then need
`HF_HUB_DISABLE_XET=1` until Xet upload follows.

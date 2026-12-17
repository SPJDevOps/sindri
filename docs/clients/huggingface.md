# Using Sindri for Hugging Face models and datasets

<!-- commands checked by: scripts/huggingface-gate.sh -->
<!-- The gate also runs the two Python scripts below exactly as written (step 22; step 16 runs `hf:xet-cache-clear`). -->

Sindri serves the Hugging Face Hub's API at `/huggingface/{repo}/`, so that
`huggingface_hub`, `transformers` and `datasets` download from it by setting one
environment variable. It serves **downloads** from hosted, proxy and virtual repositories,
and **uploads** to hosted ones, over LFS or Xet. To serve models to vLLM with no internet access, see
[Serving models to vLLM from Sindri (air-gapped)](vllm.md).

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

The same from Python, as a script that runs on its own. `huggingface_hub` reads
`HF_ENDPOINT` once, **when it is imported**, and `transformers` and `datasets` import it, so
set the variables before the first import, or export them in the shell as above and drop
those lines:

<!-- hf:python-download -->
```python
import os

# Before any Hugging Face import: the endpoint is read once, at import time.
os.environ["HF_ENDPOINT"] = "http://localhost:8080/huggingface/models"
os.environ["HF_TOKEN"] = os.environ["SINDRI_TOKEN"]  # any token with read access

from datasets import load_dataset
from huggingface_hub import hf_hub_download, snapshot_download
from transformers import AutoConfig, AutoTokenizer

model = "hf-internal-testing/tiny-random-bert"
print(hf_hub_download(model, "config.json"))
print(snapshot_download(model))
print(AutoConfig.from_pretrained(model).model_type)
print(AutoTokenizer.from_pretrained(model).__class__.__name__)
print(load_dataset("nyu-mll/glue", "cola")["train"].num_rows)
```
<!-- /hf:python-download -->

Code that only uses `huggingface_hub` can pass the endpoint per call instead of through the
environment: `HfApi(endpoint=..., token=...)`, or `endpoint=` and `token=` on
`hf_hub_download` and `snapshot_download`. `transformers` and `datasets` have no such
argument, so they need the variable.

Models and datasets are separate namespaces in one repository, as on the Hub. A
revision is a branch, a tag, or a 40-character commit id. Sindri serves every file
itself, from `resolve`, over plain HTTP, and never redirects a client to a storage URL.
It speaks no Xet: downloads need no client setting, and `huggingface_hub` falls back to
ordinary HTTP on its own. Range requests are served, so an interrupted download resumes.

## Uploading

Upload goes to a **hosted** repository. A proxy and a virtual repository refuse it with
`405`. Point the client at the hosted repository itself, not at a virtual one that has it as
a member. No client setting is needed:

```bash
export HF_ENDPOINT=http://localhost:8080/huggingface/internal-models
export HF_TOKEN="$SINDRI_TOKEN"        # a token with write access to that repository

hf upload acme/widget ./model-dir
```

From Python, as a script that runs on its own. `HF_ENDPOINT` and `HF_TOKEN` are read at
import time, so they go before the import:

<!-- hf:python-upload -->
```python
import os

# Before importing huggingface_hub: these are read once, at import time.
os.environ["HF_ENDPOINT"] = "http://localhost:8080/huggingface/internal-models"
os.environ["HF_TOKEN"] = os.environ["SINDRI_TOKEN"]  # a token with write access

from huggingface_hub import HfApi

api = HfApi()
api.create_repo("acme/widget", exist_ok=True)
api.upload_folder(folder_path="./model-dir", repo_id="acme/widget")

# Commit on top of the commit you read, or fail with 412 if someone committed since.
head = api.repo_info("acme/widget").sha
api.upload_file(path_or_fileobj="weights.bin", path_in_repo="weights.bin",
                repo_id="acme/widget", parent_commit=head)
print(api.repo_info("acme/widget").sha)
```
<!-- /hf:python-upload -->

A repository id always has a namespace, `acme/widget`: Sindri answers `400` to a bare name.
`create_repo` is idempotent, and claims the id and its whole `acme/` organisation, so a proxy
member of a virtual repository never answers for `acme/anything` from then on (see below).
A model is the default; `repo_type="dataset"` makes a dataset. Spaces are not served.

`huggingface_hub` 0.36 uploads too, and negotiates Xet down to LFS by itself, so it needs no
variable. One thing fails there: an upload that changes nothing ("No files have been modified
since last commit") raises a `ValueError` about an unknown `repo_type` on the client, because that
version cannot read a repository URL on an endpoint with a path. Use 2.x for upload.

What happens on the wire, so you can read a failure:

1. `create_repo` and `preupload` decide, per file, whether it goes **inline** in the commit
   (under 10 MiB) or through **LFS** (10 MiB and up). Sindri decides by size alone and
   ignores `.gitattributes`; a commit enforces it again.
2. For each LFS file the client asks the batch endpoint for upload URLs. They are absolute
   URLs on `publicUrl`, signed for that one object, part and caller, and they carry no
   bearer token: the client does not send one to them. A file over 64 MiB is cut into
   parts when the client offers `multipart`, and parts may arrive in parallel.
3. Sindri hashes every byte as it arrives and refuses a body that is not the object the URL
   was signed for. Nothing is placed in the repository yet: the bytes are *staged* for you
   and this repository, for 24 hours.
4. The commit places them, and only if you uploaded them here or they are already placed in a
   repository you can read. A `parent_commit` that is not the branch's head is a `412`.

A file already placed in a repository you can read is not uploaded again: a second upload of the
same bytes, to this id or another, sends none of them. The same bytes in a repository you cannot
read are uploaded again, so an answer never tells you who else holds a file.

A commit's id is a hash of its tree, so uploading the same files again gives the same commit
and only moves the branch. Branches and tags (`create_branch`, `create_tag`, `delete_branch`,
`delete_tag`) work, and a name that looks like a commit id (40 or 64 hex characters) is refused.
Bounds: a commit body of 128 MiB, 100,000 operations, and inline files under 10 MiB.

### Large files

A file is streamed: Sindri holds a part, never the file, and an upload of several gibibytes
runs in constant memory. On S3 the staging parts are sized from the file, so there is no 80 GB
ceiling, and a committed object over 5 GiB is copied in parts. Signed URLs live an hour plus
the time to move the object at 1 MiB/s, up to a week, and expiry is checked when a request
starts, so a slow upload that began in time finishes. The measurements are in
[ADR 37](../adr/0037-hugging-face-protocol.md).

If the server is behind a proxy or load balancer, **exclude the query string of
`/huggingface/*/lfs/` from its access log**: a signed URL is a credential for as long as it
lives. Sindri never logs one.

### The signing key

Upload URLs are signed with a key kept in Postgres, so replicas share it, and nothing is
configured. The worker replaces it monthly. To replace it now, for example after a leak:

```bash
sindri huggingface rotate-signing-key --server http://localhost:8080
```

The old key keeps verifying for eight days, longer than any URL it signed can live, so no
upload in flight fails. Rotating twice quickly does not shorten that. If the key itself leaked,
that overlap is the problem: `--revoke-previous` deletes every earlier key at once, so the leaked
one stops verifying, and uploads in flight start again.

### Removing a repository id made by mistake

A commit is immutable, so none of its files can be deleted one at a time. A hosted
`openai/x` created by accident holds the whole `openai/` organisation, which blocks a proxy
from serving it. An administrator removes the id and then releases the claim:

```bash
curl -X DELETE -H "Authorization: Bearer $SINDRI_TOKEN" \
  "http://localhost:8080/api/v1/repositories/internal-models/huggingface/models%2Fopenai%2Fx"
curl -X DELETE -H "Authorization: Bearer $SINDRI_TOKEN" \
  "http://localhost:8080/api/v1/repositories/internal-models/claims/openai"
```

The first deletes the id's commits and refs and keeps the name; the history of ref moves stays.
The second releases the claim, here the organisation `openai`, and fails with `409` while
any id of it still holds a commit. A name with a slash, such as `models/openai/x`, releases
one package. The bytes are reclaimed by the garbage collector, like any other.

### The commit history

`HfApi().list_repo_commits("openai/x")` lists the commits of a branch, a tag or a commit id,
newest first, for a model or a dataset in a hosted repository. Each has its title, its
description, its date, and the caller who made it as the author. That is the token's or the
user's subject, and everyone who can read the repository sees it. Sindri keeps the first
4096 bytes of a title and description together.

- A commit id is computed from the files, so a revert gives the earlier commit's id again, and
  the id is then listed twice.
- A commit that changed no file is not listed.
- The history of a branch goes on into the branch it was created from.
- An id that was emptied, or whose repository was deleted, starts a new history when it is
  used again.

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
- **A download from the Hub that stalls picks up where it stopped.** If the Hub's CDN slows a
  connection to under 1 MiB/s for 30 seconds, goes silent, or drops it, Sindri opens a new
  connection and asks for the rest of the file with a range, up to eight times per file.
  The client streaming the file sees no break. The whole file is still verified before it
  is cached. Each reconnect is logged as `huggingface fill reconnecting`, with the file, the
  offset, and the reason. An upstream that is slow but keeps sending is never failed for
  being slow.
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

## Xet

`huggingface_hub` 1.x and 2.x upload with the Xet transfer protocol whenever `hf_xet` is
installed (1.33 and 2.6 are proven), which is its default, and Sindri serves it. Xet is a transfer format only. Sindri verifies
every hash the client sends, and stores each file whole, addressed by its sha256, exactly as
it stores a file uploaded over LFS. Downloads are plain HTTP either way, and Sindri speaks no
Xet on download.

`HF_HUB_DISABLE_XET=1` still works and forces LFS, if you want to rule Xet out. Older clients
negotiate for themselves: `huggingface_hub` 0.36 offers `xet` in its LFS batch request and uploads over LFS, because
Sindri answers `basic` or `multipart`.

The release gate runs real clients against Sindri: `huggingface_hub` 2.6.0 with `hf_xet`
1.8.0 (the current release at the time, 2026-12-08), `huggingface_hub` 1.33.0 with `hf_xet` 1.6.0, and `huggingface_hub` 0.36.2 over LFS.
Uploading 1 GiB over Xet peaks at about 62 MiB of server memory.

**`400 Bad Request` for `.../cas/v2/shards`.** The client reports only
`HTTP status client error (400 Bad Request)` for that URL, and not the reason the server
gave. This happens when the client reuses a local cache of an earlier upload that never
committed, and whose staged bytes on the server have since expired after 24 hours, or whose
file has been deleted. Remove the cache directories for that server and upload again. The
cache is `$HF_XET_CACHE` if set, else `$HF_HOME/xet`, else `$XDG_CACHE_HOME/huggingface/xet`,
else `~/.cache/huggingface/xet` (the order `hf_xet` uses). Each subdirectory is
named after the endpoint's first 16 characters, with every character that is not a letter or
digit replaced by `_`, then a hash, such as `http___localhost-<hash>`. This removes the
directories of every repository on the same Sindri server, which costs the client only its
deduplication cache for that server:

<!-- hf:xet-cache-clear -->
```bash
if [ -n "${HF_XET_CACHE-}" ]; then CACHE="$HF_XET_CACHE"
elif [ -n "${HF_HOME-}" ]; then CACHE="$HF_HOME/xet"
elif [ -n "${XDG_CACHE_HOME-}" ]; then CACHE="$XDG_CACHE_HOME/huggingface/xet"
else CACHE="$HOME/.cache/huggingface/xet"; fi
PREFIX="$(printf '%s' "${HF_ENDPOINT:?set HF_ENDPOINT to the endpoint of the repository}" | cut -c1-16 | tr -c '[:alnum:]\n' '_')"
find "$CACHE" -mindepth 1 -maxdepth 1 -type d -name "$PREFIX-*" -print -exec rm -rf {} +
```
<!-- /hf:xet-cache-clear -->

Keep the client's clock in sync with the server: Xet write tokens live for 30 minutes, and a
client whose clock is further out than that sends a token the server has already expired.

## What is not served yet

Spaces, and pull-request refs (`create_pr`). They answer `405`, `400` or `404` in the Hub's
error shape.

The commit history of a proxied id. `list_repo_commits` works for what you upload; through a
proxy repository, or a virtual one whose hosted members do not have the id, it answers `404`.

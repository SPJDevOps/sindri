# 37. Hugging Face as the fourth protocol: Hub routes, one commit per subject, Xet as an upload transfer only

- **Status:** Accepted (as of merge, 2026-12-03)
- **Date:** 2026-12-03
- **Relates to:** [ADR 5](0005-configuration-as-code.md),
  [ADR 8](0008-staged-uploads-belong-to-the-blobstore.md),
  [ADR 14](0014-proxy-cache-and-virtual-resolution.md),
  [ADR 16](0016-lifecycle-gates-and-evidence-in-v1.md),
  [ADR 18](0018-authentication-and-rbac-in-v1.md),
  [ADR 19](0019-garbage-collection-roots-write-intent-and-sweep.md),
  [ADR 24](0024-npm-packument-and-dist-tags.md),
  [ADR 27](0027-upstream-credentials-may-be-a-bearer-token.md),
  [ADR 29](0029-what-a-scan-covers.md),
  [ADR 30](0030-severity-gate.md),
  [ADR 36](0036-signature-verification.md), roadmap M15 (SIN-129)

## Context

Hugging Face is the fourth adapter, and the first whose unit of distribution is not a
package version. A model or dataset is a git repository: a tree of files, many of them
gigabytes, addressed by a 40-hex commit id, with branches and tags that move. The Hub
serves it over its own HTTP API, reached by setting `HF_ENDPOINT`. Sindri needs the download
side for models and datasets (hosted, proxy of huggingface.co, and virtual), and the upload
side through `huggingface_hub` for hosted repositories. The upload is built in a later PR;
this ADR decides it so the schema and routes do not have to change twice.

Everything below that says "observed" comes from a client spike on 2026-12-03, not from the
documentation. A logging reverse proxy under `/huggingface/spike` forwarded to
huggingface.co, and these clients ran through it: `huggingface_hub` 2.5.0 (Python 3.13.18,
with `hf-xet` 1.8.0), `transformers` 5.25.1, `datasets` 5.2.0, and for comparison
`huggingface_hub` 0.36.0. Models were `hf-internal-testing/tiny-random-bert`
(commit `f171d7baecaf37b5da5a3616d8833b9969753535`, 11 tree entries, the largest 26 MB) and,
for datasets, `nyu-mll/glue` (`cola/*.parquet`). The upload side was read from the
installed source, and its payloads were then confirmed against a stub that implements only
what the source says, including a CAS stub for Xet (no Hub account was used, nothing was
uploaded anywhere). Statements marked "source" were read from the client code and not
exercised; the others were observed in the logs.

### What the spike found

**A path-prefixed endpoint works.** Every scenario passed with
`HF_ENDPOINT=http://127.0.0.1:<port>/huggingface/spike`: `hf_hub_download`,
`snapshot_download`, `AutoConfig` and `AutoTokenizer.from_pretrained`, `load_dataset`,
`HfApi().model_info`, `list_repo_tree`, `dataset_info`. The client appends `/api/...` and
`/{id}/resolve/...` to whatever it is given.

**Endpoints, and the revision forms they carry.**

| Client call | Requests (relative to the endpoint) |
|---|---|
| `hf_hub_download(id, f)` | `HEAD /{id}/resolve/main/{f}`, then `GET` of the same file. `revision` may be a branch (`main`), a tag, or a 40-hex commit. |
| `snapshot_download(id)` | `GET /api/models/{id}/revision/main`, `GET /api/models/{id}/tree/{commit}?recursive=true&expand=false`, then `HEAD` and `GET` of `/{id}/resolve/{commit}/{f}` per file. |
| `AutoConfig` / `AutoTokenizer` | `GET /api/models/{id}` (no revision), `GET /api/models/{id}/tree/main?recursive=true&expand=false`, `GET /api/models/{id}/tree/main/additional_chat_templates?recursive=false&expand=false` (404), `HEAD /{id}/resolve/{commit}/{f}`, including 404s for `added_tokens.json` and `chat_template.jinja`. |
| `load_dataset(id)` | `HEAD /datasets/{id}/resolve/main/README.md`, `GET /api/datasets/{id}/revision/{commit}`, `GET /api/datasets/{id}/tree/{commit}[/{dir}]?recursive=false&expand=false` per directory, `HEAD /datasets/{id}/resolve/{commit}/{f}` (404 for `glue.py`, `.huggingface.yaml`, `dataset_infos.json`), then the data files. |
| `HfApi().model_info`, `dataset_info` | `GET /api/models/{id}`, `GET /api/datasets/{id}` |
| `list_repo_tree` | `GET /api/models/{id}/tree/main?recursive={true,false}&expand=false` |
| token check | `GET /api/whoami-v2` (`hf auth login`, `HfApi().whoami()`) |

Read from the source only, not exercised: `GET /api/{type}s/{id}/refs` (`list_repo_refs`),
`POST /api/{type}s/{id}/paths-info/{rev}` (`file_exists`, `get_paths_info`, `HfFileSystem`),
`/branch/{name}` and `/tag/{rev}` (`hf_api.py:7035`, `:7171`). All of these are from
source, not exercised by the spike. A revision is URL-quoted
with `safe=''` (`hf_api.py:3221`), so `refs/heads/dev` travels as `refs%2Fheads%2Fdev` in
every path; the commit POST in the upload run shows it.

**Headers the client requires.** Taken away one at a time from a pass-through of the real
Hub (the `nocommit`, `noetag`, `nolinkedetag` and `nolinkedsize` runs):

| Missing | Result |
|---|---|
| `X-Repo-Commit` on `resolve` | Every download fails: `Response from ... is missing the 'X-Repo-Commit' header, so it does not seem to be served by a Hugging Face Hub endpoint` (`file_download.py`, `_get_metadata_or_catch_error`) |
| `ETag` only (`noetag`; `X-Linked-ETag` kept) | Plain files fail with `Distant resource does not have an ETag, we won't be able to reliably ensure reproducibility`, because the final 200 after the relative redirect carries `ETag` only; LFS files work, the 302 carries `X-Linked-ETag` |
| `X-Linked-ETag` only (`nolinkedetag`; `ETag` kept) | Plain files work; LFS files fail the same way, because the CDN redirect carries no `ETag` |
| both | Not tested. The source raises the same error when neither is present (`file_download.py:1816`) |
| `X-Linked-Size` | Works; size comes from `Content-Length` |
| `X-Error-Code` on a 404 | Not tested absent, but it is the only thing the client reads: `hf_raise_for_status` branches on the header, never on the body (`utils/_http.py`) |

The Hub's own HEAD answer, from the log, for a file in git:

```
HEAD /hf-internal-testing/tiny-random-bert/resolve/main/config.json -> 307
  Location: /api/resolve-cache/models/hf-internal-testing/tiny-random-bert/f171d7baecaf37b5da5a3616d8833b9969753535/config.json?...&etag=%2222ffb3...%22
  X-Repo-Commit: f171d7baecaf37b5da5a3616d8833b9969753535
  X-Linked-ETag: "22ffb3454131a71d4144340befb799c66ad0c670"      (git blob sha1)
  X-Linked-Size: 548
  Accept-Ranges: bytes
```

and for an LFS file in a dataset:

```
HEAD /datasets/nyu-mll/glue/resolve/bcdcba79.../cola/train-00000-of-00001.parquet -> 302
  Location: https://us.aws.cdn.hf.co/xet-bridge-us/621ffdd2.../5666ee9e...?X-Xet-Cas-Uid=public&Expires=...&Signature=...
  X-Repo-Commit: bcdcba79d07bc864c1c254ccfcedcce55bcc9a8c
  X-Linked-ETag: "2e7538afa2000e63f5343f16a758d75c452661a384208399d2035cd2fce45c33"   (sha256)
  X-Linked-Size: 251124
  X-Xet-Hash: 5666ee9e53ee01e3b30ca5195b5f2e44e15f463ef13b09d8441cefdf9412abcd
  Link: <https://huggingface.co/api/datasets/nyu-mll/glue/xet-read-token/bcdcba79...>; rel="xet-auth",
        <https://cas-server.xethub.hf.co/v1/reconstructions/5666ee9e...>; rel="xet-reconstruction-info"
```

The metadata is on the redirect itself. The client does not follow a redirect off the Hub:
`_httpx2_follow_hub_redirects_with_backoff` stops at the first hop that leaves the Hub's
origins and reads the headers from it (`utils/_http.py:736`), and it drops `Authorization`
before fetching a CDN URL (source: `file_download.py:1837`, `headers.pop("authorization", None)`;
the spike's proxy followed the CDN hop itself, so the log cannot show it).

**Redirect hosts.** Two kinds. For files in git, a same-origin, root-relative 307 to
`/api/resolve-cache/{models|datasets}/{id}/{commit}/{path}?...&etag="<oid>"`, which then
answers 200. For LFS and Xet files, a 302 to `us.aws.cdn.hf.co` (path `/xet-bridge-us/...`),
the only CDN host seen in any LFS or Xet redirect. `cas-bridge.xethub.hf.co` and
`cdn-lfs*.huggingface.co`/`cdn-lfs*.hf.co`, which earlier Hub versions used, were not seen
and are listed in decision 5 only as a pattern. Xet's own services, `cas-server.xethub.hf.co`,
appear in `Link` and `X-Xet-Cas-Url`, never as a redirect.

**A root-relative redirect does not survive a path prefix.** The first run failed on every
download. The client resolves `Location: /api/resolve-cache/...` with `urljoin`, which
throws away `/huggingface/spike`, so the request went to the proxy's root and got a 404.
The spike's proxy had to prepend the prefix to such a `Location`. Sindri serving files
itself must therefore never emit a root-relative redirect, and a Sindri proxy must resolve
one against the upstream, not the client.

**Xet is optional for downloads, but stripping headers is not enough.** In `strip` mode
the proxy removed `X-Xet-*` and the `Link` header with `rel="xet-*"` from every response.
`hf_hub_download` of an LFS file and `load_dataset` still passed, over plain HTTP from the
CDN URL. `snapshot_download` failed: `ValueError: Xet headers have not been correctly set by
the server.`, raised from the `xet-read-token` response (`utils/_xet.py:181`), because 2.5.0
decides to use Xet from the **tree** as well: an entry with `xetHash` makes the client skip
the per-file HEAD and ask for a token (`file_download.py:1914`, `RepoFile.xet_hash` at
`hf_api.py:721`). With the `xetHash` keys also removed from the tree JSON (`nobody,strip`),
every scenario passed with `huggingface_hub` 2.5.0 and 0.36.0. Left alone, the pass-through
sends `pytorch_model.bin`, `tf_model.h5` and `onnx/model.onnx` through `cas-server.xethub.hf.co`
and the proxy never sees a request for them. On the client side
`HF_HUB_DISABLE_XET=1` (`constants.py:346`, `is_xet_available()`) turns it off, and the run
with it set downloaded the same three files through the endpoint (`GET ... -> 302 -> CDN`).

**A commit id need not be 40 hex for a download to work, but only 40 hex is immutable.**
A proxy that rewrote the commit to a different value everywhere (`commit12`, `commit40`,
`commit64`) passed `hf_hub_download`, `snapshot_download`, `transformers` and `model_info`
in all three forms. The difference is in the client's cache. `REGEX_COMMIT_HASH =
re.compile(r"[0-9a-f]{40}")` (`file_download.py:82`) is used with `fullmatch` to decide that a
revision is a commit and therefore needs no network (`file_download.py:1101`, `:1147`,
`:1345`, `_snapshot_download.py:270`). Asking again for a pinned revision:

| Commit as presented | Requests on the second `hf_hub_download` and `snapshot_download` of it |
|---|---|
| 40 hex | none |
| 64 hex | 1 `HEAD` and its redirect for the file; for the snapshot 1 `GET /api/models/{id}`, 10 `HEAD`s, 7 `HEAD`s on the redirect |
| 12 hex | the same as 64 hex |

A non-40-hex id is treated as a branch name: always revalidated, and never usable offline
by its id.

**Resume is `Range`, and it works differently by version.** With the proxy serving the
file itself (following the CDN redirect, as Sindri will) and cutting the body at 15 MB:
2.5.0 retried inside the process with `Range: bytes=10485760-` and got `206`,
`Content-Range: bytes 10485760-26654535/26654536`. It reads the body in 10 MiB blocks
(`DOWNLOAD_CHUNK_SIZE`), so a cut before the first block resumes from 0. Given a
pre-created `<etag>.incomplete` of 3,000,000 bytes, **2.5.0 ignored it** and fetched the
whole file with no `Range` (observed). The source says why: it writes to a per-process
temporary name and deletes it on failure (`file_download.py:2021`). `huggingface_hub` 0.36.0 with the same file sent
`Range: bytes=3000000-` and got `206`, `Content-Range: bytes 3000000-26654535/26654536`.
A server must answer `Range` with `206` and a correct `Content-Range`; if it ignores it and
sends `200`, 2.5.0 rewinds and starts over (`file_download.py:406`).

**The token goes to the custom endpoint, on every call, and stops there.** With `HF_TOKEN`
set, the log shows `Authorization: Bearer <redacted>` on `GET /api/models/...`, `HEAD` and
`GET` of `resolve`, and `GET /api/whoami-v2`. That it is not sent on to the CDN is from the
source above. `build_hf_headers` refuses only a token that starts with `api_org`
(`utils/_headers.py:48`), so a Sindri OIDC access token or machine token is sent as given.

**Errors are read from headers.** The Hub answers `resolve` errors as `text/plain` with
`X-Error-Code` (`EntryNotFound`, `RevisionNotFound`) and `X-Error-Message`, API errors as
`{"error": "..."}` with the same headers, and an unknown or private repository as **401**
`Invalid username or password.` with no `X-Error-Code` at all. The client treats a 401
whose `X-Error-Message` is `Invalid credentials in Authorization header` as a bad token,
not as a missing repository (`utils/_http.py`). `hf_raise_for_status` maps
`RevisionNotFound`, `EntryNotFound`, `GatedRepo` and `RepoNotFound` from `X-Error-Code`, and
also treats a 401 on a `/api/{type}s/{id}` URL as repository-not-found. A 404 on `resolve`
carries `X-Repo-Commit`, which the client uses to cache the absence (`.no_exist`).

**Upload, from the source and confirmed against the stub.** One `create_commit` is:

1. `POST /api/repos/create`, JSON `{"name", "organization", "type"?: "dataset", "visibility"?}`;
   answer `{"url": "<endpoint>/{prefix}{id}"}` (`hf_api.py:4593`). A `409` with
   `exist_ok=True` is tolerated.
2. `POST /api/{type}s/{id}/preupload/{rev}`, `{"files": [{"path", "sample": <base64 of the
   first 512 bytes>, "size"}]}` (`_commit_api.py:703`). The answer is
   `{"files": [{"path", "uploadMode": "lfs" | "regular", "shouldIgnore": bool, "oid"?}]}`. The
   server decides; the client overrides a zero-byte file to `regular`. `oid`, if present and
   equal to the client's git blob sha1, makes the client skip the file.
3. For each `lfs` file, `POST /{prefix}{id}.git/info/lfs/objects/batch` (outside `/api`),
   `Content-Type: application/vnd.git-lfs+json`,
   `{"operation": "upload", "transfers": [...], "objects": [{"oid": <sha256>, "size"}],
   "hash_algo": "sha256", "ref": {"name": <rev>}}` (`lfs.py:133`). 2.5.0 sends
   `["basic", "multipart"]`; 0.36.0 adds `"xet"` when `hf_xet` is installed. The answer lists
   per object `actions.upload {href, header}` and optional `actions.verify {href, header}`;
   an object with no `actions` is "already present". With no `header.chunk_size` the client
   makes **one `PUT` of the whole file to `href`**. With `header.chunk_size` it needs one URL
   per part under the keys `"00001"`, `"00002"`, ..., exactly `ceil(size/chunk_size)` of them,
   `PUT`s each slice, takes each response's `ETag`, and `POST`s
   `{"oid", "parts": [{"partNumber", "etag"}]}` to `href` (`lfs.py` `_upload_multi_part`). It
   then `POST`s `{"oid", "size"}` to the verify `href`. The stub confirmed 7 parts of
   1,048,576 bytes (the last 708,544) for a 7,000,000-byte file.
4. `POST /api/{type}s/{id}/commit/{rev}`, `Content-Type: application/x-ndjson`, one JSON
   object per line: `{"key": "header", "value": {"summary", "description", "parentCommit"?}}`,
   then `{"key": "file", "value": {"path", "content": <base64>, "encoding": "base64"}}` for
   `regular`, `{"key": "lfsFile", "value": {"path", "algo": "sha256", "oid", "size"}}` for
   `lfs`, `{"key": "deletedFile", "value": {"path"}}`, `{"key": "deletedFolder", "value":
   {"path": "dir/"}}`; `copy` operations arrive as `file` or `lfsFile` lines
   (`_commit_api.py:909`). The answer is read as `commitUrl` and `commitOid`, plus
   `pullRequestUrl` when `create_pr`; nothing else is read (`_commit_api.py:1013`).

**The upload and part `PUT`s and the completion `POST` carry no `Authorization`.** The log
shows `{}` for those requests, and only the verify `POST` and the commit carry the bearer
token. The client calls `http_backoff("PUT", href, data=...)` and ignores `actions.upload.header`
for a single-part upload (`lfs.py` `_upload_single_part`). The URLs must therefore carry their
own credential. From the source, part URLs are used verbatim (`lfs.py`
`_upload_parts_iteratively`), and `fix_hf_endpoint_in_url` (`utils/_http.py:814`) only swaps
the Hub's own default host in the single-file `href` and the completion `href`, so a relative
URL would not work; this was not exercised.

**How the client chooses Xet for upload, and whether it falls back.** There is no server
signal in 2.5.0. `_upload_files` goes straight to `_upload_xet_files` whenever `hf_xet` is
installed and `HF_HUB_DISABLE_XET` is unset, and the LFS batch call is not made at all
(`_commit_api.py:396`). Against a server that does not implement
`GET /api/{type}s/{id}/xet-write-token/{rev}`, the stub saw that request and the client
failed: `ConnectionError: ... 404 Not Found ... xet-write-token/main`, for every file of
`lfs` mode, with no fallback. With `HF_HUB_DISABLE_XET=1` the same run succeeded, using the
flow above. 0.36.0 does negotiate: it offers `xet` in `transfers`, and falls back to
`basic` or `multipart` when the batch answer's `transfer` is not `xet`.

**Other observations.** The first request of an upload run was an unauthenticated
`GET /api/agent-harnesses` (a 404 in the stub, harmless; Sindri answers 404 there too, and the
route walk treats it as an unknown route). `whoami-v2` is read for `name`, `type` and `orgs`.
Repository ids are ASCII `[A-Za-z0-9_.-]` in the client's own validator
(`utils/_validators.py`).

**Xet, from the specification and from `hf_xet` 1.8.0.** The Xet protocol specification
(<https://huggingface.co/docs/xet>, version 1.1.0) defines the upload as follows. Chunk each
file with gearhash content-defined chunking (about 64 KiB, 8 KiB to 128 KiB) and hash each chunk
with BLAKE3 keyed by `DATA_KEY`. Group up to 8192 chunks (about 64 MiB) into a **xorb**. A xorb's
hash is the root of a Merkle tree over its chunk hashes: internal nodes are BLAKE3 keyed by
`INTERNAL_NODE_KEY` over lines `"{hash} : {size}\n"`, in groups of 3 to 9 children cut where a
child hash is divisible by 4 (`aggregated_hashes.rs` in xet-core). A **file hash** is the root of
the same tree re-hashed with an all-zero key. Upload each xorb with
`POST /v1/xorbs/default/{xorb_hash}`, then a **shard**: a binary list of file reconstructions
(terms: xorb hash plus chunk range), each term with a verification hash (BLAKE3 keyed by
`VERIFICATION_KEY` over the concatenated raw chunk hashes of the range) and, for git
repositories, the file's sha256 in a metadata extension. The shard goes to `POST /v1/shards`, or
to the streaming `POST /v2/shards`, which answers newline-delimited JSON whose terminal event is
`result` or `error`. Every xorb a shard names must exist first. A xorb chunk is an 8-byte header
(version 0, 3-byte compressed size, compression type, 3-byte uncompressed size) and data stored
as is (type 0), as an LZ4 **frame** (type 1), or as 4-way byte-grouped data in an LZ4 frame
(type 2). Authentication is a Bearer token from the Hub's
`GET /api/{type}s/{id}/xet-write-token/{rev}`, scoped to one repository and ref, with the CAS
base URL; a `read` token cannot write. The global deduplication query,
`GET /v1/chunks/{prefix}/{chunk_hash}`, answers `404` for an unknown chunk. A hash in an API path
is the 32 bytes with each 8-byte group byte-reversed, in lowercase hex.

Observed with `huggingface_hub` 2.5.0 and `hf_xet` 1.8.0 against a CAS stub that accepted
everything: after `POST .../preupload/main` the client calls
`GET /api/models/{id}/xet-write-token/main`. The Hub answers with a JSON body and also the headers
`X-Xet-Cas-Url`, `X-Xet-Access-Token` and `X-Xet-Token-Expiration`, and `utils/_xet.py:83` reads the
**headers**. Then, per file, with `Authorization: Bearer <that token>` on every call to the CAS URL:

```
GET  <cas>/v1/chunks/default/{chunk_hash}      -> 404 accepted (the spec names the prefix default-merkledb)
POST <cas>/v1/xorb-grants/default/{xorb_hash}  -> 404 accepted (falls back to POST <cas>/v1/xorbs/...)
POST <cas>/v1/xorbs/default/{xorb_hash}        2,000,000 bytes -> 29 chunks, Content-Length 2000232, no footer
POST <cas>/v2/shards                           -> 404 accepted (falls back); a 200 ndjson `result` was accepted too
POST <cas>/v1/shards                           shard without footer (footer_size 0)
POST <endpoint root>/v1/telemetry              -> 404 accepted (outside the /huggingface/{repo} prefix)
POST /api/models/acme/widget/commit/main       lfsFile oid = the file's sha256, with its size
```

The shard in that log has header tag
`48465265706f4d6574614461746100556967456a7b815783a5bdd95ccdd14aa9`, version 2, and a file entry
with flags `0xc0000000` (verification entries and the sha256 extension), one verification entry
per term. The sha256 is stored **with each 8-byte group byte-reversed**: reversing it reproduces
the `lfsFile` oid for all three files uploaded. Xorb chunks were type 0 for random data, type 1
for repeated text and type 2 for float32 data. A repetitive file produced three terms over
overlapping ranges of one xorb, so a rebuild must follow terms in order and not assume one run.
`hf_xet` has settings named `HF_XET_CLIENT_SHARD_API_VERSION`,
`HF_XET_CLIENT_LEGACY_DIRECT_XORB_UPLOAD` and
`HF_XET_DEDUPLICATION_GLOBAL_DEDUP_QUERY_ENABLED` (strings in the binary), so a client can be steered
away from v2 shards, grants and the dedup query if a deployment needs it.

## Decision

**Delivery.** M15 ships in two steps. **v1.10.0** carries the download side (hosted, proxy and
virtual), hosted upload over **LFS** (decisions 1 to 3 and 5 to 14), and the documented
`HF_HUB_DISABLE_XET=1` for 2.x clients. **Xet upload follows in its own PR, as v1.11.0, before high availability**
(decision 4); until then a 2.x client with `hf_xet` installed cannot upload to Sindri without
that variable. Nothing in v1.10.0 depends on Xet.

1. **Routes.** The adapter is mounted at `/huggingface/{repo}`; a client sets
   `HF_ENDPOINT=<publicUrl>/huggingface/<repo>`. `{repo}` is a single path segment, because
   a repository name with slashes (ADR 14, `team/internal`) would be ambiguous against the
   `{org}/{name}` that follows it. The adapter serves:

   | Method | Path under `/huggingface/{repo}` | For |
   |---|---|---|
   | GET, HEAD | `/{id}/resolve/{rev}/{path...}` | file bytes, models |
   | GET, HEAD | `/datasets/{id}/resolve/{rev}/{path...}` | file bytes, datasets |
   | GET | `/api/models/{id}`, `/api/datasets/{id}` | repo info (`sha`, `siblings`), head of `main` |
   | GET | `/api/{type}s/{id}/revision/{rev}` | repo info at a revision |
   | GET | `/api/{type}s/{id}/tree/{rev}[/{path...}]` | listing; `recursive`, `expand` query |
   | GET | `/api/whoami-v2` | `hf auth login`, `whoami` |
   | POST | `/api/{type}s/{id}/paths-info/{rev}` | `file_exists`, `HfFileSystem` (source) |
   | GET | `/api/{type}s/{id}/refs` | branches and tags (source) |
   | GET | `/api/{type}s/{id}/commits/{rev}` | `list_repo_commits`, hosted ids only (amended 2026-12-17) |
   | POST, DELETE | `/api/{type}s/{id}/branch/{name}`, `/tag/{rev}` | refs (source) |
   | POST | `/api/repos/create` | hosted upload |
   | POST | `/api/{type}s/{id}/preupload/{rev}` | hosted upload |
   | POST | `/{prefix}{id}.git/info/lfs/objects/batch` | hosted upload; `prefix` is `datasets/` or empty |
   | PUT, POST | signed URLs under `/huggingface/{repo}/lfs/...` | hosted upload: file, part, completion; verify uses the bearer token |
   | POST | `/api/{type}s/{id}/commit/{rev}` | hosted upload |
   | GET | `/api/{type}s/{id}/xet-write-token/{rev}`, and `/cas/v1/...`, `/cas/v2/shards` | Xet upload (decision 4, amended 2026-12-07) |

   The routes marked "source" were read from the client, not exercised by the spike; the read
   PR verifies them against the real clients before they are called done. Spaces, `create_pr`,
   pull-request refs (`refs/pr/N`), `xet-read-token` and everything else answer 404 with
   `X-Error-Code: EntryNotFound` (an unknown route) or 400 (`create_pr`). Write routes are
   refused with 405 on a proxy repository and on a virtual one: only a hosted repository
   accepts an upload. `POST /v1/telemetry` at the endpoint root is outside the prefix and
   answers 404; `hf_xet` ignores it.

   The path is **parsed by hand from the escaped form**, as `internal/proto/npm/route.go` does,
   not by `chi` patterns: an id holds `/`, a revision is one escaped segment
   (`refs%2Fheads%2Fdev`) that a decoded path would split, and a file path holds `/` too. The
   rules: the first segment selects the family: `api` (the API routes), `lfs` (signed upload
   URLs), `cas` (the Xet CAS routes), or `datasets`, after which the id and the same
   rules follow; otherwise the id is one or two segments ending where the next segment is
   `resolve`, or where the next segment is `{name}.git` and `info/lfs/...` follows (the
   batch route, `{id}.git/info/lfs/objects/batch`, and `datasets/{id}.git/...` for
   datasets). A repository id is ASCII
   `[A-Za-z0-9_.-]`, validated like `huggingface_hub`'s own (`utils/_validators.py`: at most 96
   characters per part, optional namespace, no `--` or `..`, no leading or trailing `-` or `.`),
   and may not end in `.git` or have a segment named `resolve`, `api`, `datasets`, `tree`,
   `blob`, `raw`, `commit`, `lfs`, `cas`, which the parser splits on. A single-segment id
   (`gpt2`, `bert-base-uncased`) is valid for **proxy reads only**: the Hub still serves those,
   but `RepoUrl` in `create_repo` and `CommitInfo` rejects an id without a namespace, so a
   hosted repository always has one (decision 2).

   *Rejected:* a `chi` router with `{org}/{name}` patterns (cannot tell `resolve` the keyword
   from `resolve` the name, and decodes `%2F`); longest-prefix repository matching as for OCI
   (ADR 14), because a Hub id could then name either a repository or a model, which is a
   name-claim hazard; a delimiter segment like npm's `-` (the client would need
   `HF_ENDPOINT=.../huggingface/{repo}/-`, which no documentation tells anyone to set).

2. **Names.** A package's name is `models/<org>/<name>` or `datasets/<org>/<name>`, so models and
   datasets are separate namespaces in one repository, as on the Hub. A proxy may also hold
   `models/<name>` for a root-level model. `normalized_name` is the ASCII-lowercase of that string,
   not PEP 503 folding: `NormalizeName` folds `-`, `_` and `.` together for every protocol except
   npm, which would merge `acme/my_model` and `acme/my-model`, two Hub repos. `display_name`
   keeps the case as written. A hosted id is accepted in any case and claims in lowercase, as npm
   does, so `Acme/X` upstream cannot slip past a hosted `acme/x`. Hosted repositories do not
   retire names (`retiresNames` stays false): a commit is content-addressed, so deleting and
   re-uploading a tree restores the same id, and a tombstone would only get in the way.

3. **The subject is one commit.** (Decided by the user on 2026-12-03.)
   - A hosted commit is a **canonical JSON manifest** of every file's `(path, size, sha256)`,
     stored in `cas`. The canonical form is RFC 8785 (JCS): UTF-8, no whitespace, object keys
     sorted, no HTML escaping, integers as written, `files` sorted by `path` in byte order,
     `{"files":[{"path":"config.json","sha256":"<64 hex>","size":548},...],"version":1}`.
     The subject digest is the sha256 of those bytes, kind `hf-commit`. The manifest holds the
     tree only: no parent, message or author, so two uploads of the same tree are the same
     commit and the same subject, as two uploads of the same wheel are. Messages, parents and
     authors are history, kept in `hf_ref_events`, and are not identity. **A golden-digest test**
     pins the bytes: a fixed three-file tree, with a path that needs JSON escaping and one
     with non-ASCII, must hash to a digest written into the test.
   - **The commit id clients see is the first 40 hex characters of that digest.** The spike
     shows why 40: `huggingface_hub` uses `[0-9a-f]{40}` to decide a revision is immutable, and
     with any other length a pinned revision is revalidated on every call and
     `snapshot_download` re-lists and re-heads the whole tree each time. Every download still
     works at 12 or 64 hex, so this is a choice for cache behaviour, not a protocol requirement.
     **Collisions:** the prefix keeps 160 bits of a sha256, so two different trees with one id
     need about 2^80 work, git's own security level. An id is looked up inside one package
     (`UNIQUE (package_id, version)`). The full 64-hex digest is the identity for promotion,
     evidence, the ledger and the UI; the 40-hex form is an alias derived from it.
   - **A commit whose tree already exists reuses it.** If the new tree's 64-hex digest equals an
     existing `versions` row's manifest digest in this package, no row is written and the branch
     only moves (an event is still recorded). A **409** is returned only when the 40-hex prefix
     matches an existing version whose 64-hex digest differs. Approvals follow the tree: the
     ledger is keyed by the 64-hex digest, so a re-upload of an approved tree is already approved.
   - **A proxied commit keeps the upstream sha1** as its `versions.version`, validated as 40 hex
     when it is read from `X-Repo-Commit` or a document. A proxy cache creates **no subject**
     (ADR 16), as for npm. Its listing and file index come from the upstream's `revision` and
     `tree` documents, cached in `remote_cache`.
   - **Refs are mutable pointers** in `hf_refs`, and **every move is an event** in the
     append-only `hf_ref_events`, modelled on `dist_tags` and `dist_tag_events` (migration
     00008). A repository has `main` from the first commit. Ref names: `refs/heads/X` and
     `refs/tags/X` are canonicalised to `X` with a kind, and a plain `X` names that ref;
     a name is valid by the rules of `git check-ref-format` (no `..`, no control character,
     none of space `~^:?*[\`, no `@{`, not `@`, no leading, trailing or doubled `/`, no
     component starting with `.` or ending with `.lock`, not ending in `.`), and **a name that
     fully matches 40 or 64 hex is refused**, because the client would take it for a commit.
     A name is either a branch or a tag in a repository (the primary key is
     `(package_id, ref)`), so creating a tag where a branch of that name exists is a 409.
   - A commit to a branch computes the new tree from the branch's current tree plus the
     operations in the ndjson body. `parentCommit`, when present, must equal the branch's
     current 40-hex id or the commit is refused with `412` (the Hub's behaviour as the client
     documents it; not exercised in the spike). A commit to a tag or to a commit id is a 400.
   - **A hosted commit is a `versions` row** (version = the 40-hex id) **with one `files` row
     per path** (`filename` is the path, `/` included; `metadata` holds the git blob oid and
     whether the file is LFS). Every commit repeats the unchanged files' rows. Those rows are
     the placement (I2) and the GC roots (ADR 19), as for a PyPI file, so a `resolve` is
     `ref -> commit -> files row -> blob`, with the placement check first. The manifest blob
     is rooted by a nullable `versions.manifest_digest` (migration 00023) that the GC root
     query reads, because an unpromoted commit has no ledger history to keep it alive.
     **The manifest is a pure function of the commit's `files` rows**, so it is created
     again, byte for byte, on a revision read that finds it missing or unrecorded (see the
     amendments for what a rollback does).
   - **Lifecycle promotion moves a whole commit** (I3): the ledger is keyed by the 64-hex digest,
     a promotion into a stage is one event for the commit, and there is no per-file promotion.
     Only hosted repositories promote (I4).
   - **Unreachable commits are kept.** v1.10 has no commit deletion and no reclaim of commits
     that no ref points to and that were never promoted; their `files` rows pin their blobs. A
     retention policy for them is later work.

   *Rejected:* one subject per file (a model is a set of files that only mean something
   together, and per-file approval would let `config.json` and `model.safetensors` come from
   different reviews); a git-compatible sha1 commit object (it needs Sindri to hash tree and
   commit objects to match git, and is still not what is approved); a commit id of the full 64
   hex (works, but loses the immutability the client gives only to 40); a random commit id (the
   same tree uploaded twice would be two subjects, and an id would say nothing about content);
   one `files` row per path across commits (breaks `UNIQUE (version_id, filename)` and "a files
   row is a placement").

4. **Xet: not spoken for download, spoken for upload as a transfer format, with files stored
   whole.** (Decided by the user on 2026-12-03.) LFS stays.
   - **Download.** Sindri speaks no Xet. Its responses carry no `X-Xet-*` header and no
     `Link: rel="xet-*"`, its tree and `revision` JSON carry no `xetHash`, and it serves no
     `xet-read-token`. The spike shows downloads work over plain HTTP with `huggingface_hub`
     2.5.0 and 0.36.0 provided **both** the headers and `xetHash` are absent. So Sindri
     **re-renders every JSON document it serves from its own rows** (the rule of the npm
     packument, ADR 24) and never passes an upstream one through. A proxy's tree is built from
     the upstream's but written without `xetHash`.
   - **Proxy to huggingface.co.** Sindri is a plain HTTP client. Upstream answers `resolve` with
     Xet headers and a CDN 302; Sindri ignores the headers, follows the redirect (decision 5)
     and downloads over HTTPS, which the spike confirmed returns the whole file (sha256 equals
     `X-Linked-ETag`) and honours `Range`. No `hf_xet`, no reconstruction.
   - **Upload.** Sindri serves `xet-write-token` and the CAS upload endpoints, in this order of
     work. **The Xet bytes are a transfer format only:** a file uploaded through Xet is
     reassembled and stored as one ordinary sha256 blob through `cas.Put`, indistinguishable
     from an LFS upload, and nothing Xet-shaped is stored after the shard is processed.
     - `GET /api/{type}s/{id}/xet-write-token/{rev}` is authorized by `auth.Authorize`
       (write on the repository). It returns the body and the three `X-Xet-*` headers the
       2.5.0 client reads, with a **Sindri-minted token**, `exp`, and Sindri's own CAS URL,
       `<publicUrl>/huggingface/<repo>/cas`. `xet-read-token` stays unimplemented.
     - The token is a signed credential bound to **the repository, the actor, the scope
       (write), an expiry and a key id**. Its lifetime is short, measured in minutes to an hour,
       and not renewable by itself: the client's refresh calls `xet-write-token` again, which
       **re-runs `auth.Authorize`** and returns a new token with the **same staging scope**
       (repository and actor), so a revoked writer stops at the next refresh. It is verified on
       every CAS request by signature and expiry with the same keys and rotation as the upload
       URLs (decision 7). It carries no groups. It authorizes only the CAS routes below, and
       those place nothing: they stage bytes in the blobstore under that scope (ADR 8). A token
       for one repository or actor is refused on another.
     - `POST /cas/v1/xorbs/default/{hash}`: parse the xorb, decompress every chunk (an LZ4
       frame, or the byte-grouped variant, or stored) with output bounded to the header's
       uncompressed size (at most 128 KiB per chunk, at most 8192 chunks, a bounded total),
       recompute each chunk hash and the xorb hash, and refuse unless it equals the hash in
       the path, the body has no trailing bytes, and every size is consistent. A chunk whose
       header declares a zero compressed or uncompressed size is refused, and so is any byte
       after the last chunk, including the 4-byte `XETB` trailer the published reference
       xorb carries, which the spec forbids on upload. The accepted
       xorb is staged under **(repository, actor)** with an expiry, and a small index (chunk
       hashes, offsets, sizes) is written next to it. Idempotent for the same scope: a repeat
       answers `was_inserted: false`. `was_inserted` reflects **only the caller's own scope**:
       a xorb that exists for another scope answers as a fresh insert, so the answer is not an
       existence oracle.
     - `POST /cas/v2/shards` and `/cas/v1/shards`: refuse a shard with a footer, a bad tag or
       version, or a size above the bound. Every xorb a file names must have been **staged by this
       actor for this repository and not have expired**; a reference to any other xorb is refused, because accepting it would let a
       caller assemble bytes it never uploaded (I2). For each file Sindri recomputes each
       term's verification hash and the file hash from the staged xorbs' chunk hashes, and
       compares them with the shard. It then **rebuilds the file** by following the terms in
       order and streams the decompressed chunks through `cas.Put`, hashing the sha256 itself.
       A sha256 in the shard's metadata extension must equal the computed one or the shard is
       refused. **No client hash is trusted:** the shard's CAS-info block and every size are
       checked against what was staged, not read as fact. The result is recorded as a staged
       blob (decision 9): `(repository, sha256, size, actor)`. **Staged xorbs are kept until they
       expire or a commit consumes them, not dropped per shard**, so a client that sends several
       shards, or retries one, still finds its xorbs. A staged xorb is a blob held by a
       row, as the amendment of 2026-12-07 says, and only the garbage collector deletes it
       (ADR 19).
     - `GET /cas/v1/chunks/{prefix}/{hash}` (`default` and `default-merkledb`) **always answers
       404.** An honest answer would tell any caller whether any tenant ever stored a chunk, a
       cross-tenant oracle that I2 forbids. The cost is no cross-upload dedup; Sindri's blob
       store already deduplicates whole files by sha256, and the client re-uploads chunks it
       would have skipped.
     - `POST /cas/v1/xorb-grants/...` and `xorb-commits` answer 404 (the client then uses the
       direct xorb upload). `v2/shards` is implemented; `v1/shards` answers the same.
     - The commit's `lfsFile` oid for a Xet file is the sha256 (observed), so it enters the same
       rule as an LFS file (decision 9).
   - **Open risk.** `hf_xet` keeps local state and may name a xorb it uploaded earlier. Because
     staging is scoped to (repository, actor) and kept until expiry or until a commit consumes
     it, an earlier upload by the same actor to the same repository still resolves until then.
     *Amended 2026-12-07 (third amendment): a consumed xorb is no longer gone. The repository
     keeps what it held and rebuilds from the placed file, for any actor.* One from another
     repository, or one that expired without a commit, is refused. The Xet PR must test a second upload of the same bytes from
     the same machine with the real client, and after the expiry, and if it fails say what to
     set.
   - **Dependencies.** BLAKE3 keyed hashing and an LZ4 frame reader are new modules (for
     example `github.com/zeebo/blake3` and `github.com/pierrec/lz4/v4`, to be chosen in that
     PR); this ADR is the record, and **the Xet PR adds the BLAKE3 and LZ4 rows to CLAUDE.md's
     locked table once it has chosen the modules** (the table is not edited now). Gearhash chunking is not
     needed: Sindri never chunks, and it does not validate chunk boundaries, only hashes.
   - **Estimate** (Go, one engineer): BLAKE3 wiring and the Merkle aggregation port with the
     reference vectors, about 2 days; xorb parsing with LZ4 and byte-grouping inverse, about 2
     days; shard parsing and validation including the hash byte order, about 3 days; scoped
     staging, rebuild through `cas.Put`, token minting and the routes, about 4 days; tests
     against real `hf_xet` (current and one older), fuzzing the three parsers, and docs,
     about 4 days. About three weeks, so its own PR and v1.11.0, scheduled before M13 high availability.
   - **Test vectors from xet-core and the specification.** The dataset
     `xet-team/xet-spec-reference-files` has three chunk files named by their hash
     (`b10aa1dc...chunk`, `26255591...chunk`, `099cb228...chunk`), the chunk list and file hash
     (`118a53328412787fee04011dcf82fdc4acf3a4a1eddec341c910d30a306aaf97`) of
     `Electric_Vehicle_Population_Data_20250917.csv`, the serialized xorb
     `eea25d6ee393ccae385820daed127b96ef0ea034dfb7cf6da3a950ce334b7632.xorb` with its chunk list
     and range hash (`d81c11b1...4178`), and shards `.shard.verification-no-footer`,
     `.shard.verification` and `.shard.dedupe`. xet-core's `aggregated_hashes.rs`
     (`test_correctness`) gives literal Merkle roots: for chunk sizes 100, 200 and 300 the xorb
     hash `71ec1275fca074724e2dd666921b3277c7cee603e4d025bcab2d4050015be2bc` and file hash
     `54e55dccc6653c612bdb5576c5d3cb34bb31bc4e100248abccf4c908b3ef7715`. The three keys are in
     `merklehash/data_hash.rs`. The upload PR adds a vector from a real `hf_xet` 1.8.0 run too.

   *Rejected:* implementing the Xet read path (`xet-read-token`, reconstruction): downloads work
   without it and it is a second storage format to serve; **storing Xet chunks and xorbs as the
   canonical representation**: it would turn the content-addressed store into a chunk store,
   break "a blob is a sha256" (I1) and make every other protocol, GC and the scanner learn
   chunks; answering the dedup query truthfully (a cross-tenant oracle); trusting the shard's
   hashes and sha256 (decision 9's I2 depends on Sindri computing them); failing the Xet
   endpoints and telling users to disable Xet, which is what v1.10.0 does until the Xet PR.

5. **Proxy redirects and verification.**
   - **Hosted `resolve` never redirects.** It answers `200`, or `206` for a `Range`, with
     `X-Repo-Commit`, `ETag`, `X-Linked-ETag`, `X-Linked-Size`, `Accept-Ranges: bytes` and
     `Content-Length` (a hosted file's size is known and its bytes are already verified,
     so the length is true). A root-relative redirect breaks under the prefix (spike), and a redirect
     to a signed object-store URL would send bytes past `auth.Authorize` and placement (I2). For
     a plain file `ETag` and `X-Linked-ETag` are the git blob sha1; for an LFS file they are the
     sha256. A `HEAD` is answered the same way without a body. Content is served `identity`.
   - **A proxy follows what upstream redirects to.** `internal/remote` has `pinOrigin` (SIN-65),
     which refuses a redirect off the upstream's origin; today it is set for npm. Hub downloads
     cannot pass it: LFS and Xet files redirect to `us.aws.cdn.hf.co`. The `huggingface` preset
     therefore carries a **fixed list of redirect hosts as part of the preset, not a setting**:
     the upstream's own origin plus `huggingface.co` and the suffixes `.hf.co` and
     `.huggingface.co` over HTTPS, applied only when the repository's upstream is
     huggingface.co. A repository pointed at any other upstream, a mirror, gets same origin
     only. Every hop is checked, as `pinnedTo` checks credentials. Only `us.aws.cdn.hf.co` was
     observed; the suffixes cover hosts earlier Hub versions used and a region change, at the
     price of trusting any `*.hf.co` name.
   - **Credentials go only to the upstream's origin** (`applyCredentials`, `sameOrigin`,
     ADR 27). A same-origin relative redirect keeps them; a redirect to the CDN drops them. CDN
     URLs are signed and need none.
   - **JSON is rendered, not passed through.** A proxy parses an upstream `revision` or `tree`
     document with exact-key parsing, as ADR 24 does for packuments (duplicate keys, non-string
     keys and over-deep nesting refuse the document), keeps only an **allowlist of fields**
     (`id`, `sha`, `private`, `gated`, `disabled`, `siblings[].rfilename`, and per tree entry
     `type`, `path`, `size`, `oid`, `lfs.{oid,size,pointerSize}`), and writes the result itself.
     Every upstream `X-Repo-Commit` and `sha` must be 40 lowercase hex, and every upstream tree
     path goes through the same path rules as a hosted upload (decision 10); an entry that
     fails refuses the document.
   - **Bytes are verified before they are cached or served from the cache.** For an LFS file the
     sha256 of the stream must equal `X-Linked-ETag` from the redirect response and the tree's
     `lfs.oid`; for a plain file the git blob sha1 (`"blob <size>\0" + bytes`) must equal the
     tree's `oid` and `X-Linked-ETag`; the size must equal `X-Linked-Size`. The hashes are
     computed while the bytes go through `cas`, so there is no second pass. The blob is
     committed to the cache **only after verification** (rule 2). **A proxy cache-miss `GET`
     streams without `Content-Length`**, as npm does (ADR 24, the ADR 14 amendment): with a
     promised length a client could count a cut stream as complete only if the length matched,
     and without one the abort is the only thing that ends the body, so
     `panic(http.ErrAbortHandler)` on a mismatch is always visible. The client then fails the
     download, and nothing is cached. `X-Linked-Size` and `Content-Length` stay on `HEAD`, and a
     later hit from the cache has both, because the bytes are then verified. Integration case:
     `TestProxyHF_WrongBytesOfTheRightLengthFailTheDownload`, an upstream that serves wrong
     bytes of the correct length, which must fail with both `huggingface_hub` 2.5.0 and
     0.36.0 and leave nothing cached.
   - **A request with `Range` that misses the cache passes through upstream, unverified and
     uncached.** A part of a file cannot be checked against a whole-file hash. Sindri says so in
     the docs: only a full fill is verified.
   - A request `resolve/main/...` on a proxy resolves `main` to a commit through the cached
     `revision` document (positive and negative TTL as in ADR 14), then serves
     `resolve/{commit}/...`. A branch or tag in a URL is never a cache key; only the resolved
     commit is.

6. **Name claims.** A hosted `models/acme/x` **claims the whole `acme/` organisation across
   models and datasets**: `acme/` is the claimed unit, as an npm scope is (ADR 24,
   `NPMNameClaimedInRepo`), compared in lowercase, and it also claims a root-level
   `models/acme` or `datasets/acme`. A single-segment proxy name claims only itself. In a virtual
   repository a claimed organisation is never offered to a proxy member (I5), even for a model
   the hosted member lacks, and the answer is 404. It over-claims in the safe direction: an
   unrelated upstream organisation sharing a short name with the company cannot be pulled
   through the same virtual repository. The dependency-confusion regression test (rule 3) gets
   a Hugging Face case: a hosted `acme/x`, an upstream `acme/y`, a request for `acme/y` through
   the virtual repository, which must be 404 and must not contact the proxy.

7. **Auth, signed URLs and the second exception to rule 7.** `HF_TOKEN` is sent as
   `Authorization: Bearer <token>` on every request to the endpoint (spike), so a Sindri OIDC
   access token or machine token works and is checked by the verifier chain through
   `auth.Authorize`. Group membership comes from the token on each request. `GET /api/whoami-v2`
   answers `{"type": "user", "name": <subject>, "orgs": []}` so `hf auth login` can validate the
   token. Every route authorizes like the API: an unreadable repository answers `404` with
   `X-Error-Code: RepoNotFound`, never a 401 or 403 that would reveal it exists. A bad token
   answers 401 with `X-Error-Message: Invalid credentials in Authorization header`, which the
   client reads as a bad token and not as a missing repository.

   The upload byte routes carry **no bearer credential** (spike): the single-file `PUT`, the
   part `PUT`s and the completion `POST`. They are the **second sanctioned exception to
   rule 7**, beside npm login (CLAUDE.md, ADR 18 amended). They are guarded by a **signed URL**
   minted in the batch answer after `auth.Authorize` allowed the write. Properties, not
   numbers:
   - The signature is bound to the **action (single, part N, complete), the HTTP method, the
     repository, the oid, the size and the actor**, which is the staging scope (decision 9).
     There is no per-mint session id.
   - It is in the **query string**, because the request logger records only `r.URL.Path`; it is
     never logged, and the URL appears in no error message.
   - The key has an **id**, and verification accepts the current and the previous key, so a key
     rotates without failing uploads in flight. **Rotation** is triggered by an administrator
     command (`sindri` CLI, run by the operator) and by a schedule in the worker (default
     monthly); either one adds a new key, makes it current, and retires the one before the
     previous after an overlap at least as long as the longest signed lifetime. Signed
     lifetimes are bounded, so an overlap is always enough.
   - The **lifetime scales with the object's size**, or expiry is checked when a part starts
     and not when it ends, so a multi-gigabyte multipart upload on a slow link completes.
   - The **verify** call and the **commit** use ordinary bearer auth and `auth.Authorize`.
   - These routes **stage and place nothing**: a `PUT` accepts only bytes whose sha256 equals the
     signed oid and whose length equals the signed size, writes them to a staging object in the
     blobstore, and records a staged blob (decision 9). Only the authorized commit places.
   - **Why the key may live in the database:** a stolen or forged signature can at worst stage
     bytes that already hash to the oid it was minted for, which is bytes the holder already
     had; it reads nothing and places nothing. The key is generated once and kept in Postgres
     so that replicas share it without a setting (ADR 20's direction). The Xet token
     (decision 4) is verified the same way and is covered by the same exception.
   - **A named route-walk case guards the exception**, built in the upload PR:
     `TestRouteWalk_OnlyHuggingFaceUploadBytesSkipBearerAuth` asserts that these routes, and
     only these, answer without a bearer credential, and that each refuses a missing, expired,
     tampered or wrong-action signature.
   Gated or private upstream models use an ADR 27 `token:` credential, and are governed by
   decision 8.

8. **Gated and private upstream repositories are opt-in per repository.** (Decided by the user
   on 2026-12-03.) A proxy refuses an upstream repository that is gated or private **unless the
   repository's manifest sets `allowGated: true`**. This is a **manifest field**, valid only on
   a proxy repository of this protocol, not a server setting.
   - **Detection:** the upstream's repo document (`GET /api/{type}s/{id}`, `revision`) carries
     `private` (boolean), `gated` (`false`, `"auto"` or `"manual"`, observed as `"manual"` for
     `google/gemma-2b` and `false` for `openai-community/gpt2`) and `disabled`. `private: true`
     or a truthy `gated` makes the repository refused without `allowGated`. A `resolve`
     answered with `X-Error-Code: GatedRepo` is treated the same way, and the verdict is
     remembered with the cached document.
   - **A refusal is `RepoNotFound`** to the caller, and an upstream **401 or 404 on a private
     repository is mapped to `RepoNotFound` and not negative-cached**, because adding a credential
     or the flag changes the answer and a negative entry would hide that for a TTL.
   - **The confused-deputy risk, plainly:** with `allowGated`, Sindri fetches with the
     operator's token and then serves the bytes to **every principal who can read the Sindri
     repository**, whatever access or licence acceptance each of them has with Hugging Face.
     The operator's decision replaces theirs. The docs require a **fine-grained, read-only
     token** scoped to the repositories it needs, say that cached bytes outlive the token, and
     say Sindri does not check licence acceptance.
   - Golden-test fixtures: `testdata/config/sindri.yaml` and `testdata/manifests/` each gain a
     hosted Hugging Face repository, a proxy one with `allowGated: true`, and a virtual one
     over both, so `TestManifests_ShortAndLongFormsAreIdentical` and
     `TestReconcile_ShortAndLongFormsProduceIdenticalDatabaseState` cover the field. Setting
     it on another protocol or a hosted repository is refused when the manifest is written.

9. **Upload staging, "already present", and commit bounds.**
   - **The I2 rule.** "Already present" is answered **only when the blob is placed in a
     repository the caller can read**. A batch object gets no `actions` only then; otherwise an
     upload is required. Preupload answers `shouldIgnore: false` always, and an `oid` only for
     the same path in the target branch's current commit. A commit's `lfsFile` oid is accepted
     only if the blob is **placed in a repository the caller can read, or staged by this
     caller for this repository with a matching size**. Anything else is a 400. The same rule
     covers Xet-uploaded files, whose staged blob comes from a shard. Without it a caller could
     commit any sha256 they know, and read another tenant's bytes through their own repository.
     Regression tests: `TestHFBatch_AlreadyPresentOnlyForABlobTheCallerCanRead` and
     `TestHFCommit_LFSOidPlacedOnlyInAnotherTenantsRepoIsRefused`.
   - **Staged blobs.** A table row `(repo_id, oid, size, actor, expires_at)` records a verified
     upload (migration 00023: `hf_staged_blobs`). The commit consumes the row and **touches
     the blob through the `Reserver` before relying on it** (ADR 19), then places it, so
     the garbage collector cannot take it between completion and commit. **Unexpired
     `hf_staged_blobs` rows are a GC root in the mark query**, so a staged blob is never a
     candidate while its row lives. A commit whose Reserver touch finds no blob row fails
     cleanly with a 400 that asks for a re-upload. Expired rows and their blobs are swept by
     `internal/gc` alone.
   - **Multipart on `cas`, surviving replicas.** Parts may arrive in parallel (`hf_transfer`) and
     on different replicas (M13 high availability, after the Xet work), so a single sequential `cas` upload session cannot
     hold them. Each part is **stored as its own staging object**, keyed by the **staging
     scope** (repository and actor), the oid and the part number, with its size checked against
     the signed claim. The **completion** reads the parts
     in order, **streams them through `cas.Put` hashing sha256**, refuses unless the sha256 equals
     the oid and the length equals the size, records the staged blob, and deletes the parts through the staging API (`AbortUpload`,
     ADR 8), as does the purge of expired parts. It
     costs a second pass over the data, accepted for correctness across replicas. A single-file
     `PUT` is one request and streams straight through `cas.Put` with the same check.
   - **Bounds, enforced at commit time and not trusted from preupload.** Preupload answers `lfs`
     for a file of 10 MiB or more and `regular` below it, ignoring `.gitattributes` and the
     sample (the client forces zero-byte files to `regular`). At commit, an inline `file` entry
     above 10 MiB is refused, whatever preupload said. Initial limits, to be tuned by the
     large-files work: the ndjson body at most 128 MiB, at most 100,000 operations per commit,
     at most 10,000 paths in one `paths-info` request, and the path rules of decision 10.

10. **Paths and migration 00023, additive.**
    - File paths, hosted and upstream, are validated at write time (rule 5) as ADR 24 validates tar
      names: valid UTF-8, no NUL or control character, no empty, `.` or `..` segment, no leading or
      trailing `/`, no `\`, no `.git` segment, at most 1024 bytes.
    - `repositories_protocol_check` gains `huggingface` and `subjects_kind_check` gains
      `hf-commit`. The down migration restores both lists `NOT VALID`, as 00008 did.
    - `versions.manifest_digest text NULL REFERENCES blobs (digest)`, read by the GC root query.
    - `hf_refs(package_id FK ON DELETE CASCADE, ref text, kind text CHECK (kind IN
      ('branch','tag')), version_id FK ON DELETE CASCADE, PRIMARY KEY (package_id, ref))`.
    - `hf_ref_events(id bigserial, repository, package, ref, kind, from_commit, to_commit, actor,
      message, at)`, append only by trigger, no foreign keys, with the same two triggers as
      `dist_tag_events`.
    - `hf_staged_blobs(repo_id FK ON DELETE CASCADE, oid, size, actor, expires_at, PRIMARY KEY
      (repo_id, oid, actor))`.
    - **No change for paths with `/`.** `files.filename` is `text` with `UNIQUE (version_id,
      filename)` (migration 00002) and `validatePlacementNames` checks only that it is not
      empty, so `onnx/model.onnx` is already legal. A prefix listing filters one version's rows;
      no index until a measurement asks. What changes is `registry.NormalizeName` (decision 2), and
      the adapter must treat `filename` as a path, never as one segment.
    - A binary from before 00023 does not know the protocol. Remove Hugging Face repositories from
      the configuration before rolling back, as ADR 36 says for verifying gates; the down
      migration keeps their rows, and decision 3 says why the manifests survive it.

11. **Scanning, gates, and reads that are not stage-filtered.**
    - **Scanning.** `hf-commit` is not scannable in v1.10.0. Like `file` (ADR 29), its scan job
      succeeds and logs the unsupported kind. Pickle and safetensors checks are later work.
    - **Gates.** Only a presence gate can pass for an `hf-commit`: a rule on evidence attached by
      other means, `approval`, and a **bare `signature`**, which is presence-only (ADR 36). A
      `scan` or severity gate never passes (ADRs 29, 30), and the **verifying**
      `signature: {identities, keys}` reads OCI referrers (ADR 36), which a commit does not
      have, so it never passes either. **`config check` refuses a stage on a
      Hugging Face repository whose gates can never pass**, rather than leaving a stage nothing
      can enter.
    - **Reads are not filtered by stage**, as for every other protocol: a ref resolves to its
      current commit, and `X-Repo-Commit`, the `revision` JSON's `sha` and the tree all name it.
      Stage enforcement happens at promotion and through the decision endpoint (and the coming
      admission webhook), not on the download path. Stage-filtered reads are out of scope; if
      they come, they are a separate cross-protocol ADR.

12. **`publicUrl` is required** for a repository whose protocol is `huggingface`, checked when
    the repository is written. The LFS batch answer carries absolute `href`s, and (from the
    source) the client does not resolve a relative one. `config check` requires it as it does for
    npm (ARCHITECTURE.md, section 8); it is already an origin with no path, and the adapter appends
    `/huggingface/{repo}`. Nothing is derived from `Host`.

13. **Large files.**
    - **Range requests are served** from hosted and cached files through `cas.GetRange`, after the
      placement check: a single range with `206` and `Content-Range`; a multi-range request is
      answered whole with `200`. The spike's resume (2.5.0 in-process, 0.36.0 across processes)
      depends on this.
    - **A cache fill is single-flight per commit and path.** How waiters share one upstream
      download is left to the implementation, which must also work with several replicas
      (HA): a waiter on another replica may fall back to its own fill.
    - **The S3 part size must suit multi-gigabyte files** (the fixed 8 MiB part caps an object
     at about 84 GB, which is 10,000 parts). The upload built in PR 4 sizes it, and the numbers
     are below.
     - *Part size.* `storage.WithSizeHint(ctx, size)` carries the size an upload expects, and
       `s3store` starts the upload at the configured part size or, when the object would need
       more than 9,000 parts, at the smallest whole number of MiB that fits it in 9,000. `cas.Put`
       passes its `size` argument and the LFS PUT, whose `Content-Length` is signed, passes the
       signed size. With no hint, or a wrong one, the part size doubles every 2,000 parts, which
       reaches about 480 GB from 8 MiB. A hint is advice: the storage conformance suite stores the
       same bytes with an exact, a far-too-small, a far-too-large and no hint on every backend.
     - *The commit of a staged object.* A single `CopyObject` takes a source of 5 GiB at most, so
       a staged object over that size, which the Hub's multi-gigabyte files are, failed at the
       last step of its upload. `s3store` now copies an object over `Config.CopyThreshold`
       (default 4 GiB) with `UploadPartCopy` in parts of that size. The conformance suite runs a
       third time against MinIO with the threshold at 6 MiB, so the path runs on every
       `make test-integration` without a 5 GiB blob.
     - *Measured*, 2026-12-03, Apple M-series, Go 1.27.4, MinIO from the pinned image in Docker
       Desktop, on the integration test `TestHFUpload_ALargeFileStreamsThroughOneLFSPutIntoMinIOInBoundedMemory`
       (`SINDRI_HF_LARGE_GIB=5`; it moves ten GiB through Docker and is off by default). A
       synthetic 5 GiB file through the single LFS PUT, server and client in one process, the
       client streaming: hashing the file 1.9 s; the PUT 35.9 s, 143 MiB/s; **peak heap in
       use 31 MiB** (5 MiB before), peak `Sys` 42 MiB, **peak RSS 65 MiB** (39 MiB before the
       PUT). The object committed (it is over the old copy limit, so it took the multipart copy),
       and a streamed download of 3.2 s hashed equal. The test fails above a 512 MiB budget.
     - *Measured through the real binary*, `scripts/huggingface-gate.sh` with
       `HF_GATE_LARGE_GIB=3`, `huggingface_hub` 2.5.0 with `HF_HUB_DISABLE_XET=1`, filesystem
       storage: a 3 GiB file went up
       by `upload_folder` as 48 multipart parts of 64 MiB, with the second pass of the completion, in
       10 s, and came back through the virtual repository in 9 s with a sha256 equal to the source's.
       The server's resident set, sampled every 0.2 s with `ps`, was 50 MiB when the step began and 50
       MiB at its peak. Run again after the review fixes: upload 9 s, of which the completion, the
       second pass over 48 parts, took 4.1 s (the server logs `hugging face upload completed` with
       `elapsed`); download 12 s; resident set 35 MiB at the start of the step and 42 MiB at its peak.
       The completion reads at about 750 MiB/s from the filesystem backend; on S3 it is bounded by the
       network, so a proxy in front with a timeout under a minute can still cut a very large one, which
       the detached run and the lock are for.
     - *GC.* A collection run while a single PUT was half its body in, while a multipart upload
       had two of three parts in, and while an upload was staged and not yet committed, collected
       nothing of it and the upload then committed
       (`TestHFGC_*`). Expired staging, rows and bytes, is collected by the collector alone.
     - Not measured here, for a later PR: a pull of a large file through a proxy, and GC of a
       large blob on S3.

14. **Error shape.** The adapter answers in the Hub's shapes: API errors as JSON
    `{"error": "<message>"}`, `resolve` errors as `text/plain`, both with `X-Error-Code`
    (`RepoNotFound`, `RevisionNotFound`, `EntryNotFound`, `GatedRepo`) and `X-Error-Message`. The
    client keys off `X-Error-Code` and falls back to the status (`utils/_http.py`,
    `hf_raise_for_status`), so the header is mandatory. A `404` on `resolve` also carries
    `X-Repo-Commit` when the revision resolves. A gated upstream answered through a proxy
    without `allowGated` is `RepoNotFound`, per decision 8. Errors never include a credential or
    a signed URL (rule 4).

## Amendments

Made while building the read path (PR 3 of M15, 2026-12-03).

- **Decision 8, storage of `allowGated`.** It is the column `remotes.allow_gated boolean NOT NULL
  DEFAULT false`, added by migration 00023, set by the reconciler and by `CreateRepository`. A
  repository the Hub marks **disabled** is refused whatever `allowGated` says.
- **Decision 1, reserved words.** An id may not have a segment named `revision`, `refs`,
  `paths-info`, `preupload`, `branch`, `tag`, `xet-write-token` or `xet-read-token`, in addition to
  the words listed there. Without that, `/api/models/acme/revision/refs` is both the revision `refs`
  of `acme` and the refs of `acme/revision`. A repository so named is `RepoNotFound`; a revision
  outside `refs/heads/` and `refs/tags/` (`refs/pr/N`) answers 404 `EntryNotFound`.
- **Decision 10, `hf_staged_blobs`.** The column is `blob_digest text REFERENCES blobs (digest)`,
  not `oid`, so the blob row cannot be swept from under an unexpired row. The sweep deletes an
  expired row with its blob.
- **Decision 3, a hosted commit's subject is placed.** `CheckPlacement` and the placing-repositories
  query also count a hosted version whose `manifest_digest` is the digest, and only in the
  repository that holds that version, so promotion and evidence work for an `hf-commit` without a
  fake `files` row. A file of a hosted commit cannot be deleted through the API: a commit is immutable.
- **Decision 3, rollback.** A binary from before 00023 does not know `manifest_digest` as a root. Its
  collector tries to sweep each manifest blob as garbage, and the foreign key from
  `versions.manifest_digest` refuses the row delete, so no manifest is lost, and it logs one
  foreign-key error per manifest per run until the upgrade (the same for an expired staged blob). A
  hosted version whose `manifest_digest` is NULL is repaired by the next revision read: the manifest
  is rebuilt from the rows, must give the commit id the version carries, and is recorded.
- **Decision 5, revision documents.** A commit's file list never changes, but its document is
  re-checked on the preset's TTL like a ref's, so a repository that becomes gated, private or
  disabled is refused once the document is refreshed. The tree under a commit is cached for good. A
  revision is validated before anything goes upstream, and a decoded document is kept in a bounded
  in-memory index by the digest of its blob, so a file request does not decode a tree.
- **Decision 1, `refs` on a proxy** answers `main` only, from the revision document. It is wrong for
  an upstream whose default branch is called something else; it does not list upstream tags.
- **Decision 13, single-flight.** A follower waits at most five seconds for the leader's fill. It then
  streams the file from upstream itself, verified, aborted on a mismatch, and not cached. The
  leader's fill is still the one that is cached.
- **Retention.** A tree entry evicted by the SIN-73 pass takes the cached files of its commit with it,
  so a cached file is evictable like an npm or PyPI one. An administrator purges a cached file, a
  nested path included, with the file DELETE of the management API.

Made while building hosted upload (PR 4 of M15, 2026-12-03).

- **Decision 9, a part is a blob, not a staged upload.** `BlobStore` staging uploads cannot do what
  the decision needs: a session is an in-process object that no other replica can find, and
  there is no read of its bytes before `CommitUpload`. So a part is committed through `cas` as a
  blob of its own, and migration 00024 adds `hf_staged_parts(repo_id, actor, oid, part_number,
  blob_digest, size, expires_at)`, the staging scope the decision names, keyed as it says. Its
  unexpired rows are a GC root, and the garbage collector deletes expired rows with their
  blobs (`internal/gc`, the same sweep as `hf_staged_blobs`). The completion reads the parts in
  order through `cas`, hashes the whole, refuses unless sha256 and length are the signed ones,
  records the staged blob and deletes the part rows. It does not call `AbortUpload` or
  `PurgeUploads`, and the bytes of the parts are reclaimed only by the collector after the
  grace period, which is what "delete bytes only in `internal/gc`" asks. A part's etag is its
  own sha256 and the completion refuses an etag that is not the stored part's. The cost is the
  second pass the decision already accepts, and the parts' bytes held until the collector runs.
  `PurgeExpiredHFStaging` deletes expired rows only, in the daily purge job, so staging rows of
  a blob that lives on do not pile up; a commit deletes the rows it consumed.
- **Decision 7, the signed URL.** The three routes are `PUT /huggingface/{repo}/lfs/objects/{oid}`,
  `PUT .../objects/{oid}/parts/{n}` and `POST .../objects/{oid}/complete`. The credential is five
  query parameters: `k` (key id), `e` (expiry, unix seconds), `a` (actor), `s` (size) and `g`
  (HMAC-SHA256, base64url) over the domain, method, action, repository, oid, actor, size, part
  number and expiry, each length-prefixed. Any failure is one `403` with no detail. The lifetime
  is an hour plus the object's size at 1 MiB/s, at most seven days, and expiry is checked when a
  request starts. The key table is `hf_signing_keys` (migration 00024): the highest `seq` signs,
  every row verifies, and a key is deleted only once its successor has been current for eight
  days (`HFKeyOverlap`, the longest lifetime plus a day), so rotating twice in a row does not
  shorten the overlap. Rotation is `sindri huggingface rotate-signing-key`, which calls
  `POST /api/v1/huggingface/signing-key/rotate` (admin), and a worker job that runs every 30 days
  and replaces a key only when it is at least 25 days old. The "default monthly" is not a setting:
  there is none, because an operator who wants a different moment runs the command.
  `TestRouteWalk_OnlyHuggingFaceUploadBytesSkipBearerAuth` is the named guard, and walks every
  route kind, so a new one is bearer-protected unless it says it is signed.
- **Decision 7, verify.** The verify action's `href` is `{id}.git/info/lfs/verify`, an ordinary
  route authorized as a write, which answers `200` when the object is staged by the caller for the
  repository or placed where they can read it, and `404` otherwise.
- **Decision 9, bounds and ids.** An inline `file` of 10 MiB or more is refused, not only one above
  it, so the commit refuses exactly what preupload sends through LFS. Preupload's `oid` for a path in
  the branch's head is the file's sha256 when it is LFS and its git blob id otherwise, which is
  what the client compares with its own `_local_oid`. `preupload`, the batch call, verify, commit
  and the ref routes need the repository id to exist, as the Hub does, and answer `RepoNotFound`
  before `create_repo`. `create_repo` of an id that exists answers `200` and not `409`. A caller
  who staged a blob is not told it is present in a batch answer, as the decision says: a retry of
  an interrupted upload sends the file again.
- **Decision 9, multipart.** A multipart upload is offered when the client lists `multipart` and the
  object is over one chunk. The chunk is 64 MiB, or larger for an object that would otherwise need
  more than 10,000 parts. Without `multipart`, every object is one PUT.
- **Decision 9, the URLs Sindri answers with.** `create_repo` answers `{"url": "<endpoint>/models/<id>"}`
  and a commit answers `commitUrl` as `<endpoint>/models/<id>/commit/<oid>`, with `datasets/` for a
  dataset, not the bare `<endpoint>/<id>` the decision writes. Both parse in `huggingface_hub` 2.5.0 and
  0.36.0 on an endpoint with a path; the bare form fails in 0.36.0. Tried against both on 2026-12-03:
  2.5.0 uploads with `HF_HUB_DISABLE_XET=1`; 0.36.0 uploads with or without it, because it offers
  `xet` among its transfers and takes the `basic` or `multipart` Sindri answers; 0.36.0 fails
  locally on a commit that changes nothing, because it builds that URL itself from the endpoint.
- **Decision 7, review fixes (PR 4).**
  - *A batch is bounded.* The part URLs one batch answer mints are counted from the declared sizes
    before any is minted, and above 10,000 the answer is `413`. The largest object a batch accepts is
    now 1 TiB, down from 5 TiB, since the Hub stops at 50 GB a file; a bigger one gets a per-object
    error in the LFS shape.
  - *A key lives about two months.* A key signs for 25 to 30 days until a rotation replaces it, and is
    deleted by the first rotation after its successor has been current for 8 days, 25 to 30 days
    later: up to about 60 days from creation. `--revoke-previous` (CLI, and `?revoke_previous=true` on
    the admin route) deletes every earlier key at once, for a key that leaked. Replicas cache the
    key set for 30 seconds, so a signature that verifies against the cache is accepted only after
    its key is read again from the database: a revocation stops its URLs on the next request on
    every replica. Only a valid signature costs that query, so forged URLs cannot drive one per
    request.
  - *The completion survives a proxy timeout.* `huggingface_hub` 2.5.0 sets no read timeout on the
    completion call (`timeout=None` in its client), so only a proxy in front can cut it. The
    completion now runs detached from the request, under a per-(repository, actor, oid) advisory
    lock, with a six hour bound; a retry waits on the lock, finds the object staged and answers `200`.
    The chained-hash-state and server-side assembly design was not built: it changes the storage
    interface and the part format, and the detached run is correct today. The second pass stays, and
    its cost is measured below. A completion that fails the hash drops the part rows.
  - *Part buffers are bounded.* An S3 upload whose size hint makes parts over 64 MiB takes its part
    size from a 1 GiB budget (`Config.MaxBufferBytes`) shared by such uploads, and waits for it;
    ordinary uploads never wait. A part is never larger than S3's 5 GiB.
  - *Removing an id* is refused with `409` when any commit of it has ledger history, and writes a row
    to `hf_repo_deletions`. A multipart copy abandoned on a content addressed key is aborted by the
    staging purge.
- **Decision 4, the Xet token** still answered `405` at this point, and the message said to set
  `HF_HUB_DISABLE_XET=1`. It no longer does: Xet upload is on (amendments of 2026-12-07).
- **Decision 6, releasing a claim.** `ReleaseClaim` and `DELETE .../claims/{name}` serve hosted
  Hugging Face repositories. A name with no slash is an organisation and releases every package it
  claims across models and datasets, root-level names included; a name such as `models/acme/x`
  releases that package. A claim is "emptied" when its package has no commit, and a commit is
  immutable, so `DELETE /api/v1/repositories/{repo}/huggingface/{name}` (admin) removes every
  commit and ref of one id, records a removal event for each ref in `hf_ref_events`, and keeps the
  package row, which is the claim. Bytes stay for the collector. After the release the id can be
  created again.

Made for SIN-142 (v1.10.1, 2026-12-06), after the SIN-139 sharded run stalled.

- **Decision 13, a cache fill resumes.** In SIN-139 the Hub's CDN slowed one fill's connection to
  65 KB/s while a fresh connection to the same file ran at 5.7 MB/s. A fill now drops a connection
  and asks again from the byte received when:
  - throughput stays under a floor for a window of time spent waiting on upstream (1 MiB/s for
    30 s). The time the consumer spends elsewhere is not counted, so a slow client's
    backpressure is never a stall;
  - the connection is silent for the stream timeout;
  - the connection breaks;
  - the connection ends before the tree's size.

  How a resume works:
  - Each resume is a new request to `resolve`, because signed CDN URLs expire, with
    `Range: bytes=<received>-`.
  - A `206` must carry exactly `bytes <received>-<size-1>/<size>`. Its commit and
    `X-Linked-ETag` are held to the tree as on the first answer. A mismatch ends the fill and
    is not retried.
  - A `200` means the upstream ignored the range. The fill then starts again from byte zero
    upstream, and the bytes already received are read past, not appended twice.

  Bytes delivered and staged form one stream into one staging upload, so the whole-file hash
  still decides what is cached, and a client streaming the fill sees no break.

  Limits:
  - There are eight reconnects per fill. A failed open waits 1 s, doubling to 30 s.
  - Once the reconnects are spent, a stall keeps its slow connection, since slowness is
    never a failure. A broken connection fails the fill, as before.
  - The limits are fixed defaults in `remote.Options`, not operator settings.

  Each reconnect is logged with the request id, file, offset, reason and measured rate, and
  never a URL.

  Rejected:
  - *Parallel ranges of one file.* They would be faster on a CDN that throttles per
    connection. But they need several staging objects stitched together, or ordered
    buffering in memory, for a problem that one fresh connection already solves. This can
    come later.
  - *A fixed rate limit or a whole-file deadline.* Either would fail a slow mirror that
    works.
  - *An upstream Hub token for higher limits.* It is a separate lever, and it overlaps with
    gated models through a proxy (decision 8). It is out of SIN-142's scope.

## Consequences

- Hugging Face needs one new adapter, `internal/proto/huggingface`, on the existing resolution,
  placement, lifecycle and cache code. The core changes are small and named: `NormalizeName`, a
  name-claim branch for the `acme/` unit, a GC root, a per-preset redirect allowlist in
  `internal/remote`, and Range support on the cache-fill path.
- A commit repeats the unchanged files' `files` rows. A repository with 100,000 files and many
  commits makes that many rows per commit. The large-files PR measures a snapshot-heavy dataset
  before deciding whether rows must be shared.
- Older and newer `huggingface_hub` behave differently for resume, Xet and tree use, so
  `scripts/huggingface-gate.sh` runs 0.36.2, 1.33.0 and the current release (the Xet gate of 2026-12-08), and
  the current release with and without `HF_HUB_DISABLE_XET`.
  The spike's proxy and stubs are the starting point; the coordinator decides where they are kept.
- Before the Xet work, users of `huggingface_hub` 2.x with `hf_xet` had to set `HF_HUB_DISABLE_XET=1`
  to upload; downloads need nothing. Xet upload is now on, so no variable is needed, and LFS
  upload remains for older clients and for `HF_HUB_DISABLE_XET`. The client-facing docs and the
  UI hint no longer say to set the variable: they changed with the real-client proof (amendment of
  2026-12-08).
- The Xet PR adds a parser surface for hostile binary input (xorbs, shards, LZ4) behind a signed
  token. It is bounded in size, chunk count and decompressed output, fuzzed, and writes only to
  staging.
- `huggingface.co`'s CDN host list is part of the code. A host change makes a proxy fill fail with a
  refused redirect, visible in `proxy_upstream_errors` and the log, not silent; fixing it is a
  release. That is the price of SIN-65's pinning.
- `allowGated` is the operator choosing to override per-user licence acceptance for everyone who can
  read that Sindri repository. It is off by default and the docs say so.
- `GET /api/models/{id}` and `tree` documents are rendered per read from rows, so they cost a query
  and a sort for a large tree. They are the first thing to cache or paginate if a profile shows
  them. The Hub paginates a tree with `Link: rel="next"`; Sindri answers a whole tree in one
  response, which the client accepts.
- Multipart upload reads each object twice (parts, then the final blob). Signed upload URLs are
  credentials in a query string a proxy in front of Sindri might log; the docs say to exclude them.
- A virtual repository does not merge: for a given `id` the first member that has it supplies the
  whole answer, and a revision is resolved by that one member, as in ADR 24.

## Alternatives rejected

- **One subject per file, or per repository forever.** The commit is what is reviewed and
  promoted; a repository-level subject changes with every file and names nothing approved.
- **Treating `models/` and `datasets/` as unrelated for name claims.** The Hub shares one
  organisation namespace, and a hosted dataset `acme/data` must claim `acme/` for models too.
- **Redirecting hosted `resolve` to a presigned object-store URL.** It sends bytes out without
  Sindri's authorization and placement check, and the client drops the token for such a host.
- **Passing upstream JSON through on a proxy, minus headers.** The `strip` run is the
  counterexample: `snapshot_download` failed on the `xetHash` in a tree passed through untouched.
- **Building the redirect allowlist from the first redirect seen.** It would let an upstream
  document choose the host that receives Sindri's request.
- **Storing Xet xorbs as the canonical blob format, or answering the Xet dedup query honestly.**
  Decision 4.
- **A server-wide switch for gated repositories.** It would be a server setting for a repository
  concern; the manifest field keeps the decision visible next to the repository it affects.
- **Per-file `X-Repo-Commit`.** The header names the commit the response belongs to, not the file's
  own last change, and the Hub does the same.

Amended 2026-12-07, while building Xet upload staging (SIN-136, PR 2 of the Xet work).

- **Decision 4, a staged xorb is a blob held by a row.** Like an LFS part (PR 4 above), a xorb is
  committed through `cas` as a sha256 blob of its raw serialized bytes and recorded in
  `hf_staged_xorbs` (migration 00025), keyed by (repository, actor, Xet hash). Its unexpired
  rows are a GC root, and the collector deletes an expired row with its blob (`internal/gc`, the
  same sweep as `hf_staged_blobs` and `hf_staged_parts`). It is **not** `AbortUpload` or
  `PurgeUploads` staging, which the sentence on expired staging in decision 4 first implied;
  nothing but the collector deletes the bytes. The row keeps the size, the uncompressed size, the
  chunk count and a compact chunk index, so a commit need not parse the bytes again. The expiry
  is `HFStagedBlobTTL`, 24 hours.
- **Decision 4, a repeat keeps the first bytes.** A second upload of the same xorb in the same
  scope reads none of the body: it extends the expiry of the live row and answers
  `was_inserted: false`. The first bytes win, also against a concurrent upload; the loser's blob
  is ordinary garbage. A row that has lapsed is replaced by the new bytes, inside one
  transaction that locks the old row, and counts as an insert. A storage fault while the body
  is stored is marked `ErrStagingStorage`, so the adapter answers it as the server's fault and
  never as a bad xorb.
- **Decision 4, the Xet token.** `xet-write-token` mints
  `sxet1.<kid>.<exp>.<actor>.<sig>`, with the key id and the actor in unpadded base64url and the
  signature an HMAC under the upload-URL keys (decision 7), bound to the repository, the actor,
  the Xet action and the expiry. It is valid for 30 minutes, the response carries
  `Cache-Control: no-store`, and a refresh re-runs `auth.Authorize` as decision 4 says.
- **Decision 4, CAS answers.** The CAS routes answer `401` for any token fault (missing,
  malformed, expired, wrong repository, unknown key), with no detail. The xorb upload requires
  `Content-Length`, from 1 byte up to the xorb size limit, and answers `400` otherwise, so the
  body is bounded before any byte is stored. `GET /cas/v1/chunks/...` and `xorb-grants` and
  `xorb-commits` always answer `404`, as decided.
- **Decision 4, not live yet.** *Superseded by the next amendment: the gate is gone.* The xorb
  route was dark until PR 3 of the Xet work, and the shard routes were not served.

Amended 2026-12-07, while building the Xet shard routes (SIN-136, PR 3 of the Xet work). Xet
upload is on: `Options.EnableXet` is removed, `xet-write-token` always mints, and the xorb and
shard routes are served.

- **Decision 4, the shard flow.** `POST /cas/v2/shards` and `/cas/v1/shards` need a
  `Content-Length` from 1 byte up to the shard size limit. The handler parses the shard, leases
  every xorb it names (below), checks that each term's xorb is staged for this actor and
  repository, verifies every file against the staged indexes, and only then rebuilds. A
  CAS-info entry for a xorb that is not staged is ignored, since only a staged xorb can be a
  term; one for a staged xorb must equal the staged index (`CheckCASInfo`). Verification writes
  nothing. A rebuild streams each file through `cas` under `StageHFRebuilt`, which records a
  staged blob whose sha256 Sindri computed itself; a sha256 in the shard's metadata must equal it.
  The rebuild runs on a context detached from the request, bounded by `completionTimeout`, so a
  client that gave up leaves the work done for its retry.
- **Decision 4, what a file must satisfy.** `PlanFile` refuses a file with no terms (a Xet file
  must have content), a file whose verification entries are not one per term, and a term
  whose range is empty or outside its xorb. It recomputes each term's size and verification
  hash, and the file hash, from the staged chunk hashes, and compares them with the shard;
  none is trusted. Terms may overlap and repeat. Work is bounded by `MaxFileChunks` (2^25 chunk
  steps for one file, counting repeats) and `MaxShardChunks` (2^26 for a shard, summed by the
  handler), and the plan holds one entry per term, never per chunk. The rebuild reads each chunk
  by a bounded range read, decodes it and **re-hashes it against the staged chunk hash** before
  its bytes reach `cas`, so a staged blob that changed under its index fails the rebuild.
- **Decision 4, the lease.** A shard leases the xorbs it names before it reads them
  (`LeaseHFXorbs`), under a fresh **lease id**, in `hf_staged_xorb_leases` (migration 00026), and
  releases that id when it is done (`ReleaseHFXorbs`), also on a context detached from the
  request. A lease lifts the xorb's `expires_at` so the row stays a collector root, and lasts
  `completionTimeout` plus an hour. A commit never consumes a xorb with an unexpired lease.
  Releasing ends only its own lease, and the lifted expiry stays, so a released xorb waits for
  its commit like any staged one. A v2 stream releases the lease before its terminal event, so a
  commit the client sends on seeing the event finds the xorbs free.
- **Decision 4, consume at commit.** *This was the user's decision.* A commit that places a Xet
  file consumes the xorbs it was rebuilt from. `StageHFRebuilt` records, in
  `hf_staged_blob_xorbs` (migration 00026), which xorbs each staged blob came from, and
  `LinkHFBlobXorbs` adds the links when a retry finds the file already staged.
  `ConsumeHFStaged` deletes, in the transaction that deletes the staged blobs, the xorbs those
  blobs link that no other staged blob of the scope still links and no shard still leases. The
  link rows root nothing; the xorb rows and staged blob rows do, and dropping a staged blob,
  consumed or expired, drops its links. A xorb the shard names that no file reads has no link and
  waits for its expiry. *The consumed xorb's bytes go, its contents do not: see the third
  amendment of 2026-12-07.*
  - *Lock, then check.* The consume first locks the candidate xorb rows, in hash order, and
    then deletes the unleased ones in a second statement. That statement's snapshot is taken
    after the locks are held, so it sees every lease committed before them, and a lease taken
    later waits on the row lock and finds the row gone.
  - *Rejected: letting xorbs expire.* The xorb is already inside the placed file, so keeping it
    for up to a day is double storage for every Xet upload, paid by the registry's operator for
    nothing the client can use.
  - *Rejected: one lease timestamp on the xorb row.* Two overlapping leases (a retry, a parallel
    shard) would overwrite each other's expiry, and the first to finish would release the
    second's protection. One row per lease id means a release ends only its own.
  - *Rejected: one `DELETE` for the whole consume.* Under READ COMMITTED a statement that waits
    on a row lock re-checks that row but not a subquery on another table. A lease committed while
    the `DELETE` waited went unseen, and the cascade dropped it. A test proves it, and the
    two statements above are the fix.
- **Decision 4, the answers.** v1 answers `200` with `{"result":1}` and leaves out `shard_hash`,
  which the spec allows. v2 answers `application/x-ndjson`: events `validating` (`verified`,
  `total`), `committing` (`stage: "uploading"`), then a terminal `result` or `error` with
  `message` and `retryable`. The stream starts only after the body is read, the shard parsed and
  its xorbs leased, so those faults keep ordinary status codes; after that the terminal event
  carries success or failure. The last event repeats every 10 seconds while the rebuild runs,
  so a client's read timeout does not fire. `retryable` is true only for faults on Sindri's side
  (status 500 and above, logged with the request id); a malformed shard, a refused
  reconstruction or a wrong sha256 are `400`, an exceeded limit `413`, and none is retryable.
  A retried shard whose file is already staged with the same size only adds the missing links.
- **Decision 4, concurrency and slow bodies.** Xorb uploads hold at most 16 global slots and 4
  per (repository, actor); shards at most 4 and 1. The actor's slot is taken first, without
  waiting, and answers `503` with `Retry-After` at its cap, so a writer that trickles bodies
  cannot take every global slot. A CAS body must keep sending: each read extends a 30-second
  deadline, and after 30 seconds an average below 64 KiB/s is refused. Both answer `408`.
- **Decision 4, revocation.** A token is checked against the stored key set, so a revoked key
  stops working on every replica. A positive answer is reused for 1 second
  (`revocationRecheck`), so a CAS upload of many requests does not read the key table on each; a
  revoked key may keep verifying for up to that second. Only positive answers are cached.
- **Decision 4, now live, and the docs wait.** Xet upload is on. `docs/clients/huggingface.md`
  and the UI hint still tell users of `huggingface_hub` 2.x to set `HF_HUB_DISABLE_XET=1`; both
  change in PR 4, after the real-client proof, not before it.

Amended 2026-12-07, after PR 3 shipped and before the real-client proof (SIN-136, PR 3b of the Xet
work). Consume at commit, as decided above, breaks a client that trusts its own cache.

- **Decision 4, the evidence.** `hf_xet` keeps the shards it uploaded in a local cache for three
  weeks (`MDB_SHARD_LOCAL_CACHE_EXPIRATION`, xet-core `constants.rs:19`). The cache is keyed by
  the endpoint, so each Sindri repository has its own, and the client trusts it without asking
  the server (`native.rs:173-233,325-335`). A later upload that partly overlaps an earlier one
  therefore names xorbs it does not send. With consume at commit, those xorbs are gone; with the
  24-hour expiry they are gone too. The client gets a 400, and a 400 is fatal to it. Its retry
  wrapper never retries a 4xx (`retry_wrapper.rs:586`), and it ignores `Retry-After`. The only
  fix on the user's side is deleting `HF_XET_CACHE`.
- **Decision 4, the user's decision (2026-12-07): keep what a consumed xorb held, and rebuild
  from the placed file.** The bytes of a consumed xorb are still deleted at commit. The commit
  keeps its **chunk list** and **where each of its chunk ranges landed** in the placed file, and
  a later shard that names the xorb is rebuilt from that file's plaintext. Migration 00027 adds
  three tables, all additive, so a binary from before it never reads them:
  - `hf_xorb_chunks`: the staged row's `chunk_index` as it was, per (repository, xorb hash).
  - `hf_staged_blob_ranges`: written by `StageHFRebuilt` when a rebuild places each term (xorb,
    chunk range, file offset), keyed to the staged blob and dropped with it by cascade.
  - `hf_xorb_ranges`: where `ConsumeHFStaged` promotes those ranges, in its transaction, for the
    blobs the commit placed. The promotion skips nothing a placed range already covers: xet-core
    fragments a new xorb into many short terms, and an older file can be deleted later, so the
    newer file's range is what keeps that knowledge. Identical (xorb, chunks, blob, offset) rows
    are one, by the primary key. A hostile writer could still grow one xorb's rows without
    bound, so the promotion adds nothing to a xorb that already has
    `maxPromotedRangesPerXorb` (4096) ranges in the repository. `CopyHFStagedXorbChunks` copies
    the chunk lists in the same transaction, before the xorb rows are deleted, and on a list
    that is already kept it refreshes `created_at` (see the purge below).
  - The consume runs **detached** from the request (`context.WithoutCancel`, 30 s timeout),
    because it now carries knowledge: a client that disconnects after the commit must not lose
    it. A failure is still only logged, and the rows expire.
- **Decision 4, repository scope, not actor scope.** Knowledge is keyed by repository. A xorb
  hash is content, and the file it went into is now repository content, readable by anyone who
  may read the repository (`auth.Authorize` has already run). The same hash in another
  repository is another row: it is never consulted. This is the reason the actor scope of staged
  xorbs does not carry over, and it gives a second actor holding the same cache the same result.
- **Decision 4, placement is checked on every read (I2).** The `hf_placed_blobs` view lists the
  blobs placed in each repository: a `repository_blobs` row, or a `files` row not gone upstream.
  It mirrors those two branches of `ListPlacingRepositories` (the predicate behind
  `CheckPlacement`); the other branches place manifests, which a range never names. A hosted
  Hugging Face commit places through `files`, so `repository_blobs` alone would miss every
  committed file. `ListHFXorbPlacedRanges` and `ListHFXorbKnowledgeCounts` join the view in the
  same statement that reads the ranges, so a range whose file was removed is never returned and
  nothing caches the answer.
- **Decision 4, every chunk is re-hashed.** The rebuild reads the placed file by a bounded range
  read per term and hashes each chunk with `ChunkHash` against the kept chunk list before its
  bytes reach `cas`. The kept list is not trusted for the shard either: `PlanFile` recomputes
  term sizes, verification hashes and the file hash from it exactly as it does for a staged
  index, and the file's sha256 is computed by Sindri. The staged layout of a known xorb is
  synthetic (every chunk stored), only so the plan and `CheckLayout` accept it; reads go to the
  ranges, never to those offsets.
- **Decision 4, bounds.** `HFXorbKnowledge` reads **per term**, not per xorb. The handler passes
  the (xorb, chunk start, chunk end) of every term that names a known xorb, and for each the
  query returns the placed ranges that intersect it, at most `end - start` of them (a minimum
  cover never needs more), the widest overlap first and then the newest, through `unnest` over
  arrays and a `LATERAL` subquery. A first design capped a xorb at its 16 widest ranges; sparse
  edits give one xorb hundreds of short ranges, and the cap dropped the ones a later term
  needed. The rows returned are bounded by the chunks the terms span, and `checkShardWork`
  refuses (413) a shard whose distinct known terms span more than `maxShardIndexChunks`, so the
  read is bounded by the same cap. The adapter merges the ranges of all terms of a xorb into
  one set that `cover` and the reader use. After the lists are fetched, `addKnown` re-sums the
  chunks of every staged and known xorb against the cap and refuses with 413 if they exceed it,
  which closes the race between counting and fetching. The terms are validated
  before the query: a term over a xorb with no kept list, or with `start >= end` or
  `end > chunk_count`, is refused with the 400 cache hint, and the query itself joins
  `hf_xorb_chunks` and limits each term to `least(end, chunk_count) - least(start, chunk_count)`,
  so a client-claimed width never sets the row limit. A shard with more than
  `maxShardKnownTerms` (65536) distinct known terms is refused with 413. `checkShardWork` counts a known xorb's chunks (`HFXorbKnowledgeCounts`, no index read) toward
  `MaxShardChunks` like a staged one, so reusing a cache costs what uploading it would. A xorb
  that is staged by this actor wins over the kept knowledge: one source per xorb.
- **Decision 4, defence against poisoned knowledge.**
  - *A retry-skip records no ranges.* When a shard is retried and its file is already staged
    with the same size, `LinkHFBlobXorbs` runs. It **takes no ranges parameter**, so the
    defence lives in the API and not in a caller passing `nil`. That path rests on a sha256
    claim and never read the terms against the bytes. A range is repository knowledge once the
    file is placed, so only a rebuild Sindri itself produced from the terms may say where they
    landed; otherwise a client could stage a file, claim the terms in a shard, and teach the
    repository ranges that point at the wrong bytes.
  - *A mismatch falls back, and deletes only when confirmed.* When a chunk read does not hash,
    the reader gives up that range for the rest of the request and tries another range that
    covers the chunk. It deletes the range (`DeleteHFXorbRange`, this repository's row only, no
    bytes) only if the failed chunk read **again** from the same range fails the hash again, and
    only for a mismatch, not for a read that failed or ended early. The comparison is against
    a chunk list Sindri copied from a staged xorb whose chunks it had hashed itself, so the
    list is trusted and the file is the suspect. A transient read fault cannot delete good
    knowledge. A chunk no range can supply makes the shard fail as Sindri's fault: a logged
    `500` (`errKnowledgeCorrupt`), which the v2 stream reports with `retryable: true`.
- **Decision 4, the garbage collector.** Ranges hold a foreign key to `blobs`, which is what
  makes the collector's order matter: `internal/gc` deletes a collected blob's ranges (the
  `xorb ranges` step) before the blob row, in the same transaction that deletes its other
  rows. A blob the collector takes is unplaced, so its ranges were already dead. Ranges root
  nothing: no GC mark query reads them, so knowledge never keeps a blob alive. `DeleteExpiredHFStaging` also
  drops ranges whose blob is no longer placed and then chunk lists with no placed range, so
  the tables do not outgrow the files. A chunk list goes only when it is also **more than an
  hour old**. A consume promotes ranges and keeps the list in one transaction, but the
  purge's statements share one snapshot that can predate that commit and see a list with no
  range yet. The copy refreshes `created_at` on conflict, so a list a consume just used is
  never old enough for an older snapshot to take.
- **Decision 4, rollback.** A binary from before migration 00027 does not read the new tables
  but also does not know to delete ranges before a blob. Its collector fails the foreign key on
  a blob that has ranges and skips it, so such blobs **leak until the next upgrade**, with no
  data loss and nothing served wrongly. The migration is backward compatible for one version as
  the working agreement requires.
- **Decision 4, rejected: a TTL of 22 days or more.** Keeping every xorb for as long as the
  client's cache outlasts (three weeks) is a second copy of every Xet upload for that long. The
  bytes are already in the placed file, so the registry's operator would pay double storage for
  nothing the client can use. *This is also why consume at commit stays.*
- **Decision 4, rejected: ask the client to re-upload.** There is no client path for it. A 400
  from the shard route is fatal in `hf_xet`, a 5xx is retried but with the same cached terms,
  and `Retry-After` is ignored. An answer that says "send the xorb again" has no way to reach
  the part of the client that could.
- **Decision 4, rejected: plain consume at commit, as shipped in PR 3.** It is correct for one
  upload and wrong for the next one whose files overlap the first in even a single xorb.
- **Decision 4, what still fails.** Each of these is a `400` that says to clear `HF_XET_CACHE` and
  upload again:
  - an upload whose shard was never committed and whose xorbs have expired (24 hours, plus a
    lease), since nothing was placed to rebuild from;
  - a term naming a xorb whose placed file was later deleted (or marked gone upstream), since
    the view no longer lists it;
  - a term whose chunks are not covered by the placed ranges that intersect it (a partial
    overlap that none of the earlier files holds). Chunks held by ranges of two different files
    are covered.
  The 400 is decided at the edge, before any rebuild, from the staged and kept knowledge
  together (`knownXorb.covers`). A placed file that turns out to disagree with its kept list
  during the rebuild is different: it is Sindri's fault, and a `500`.

Amended 2026-12-08, after the real-client proof (SIN-136, PR 4 of the Xet work). Measured against
`huggingface_hub` 2.6.0 with `hf_xet` 1.8.0 (the current release at the time, 2026-12-08; 2.6 requires `hf_xet` 1.8.0 or
later), `huggingface_hub` 1.33.0 with `hf_xet` 1.6.0 (the oldest 1.33 allows) and
`huggingface_hub` 0.36.2 with `hf_xet` 1.1.10, through `scripts/huggingface-gate.sh`.

- **Decision 4, proven.** `upload_folder`, `upload_file` and `hf upload` work over Xet with no
  `HF_HUB_DISABLE_XET`, and the downloads are byte-equal. A 120 MiB file of mixed content
  uploads as two xorbs. The call order is `xet-write-token`, `GET cas/v1/chunks/default/<hash>`
  (answered 404, the global dedup query), `POST cas/v1/xorb-grants/...` (404, `hf_xet` 1.8 only),
  `POST cas/v1/xorbs/default/<hash>`, `POST cas/v2/shards`, then the commit. The gate also runs
  dedup (same bytes at a new path, a changed first MiB, a second Hub id in the same Sindri
  repository, another actor with the same cache), 1 GiB over Xet at a peak server RSS of about
  62 MiB, and the LFS leg with `HF_HUB_DISABLE_XET=1`.
- **Decision 4, what the clients never send.** No client sent `HEAD /v1/xorbs`, so the open
  question of PR 2 is closed: nothing needs it. No stored xorb carries an `XETB` trailer; each
  parses to exactly its end.
- **Decision 4, LZ4 frames: exactly one frame per chunk, any standard block size, decoded block
  by block into a buffer bounded by the chunk's declared size.** `hf_xet` produces only block-size
  index 4 (64 KiB) and 5 (256 KiB): xet-core encodes chunks of at most 128 KiB with
  `lz4_flex::frame::FrameEncoder::new` and its automatic block size. `huggingface.js`
  (`@huggingface/hub`, `createXorbs.ts` with its vendored `lz4js`) writes index 7 (4 MiB, `bsDefault`)
  for every chunk, so its frames must be accepted; they are not tested here, only accepted. The
  parser walks the payload, requires one frame and nothing after it, refuses reserved bits and
  indexes below 4, and decodes each block itself: `lz4.UncompressBlock` for independent blocks,
  `lz4.UncompressBlockWithDict` with the previous output (up to 64 KiB) for linked ones, a copy
  for a stored block, into one buffer of the header's uncompressed size (at most 128 KiB). A block
  that would pass that size, or a total other than it, is refused. The block-size index then only
  bounds a block's compressed size in the walk. Memory is the chunk's size plus its payload
  whatever the index says. Frame, block and content checksums are not checked: each chunk's BLAKE3
  hash is verified against the xorb afterwards. One frame is still required: the decoder reads
  the payload to its end, so a second frame or any byte after the first frame's end mark is
  refused rather than left unread. (The first version of this PR decoded with `pierrec/lz4`'s
  stream reader, which follows a concatenated second frame; that is how the rule arose.)
  - *Rejected: refusing block-size index 6 and 7.* The first version of this PR did, to cut the
    transient buffer of `pierrec/lz4`'s stream reader (a whole block of the declared size, in two
    pooled buffers) from 4 MiB. It refused every `huggingface.js` upload with `400`, which is a
    client Sindri must serve.
  - *Rejected: leaving the block size to the decompressed-size bound alone, with the stream
    reader.* That bound holds on output, after the decoder has allocated its block buffer.
- **Decision 4, bg4 is in use.** Byte grouping (scheme 2) is what the clients choose for float
  weights: 769 of 1025 chunks in one xorb. The parser's bg4 path is therefore exercised by a real
  vector, `hfxet-1.8.0-bg4.xorb` in `internal/proto/huggingface/xet/testdata`, produced by
  `hf_xet` 1.8.0 (4 chunks, all scheme 2, LZ4 index 4 three times and 5 once) with its input
  alongside.
- **Decision 4, a repeated xorb is answered without draining.** A commit refused with 412 after
  staging, retried with a fresh client cache, sends the xorb again. Sindri answers 200 without
  reading a 40 MiB body, and the client commits. There is no connection reset on loopback.
- **Decision 4, the hint never reaches the user.** After staging expires, a client that reuses
  its cache gets `400` from `POST cas/v2/shards`, and shows only
  `HTTP status client error (400 Bad Request)` with that URL. The hint in the response body is in
  neither the exception nor the client's log under `$HF_HOME/xet/logs`. Removing the endpoint's
  directory under `HF_XET_CACHE` (default `$HF_HOME/xet`) and retrying works. So the remedy is in
  `docs/clients/huggingface.md`, as a command, rather than relying on the response text. The
  hint stays: other clients may show it.
- **Decision 4, token refresh.** `huggingface_hub` 1.33 and 2.6 pass no initial token. `hf_xet`
  fetches every token through `token_refresh_url` (`xet-write-token`) and refreshes 30 seconds
  before `exp` (`REFRESH_BUFFER_SEC` in xet_client `auth.rs`), never in answer to a 401. Forcing
  it with a stale token and an expiry 60 seconds past (`hf_xet.XetSession().new_upload_commit`)
  refreshes before the first CAS call and succeeds. The only way for a client to send an expired
  token is a clock more than the 30-minute token life out, so the docs ask for clocks in sync.
- **Decision 9, 0.36 uploads over LFS.** `huggingface_hub` 0.36.2 offers `xet` in its LFS batch
  request, and uploads over LFS because Sindri answers `basic` or `multipart` (measured with
  `hf_xet` 1.1.10 installed).
- **Decision 4, docs and UI.** `docs/clients/huggingface.md`, `docs/clients/vllm.md`, the README
  and the UI's upload commands no longer say to set `HF_HUB_DISABLE_XET`. The guide gains a Xet
  section with the `cas/v2/shards` remedy, and `docs/upgrading.md` a section for 1.11.
- **Not in scope.** `list_repo_commits` asks `GET api/models/<id>/commits/main`, which answers 404.
  SIN-143 tracks it.

Amended 2026-12-17: the commit history is served (SIN-143).

- **Decision 1, `commits/{rev}`.** `list_repo_commits` reads `GET /api/{type}s/{id}/commits/{rev}`, 50
  commits a page, with the next page in an absolute `Link` on `publicUrl`. A proxy answers 404: Sindri
  has no history of an upstream id, and fetching one would be a new upstream document for a call
  that no download makes.
- **Decision 1, `commits` is not a reserved word.** It is a keyword only after a two-segment id, which
  is the only kind a hosted repository has. *Rejected: reserving it like `refs`.* An id such as
  `acme/commits`, hosted or proxied, would stop being readable on upgrade.
- **Decision 3, the history is `hf_ref_events`.** A commit stores no parent, because its id is a pure
  function of its tree. *Rejected: a parent column on `versions`.* A revert gives an old id again, so
  a commit can have several parents and a walk over them can loop. The events are walked from newest
  to oldest by id, which always ends. A branch created at a commit continues with the move that had
  put that commit on a branch. Where several branches had it, that is the latest one before.
- **Events are matched on the lower-cased package.** An event keeps the spelling its writer used,
  and an id ignores ASCII case. Migration 00032 indexes that form.
- **A name used again starts a new history.** Events outlive a repository and an id. Those from
  before the repository's `created_at`, or before the id was last emptied, are not shown. The removal
  events of a deletion mark that boundary by id, because a time is when a transaction began and a
  commit that waited for the deletion has an earlier one.
- **The author is the recorded actor**, visible to whoever may read the repository, like the
  approver of a promotion in the UI.
- **The commit's description is stored** after its title in the event's message. Before 1.14 it
  was dropped.

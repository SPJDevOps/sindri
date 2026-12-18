# Using Sindri as a Python index: pip, uv, and Poetry

<!-- commands checked by: scripts/pypi-page-gate.sh -->
<!-- commands checked by: scripts/clients-gate.sh -->

Sindri is usable as a private Python index today, for both publishing and installing.
Starting from the [quickstart](../quickstart.md), declare a repository once, in the configuration
file or through the API. PyPI repositories are never auto-created, so a typo in a
`--repository-url` fails loudly instead of silently creating a second index:

```bash
curl -fsS -X POST localhost:8080/api/v1/repositories \
  -H "Authorization: Bearer $SINDRI_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"name":"internal","type":"hosted","protocol":"pypi"}'
```

Publish with twine, and install with pip:

```bash
python -m twine upload \
  --repository-url http://127.0.0.1:8080/pypi/internal/upload \
  -u token -p "$SINDRI_TOKEN" dist/*

pip install --index-url "http://token:$SINDRI_TOKEN@127.0.0.1:8080/pypi/internal/simple/" \
  --trusted-host 127.0.0.1:8080 your-package
```

Or run [`scripts/pypi-twine-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/pypi-twine-gate.sh), which does all of the
above against a checked-in sample package.

To avoid repeating the URLs, `~/.pypirc`:

```ini
[distutils]
index-servers = sindri

[sindri]
repository = http://127.0.0.1:8080/pypi/internal/upload
username = token
password = <your token>
```

## uv

uv sends credentials from the index URL the way pip does. To install into the current
environment:

<!-- pip:uv-install -->
```bash
uv pip install --index-url "http://token:$SINDRI_TOKEN@127.0.0.1:8080/pypi/internal/simple/" your-package
```
<!-- /pip:uv-install -->

For a project, make Sindri uv's default index in `uv.toml`, in the project or in
`~/.config/uv/`. `default = true` replaces pypi.org, so uv asks only Sindri. The shell
writes your token into the file, so keep it out of version control:

<!-- pip:uv-project -->
```bash
cat > uv.toml <<EOF
[[index]]
url = "http://token:$SINDRI_TOKEN@127.0.0.1:8080/pypi/internal/simple/"
default = true
EOF
uv add your-package
```
<!-- /pip:uv-project -->

## Poetry

Add Sindri as the project's primary source, which also stops Poetry from asking pypi.org,
and give Poetry the token once:

<!-- pip:poetry -->
```bash
poetry source add --priority=primary sindri "http://127.0.0.1:8080/pypi/internal/simple/"
poetry config http-basic.sindri token "$SINDRI_TOKEN"
poetry add your-package
```
<!-- /pip:poetry -->

Poetry keeps the token in the system keyring when there is one, and in its `auth.toml`
otherwise. `poetry.lock` records `sindri` as each package's source.

[`scripts/clients-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/clients-gate.sh)
runs these blocks, and podman's, against a server of its own.

Worth knowing before you point real work at it:

- **Every request authenticates**, the index and downloads included. The username is
  ignored; the password is the token. Uploading needs the write role on the repository.
- **Use one virtual index, not `--extra-index-url`.** With two indexes, pip chooses by
  version and not by trust. A virtual repository listing your hosted repository before a
  pypi.org proxy never serves a name you publish from the proxy, whatever version the
  proxy offers. That is the dependency-confusion defence of invariant I5.
- **A published file is immutable.** Re-uploading identical bytes is a no-op while the
  file exists; different bytes under a filename already published is a 409, because
  consumers pin the hash the index advertised. A deleted file's name stays taken too: it
  is refused even with identical bytes. Bump the version to republish. See
  [ADR 13](../adr/0013-pypi-write-time-validation-and-immutable-files.md).
- **Wheels and sdists only** (`.whl`, `.tar.gz`, `.tgz`), and an upload must be
  self-consistent: the filename, the packaged metadata, and twine's form fields have to
  agree on project and version. Build tools satisfy that; a hand-rolled `curl -F` may not.
- **Yanking is an API call.** twine has no yank command, so a publisher yanks through the
  management API; see [Yanking a release](#yanking-a-release). Removing a file outright
  is a `DELETE` on its management API path,
  `/api/v1/repositories/{repo}/packages/{name}/versions/{version}/files/{filename}`.

## Yanking a release

[PEP 592](https://peps.python.org/pep-0592/) lets a publisher withdraw a release from
resolution without deleting it. A yanked file stays installable when a requirement pins
it exactly (`pip install demo==2.0`, which prints pip's yanked warning and the reason),
while `pip install demo` and every range skip it. Existing lockfiles and pinned
deployments keep working, which is the reason to yank instead of delete.

On a hosted repository, a caller with the write role yanks a version with one request. It
yanks every file of the version, as pypi.org does. The body is optional:

```bash
curl -fsS -X POST -H "Authorization: Bearer $SINDRI_TOKEN" -H 'Content-Type: application/json' \
  -d '{"reason":"2.0 leaks a token, use 2.0.1"}' \
  "http://127.0.0.1:8080/api/v1/repositories/internal/pypi/demo-package/2.0/yank"

curl -fsS -X DELETE -H "Authorization: Bearer $SINDRI_TOKEN" \
  "http://127.0.0.1:8080/api/v1/repositories/internal/pypi/demo-package/2.0/yank"   # un-yank
```

The name is normalized as PEP 503 does, so `Demo.Package` and `demo-package` are one
project. The answer is 204, and 404 for an unknown project or version or a repository
that is not a hosted PyPI repository. Yanking again replaces the reason; un-yanking a
version that is not yanked is not an error. The version in the URL is matched as it was
published, character for character: `2.0` does not match a file uploaded as `2.0.0`. Sindri records who yanked and when.

The reason is printed to the terminal of whoever installs, so Sindri refuses one with control characters (tab, newline and escape included) or invalid UTF-8 with a 400. A proxy strips them from an upstream's reason and cuts it at 1,024 bytes; a file stays yanked even when nothing of its reason is left.

The index then carries the yank in both serializations: `data-yanked="reason"` on the
file's link in HTML (an empty value when no reason was given), and `"yanked": "reason"` or
`true` in the JSON of PEP 691, with `false` for every other file. The repository's page in
the web interface marks the version with a yanked pill and the reason.

Yanking changes only that description. No bytes move or are deleted, and no lifecycle
state changes: a yanked artifact approved for `prod` stays approved, and its page shows
both. Un-yank it, or delete its files, if that is not what you want. A repository's
current version in the web interface skips yanked versions.

A **proxy** repository does not yank anything itself. It carries each file's yanked state
from the upstream's index through to its own, so a cached index matches what upstream says,
and a yanked file is still downloadable when pinned. A virtual repository shows whatever
its resolved member shows.

A proxy's yanked state comes from the live upstream index, read when the index is fetched
or refreshed. The web interface's yanked pill and the repository's version rows reflect only
yanks made on hosted repositories, so a version yanked upstream is marked in the index pip
reads and not in the UI. When the upstream index is unavailable, Sindri lists the files it
has cached without yanked marks, because the state it would show is not known.

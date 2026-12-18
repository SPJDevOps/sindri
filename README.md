# Sindri

[![CI](https://github.com/SPJDevOps/sindri/actions/workflows/ci.yml/badge.svg?branch=main&event=push)](https://github.com/SPJDevOps/sindri/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/SPJDevOps/sindri)](https://github.com/SPJDevOps/sindri/releases)
[![License](https://img.shields.io/github/license/SPJDevOps/sindri)](LICENSE)
[![Artifact Hub](https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/sindri)](https://artifacthub.io/packages/search?repo=sindri)

One registry for container images, Python and npm packages, and Hugging Face models, in
a single Go binary that also runs fully air-gapped.

Polyglot teams tend to end up running Harbor for images, Verdaccio for npm, and devpi for
Python, each with its own users, its own backups, and its own idea of what is safe to
deploy. Sindri replaces all three with one server, one configuration file, and one sign-in.
If you run Nexus or Artifactory and are happy with it, Sindri is not trying to replace
it; it is for the team that ended up with three small registries instead of one large one.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/artifact-page-dark.png">
  <img alt="Sindri's page for nginx:1.21.6: approved for dev and staging, 31 critical findings from the scan on publish, and not promoted to prod, because the prod gate refuses anything above high." src="docs/images/artifact-page-light.png">
</picture>

*A real `nginx:1.21.6`, pushed and scanned on publish. It is approved for dev and
staging; promotion to prod was refused by a gate that allows nothing above `high`.*

| If you run | Sindri gives you | Move over with |
|---|---|---|
| Harbor | An OCI registry, Helm charts as OCI artifacts, and a proxy for Docker Hub and ghcr.io | [Migrating from Harbor](https://spjdevops.github.io/sindri/migrate/harbor.html) |
| Verdaccio | An npm registry for npm, pnpm, and yarn, with a proxy for npmjs | [Migrating from Verdaccio](https://spjdevops.github.io/sindri/migrate/verdaccio.html) |
| devpi | A private Python index for twine and pip, with a proxy for pypi.org | [Migrating from devpi](https://spjdevops.github.io/sindri/migrate/devpi.html) |

## Works with

<table>
<tr><th align="left">OCI</th><td align="center"><a href="docs/clients/oci.md"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/assets/logos/docker-dark.svg"><img src="docs/assets/logos/docker.svg" alt="" height="32"></picture><br>docker</a> ✓</td><td align="center"><a href="docs/clients/oci.md#podman"><img src="docs/assets/logos/podman.svg" alt="" height="32"><br>podman</a> ✓</td><td align="center"><a href="docs/clients/oci.md#crane">crane</a> ✓</td><td align="center"><a href="docs/clients/oci.md"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/assets/logos/helm-dark.svg"><img src="docs/assets/logos/helm.svg" alt="" height="32"></picture><br>Helm charts</a> ✓</td><td align="center"><a href="docs/clients/referrers.md"><img src="docs/assets/logos/cosign.svg" alt="" height="32"><br>cosign</a> ✓</td><td align="center"><a href="docs/clients/referrers.md"><img src="docs/assets/logos/oras.svg" alt="" height="32"><br>ORAS</a> ✓</td></tr>
<tr><th align="left">PyPI</th><td align="center"><a href="docs/clients/pip.md"><img src="docs/assets/logos/pypi.svg" alt="" height="32"><br>pip, twine</a> ✓</td><td align="center"><a href="docs/clients/pip.md#uv"><img src="docs/assets/logos/uv.svg" alt="" height="32"><br>uv</a> ✓</td><td align="center"><a href="docs/clients/pip.md#poetry"><img src="docs/assets/logos/poetry.svg" alt="" height="32"><br>Poetry</a> ✓</td></tr>
<tr><th align="left">npm</th><td align="center"><a href="docs/clients/npm.md"><img src="docs/assets/logos/npm.svg" alt="" height="32"><br>npm</a> ✓</td><td align="center"><a href="docs/clients/npm.md"><img src="docs/assets/logos/pnpm.svg" alt="" height="32"><br>pnpm</a> ✓</td><td align="center"><a href="docs/clients/npm.md"><img src="docs/assets/logos/yarn.svg" alt="" height="32"><br>Yarn</a> ✓</td></tr>
<tr><th align="left">Hugging Face</th><td align="center"><a href="docs/clients/huggingface.md"><img src="docs/assets/logos/huggingface.svg" alt="" height="32"><br>huggingface_hub,<br>transformers, datasets</a> ✓</td><td align="center"><a href="docs/clients/vllm.md"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/assets/logos/vllm-dark.png"><img src="docs/assets/logos/vllm.png" alt="" height="32"></picture><br>vLLM</a> ✓</td></tr>
<tr><th align="left">Kubernetes</th><td align="center"><a href="docs/deploy/helm.md"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/assets/logos/helm-dark.svg"><img src="docs/assets/logos/helm.svg" alt="" height="32"></picture><br>Helm chart</a> ✓</td><td align="center"><a href="docs/kubernetes-admission.md"><img src="docs/assets/logos/kubernetes.svg" alt="" height="32"><br>admission webhook</a> ✓</td><td align="center"><a href="docs/gitops.md"><img src="docs/assets/logos/argo.svg" alt="" height="32"><br>Argo CD</a> ✓</td></tr>
<tr><th align="left">Next</th><td align="center"><a href="docs/works-with.md#planned"><picture><source media="(prefers-color-scheme: dark)" srcset="docs/assets/logos/maven-dark.svg"><img src="docs/assets/logos/maven.svg" alt="" height="32"></picture><br>Maven, M16</a> ⏳</td><td align="center"><a href="docs/works-with.md#planned"><img src="docs/assets/logos/go.svg" alt="" height="32"><br>Go modules, M16</a> ⏳</td></tr>
</table>

✓ means a gate script or an integration test runs that tool against a real Sindri; ⏳ is
planned for the milestone named. [Works with](docs/works-with.md)
names the gate behind every ✓. Logos belong to their owners and only name the tools
([sources](docs/assets/logos/SOURCES.md)).

## vLLM, air-gapped

Sindri speaks the Hugging Face Hub's API, so vLLM downloads models from it by setting one
environment variable, `HF_ENDPOINT`. Warm a proxy once from a connected network, or
upload a model you carried in, and a vLLM with no route to the internet serves it from an
empty cache. The gate for this runs vLLM's CPU image on a network with no way out, cuts
Sindri's own upstream, and checks a completion. A vLLM with a warm cache and
`HF_HUB_OFFLINE=1` makes no request at all. See
[Serving models to vLLM from Sindri](https://spjdevops.github.io/sindri/clients/vllm.html).

## The idea

An artifact has one identity, its digest. It is not copied from a `dev` repository to a
`prod` repository as it matures: its approval for each environment changes, and evidence
such as SBOMs and signatures attaches to that identity. So CI and Kubernetes can ask the
question they actually care about. Not "does this image exist?", but **"is exactly this
artifact approved for this environment?"**

That question is one call, and it always answers 200 with a decision, so an admission
controller never has to read a 404 as policy:

```console
$ curl -H "Authorization: Bearer $SINDRI_TOKEN" \
    "$SINDRI/api/v1/decisions?digest=sha256:25dedae0…&environment=prod"
{"digest":"sha256:25dedae0…","environment":"prod","decision":"denied","reason":"not_approved","approvals":[]}

$ curl -H "Authorization: Bearer $SINDRI_TOKEN" \
    "$SINDRI/api/v1/decisions?digest=sha256:25dedae0…&environment=staging"
{"digest":"sha256:25dedae0…","environment":"staging","decision":"approved","reason":"approved",
 "approvals":[{"repository":"platform","actor":"bootstrap","reason":"release 2026.11","at":"2026-11-24T08:34:44Z"}]}
```

## Try it in two minutes

You need Docker. This starts Sindri, Postgres, and a development identity provider, then
pushes an image and opens the web UI:

<!-- readme:start -->
```bash
curl -fsSLO https://raw.githubusercontent.com/SPJDevOps/sindri/main/deploy/quickstart/compose.yaml
export SINDRI_TOKEN=$(openssl rand -hex 16)
docker compose up -d --wait
echo "$SINDRI_TOKEN" | docker login localhost:8080 -u admin --password-stdin
docker pull alpine:3.20
docker tag alpine:3.20 localhost:8080/demo/app:1.0
docker push localhost:8080/demo/app:1.0
open http://localhost:8080/ui/
```
<!-- readme:end -->

On Linux, use `xdg-open` instead of `open`. This setup signs in anyone who opens the
browser, so it is for trying Sindri only. The
[quickstart](https://spjdevops.github.io/sindri/quickstart.html) goes further and
publishes an npm package.

## What you get

- **Protocols:** OCI (Docker images and Helm charts), PyPI, npm, and Hugging Face (models
  and datasets: download, and upload over Xet or LFS).
- **Repositories:** hosted, proxy, and virtual, kept deliberately separate. A proxy can
  never serve a name you publish, which is the defence against dependency confusion.
- **Lifecycle:** stages and promotion that change an artifact's trust status without
  copying its bytes, with gates on evidence and an append-only audit ledger.
- **Signatures:** a promotion gate that verifies cosign and Sigstore signatures, by
  identity or by key. See [Signatures](https://spjdevops.github.io/sindri/signatures.html).
- **Kubernetes admission:** a webhook that refuses to run an image not approved for that
  environment, with each decision recorded and shown in the UI. See
  [Kubernetes admission](https://spjdevops.github.io/sindri/kubernetes-admission.html).
- **Scanning:** with the `-trivy` image and scanning enabled, every hosted image and
  package is scanned on publish, and promotion is refused above a severity you set. Works air-gapped with a
  mirror of Trivy's databases. See
  [Scanning and the severity gate](https://spjdevops.github.io/sindri/scanning.html).
- **Configuration as code:** one YAML file for one team, reconciled on startup, and
  manifests applied from CI when you have many teams.
- **Access:** OpenID Connect sign-in, machine tokens for CI, and role-based access. There
  is no anonymous access.
- **Storage:** a filesystem or any S3-compatible bucket.
- **High availability:** on S3, several replicas behind a load balancer share upload
  sessions, and `serve --api-only` and `--worker-only` split serving from background work.
  See [Several replicas](https://spjdevops.github.io/sindri/deploy/helm.html#several-replicas).
- **Notifications:** webhooks on a new finding and on a promotion. See
  [Notifications](https://spjdevops.github.io/sindri/notifications.html).
- **A read-only web UI** showing each artifact's digest, provenance, evidence, and state,
  limited to what the signed-in person may read.

A whole single-team setup looks like this:

```yaml
repos:
  internal-py: { protocol: pypi, read: [team:dev], write: [team:dev] }   # hosted
  pypi:        { upstream: pypi, read: [authenticated] }                 # proxy, a preset
  python:      { members: [internal-py, pypi], read: [team:dev] }        # virtual

lifecycle:
  stages: [dev, prod]
  gates:
    prod: [sbom, signature]
```

## Documentation

The full documentation is at **<https://spjdevops.github.io/sindri/>**.

- **Use it:** [what Sindri works with](docs/works-with.md),
  [docker, podman, and crane](docs/clients/oci.md),
  [pip, uv, and Poetry](https://spjdevops.github.io/sindri/clients/pip.html),
  [npm, pnpm, and yarn](https://spjdevops.github.io/sindri/clients/npm.html),
  [Hugging Face](https://spjdevops.github.io/sindri/clients/huggingface.html),
  [cosign and oras](https://spjdevops.github.io/sindri/clients/referrers.html), and the
  [configuration reference](https://spjdevops.github.io/sindri/configuration.html)
- **Deploy it:** [Docker Compose](https://spjdevops.github.io/sindri/deploy/compose.html),
  [Kubernetes with Helm](https://spjdevops.github.io/sindri/deploy/helm.html),
  [configuration from git, CI and Argo CD](https://spjdevops.github.io/sindri/gitops.html), and
  [TLS behind a reverse proxy](https://spjdevops.github.io/sindri/deploy/reverse-proxy.html)
- **Run it:** [backups, alerts, and sizing](https://spjdevops.github.io/sindri/operations.html),
  [upgrading](https://spjdevops.github.io/sindri/upgrading.html), and
  [verifying a release](https://spjdevops.github.io/sindri/verify.html)
- **Why it is built this way:** [ARCHITECTURE.md](ARCHITECTURE.md), the
  [decision records](https://spjdevops.github.io/sindri/adr/index.html), and the
  [roadmap](roadmap.md)

## Status

Sindri is young and built by one maintainer, developed since September 2026, with a
release most weeks; see the [releases](https://github.com/SPJDevOps/sindri/releases).
Every change runs against real Postgres and MinIO in CI, every tool in the grid above has
a gate that runs it, and a 3.3 GB push and pull has been verified through a TLS reverse
proxy. Releases are signed keyless and carry SBOMs and build provenance; see
[verifying a release](https://spjdevops.github.io/sindri/verify.html). Try it, and open an issue for whatever breaks
or stops you from switching.

## Roadmap

What comes next, in order. The full plan and the reasons for the order are in
[roadmap.md](roadmap.md#later).

1. **UI views** (v1.15.0): a home page, search, environments, and an artifact's lifecycle
   timeline with what blocks its next stage.
2. **The install story** (v1.16.0): a quickstart that keeps its configuration in files,
   pins its image, declares stages, and takes an image from denied to approved, from
   [an installer's feedback](https://github.com/SPJDevOps/sindri/issues/134).
3. **A fifth protocol, chosen by demand.** Maven, unless adopters ask for Go modules or
   Helm's own repository format first. Helm charts as OCI artifacts work today.

**On request, not scheduled:** npm provenance verification, native Google Cloud Storage
and Azure Blob Storage, OCI cross-repository blob mounts, and Kubernetes CRDs
([ADR 42](https://spjdevops.github.io/sindri/adr/0042-kubernetes-crds-when-an-adopter-asks.html)).

## Contributing and security

See [CONTRIBUTING.md](CONTRIBUTING.md), which also covers running from source. Report
vulnerabilities privately as [SECURITY.md](SECURITY.md) describes, never in a public issue.

## License

Apache License 2.0. See [LICENSE](LICENSE).

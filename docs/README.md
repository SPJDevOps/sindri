# Sindri

Sindri is an artifact repository for OCI images, Python and npm packages, and Hugging
Face models and datasets, shipped as one Go binary. An artifact keeps one identity as it matures: it is not copied
from repository to repository, its approval for each environment changes. CI and
Kubernetes can ask whether exactly this artifact is approved for this environment.

These pages are built from the `docs/` directory of
[the repository](https://github.com/SPJDevOps/sindri), so they are versioned and reviewed
with the code they describe.

- [Quickstart](quickstart.md): a registry with a web UI on one machine, in about two
  minutes.
- [Works with](works-with.md): the tools Sindri works with, and the gate that proves
  each.
- [docker, podman, and crane](clients/oci.md), [pip, uv, and Poetry](clients/pip.md),
  [npm, pnpm, and yarn](clients/npm.md), and [Hugging Face](clients/huggingface.md):
  pointing your clients at Sindri.
- Deploying: [Docker Compose](deploy/compose.md),
  [Kubernetes with Helm](deploy/helm.md), and
  [TLS behind a reverse proxy](deploy/reverse-proxy.md).
- [Configuration from git](gitops.md): `sindri apply` and `diff` from CI, and Argo CD
  with the Helm chart or a hook Job.
- [Operating Sindri](operations.md): backup and restore, garbage collection, metrics and
  alerts, and sizing.
- [Configuration reference](configuration.md): every key `sindri.yaml` accepts, in short
  and long form.
- [Upgrading](upgrading.md): what happens on startup, the behaviour changes in each
  release, and how to roll back.
- [Architecture decision records](adr/index.md): why Sindri is built the way it is, and
  what was rejected.

The design is in
[ARCHITECTURE.md](https://github.com/SPJDevOps/sindri/blob/main/ARCHITECTURE.md), and
what comes next is in
[roadmap.md](https://github.com/SPJDevOps/sindri/blob/main/roadmap.md).

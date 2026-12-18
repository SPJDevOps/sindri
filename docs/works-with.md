# Works with

The tools below work with Sindri. A ✓ means a gate script or an integration test
runs that tool against a real Sindri, and the last column names it, so you can check the
claim or run it yourself. A ⏳ is planned, and names the milestone. A tool that is not
listed may well work, because Sindri implements each protocol's specification, but nothing
proves it yet. If you need one, [open an issue](https://github.com/SPJDevOps/sindri/issues).

Logos belong to their owners and appear only to name the tools. See
[where each comes from](https://github.com/SPJDevOps/sindri/blob/main/docs/assets/logos/README.md).

## OCI: container images and Helm charts

| | Tool | | Proven by |
|---|---|---|---|
| <picture><source media="(prefers-color-scheme: dark)" srcset="assets/logos/docker-dark.svg"><img src="assets/logos/docker.svg" alt="" height="28"></picture> | [docker](clients/oci.md) | ✓ | [`oci-docker-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/oci-docker-gate.sh), [`m8-quickstart-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/m8-quickstart-gate.sh) |
| <img src="assets/logos/podman.svg" alt="" height="28"> | [podman](clients/oci.md#podman) | ✓ | [`clients-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/clients-gate.sh) |
| | [crane](clients/oci.md#crane) | ✓ | [`clients-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/clients-gate.sh), [`migrate-harbor-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/migrate-harbor-gate.sh) |
| <picture><source media="(prefers-color-scheme: dark)" srcset="assets/logos/helm-dark.svg"><img src="assets/logos/helm.svg" alt="" height="28"></picture> | [Helm charts](clients/oci.md) | ✓ | [`TestHelm_ChartRoundTripsThroughHostedOCI`](https://github.com/SPJDevOps/sindri/blob/main/cmd/sindri/helm_integration_test.go) |
| <img src="assets/logos/cosign.svg" alt="" height="28"> | [cosign](clients/referrers.md) | ✓ | [`referrers-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/referrers-gate.sh), [`signature-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/signature-gate.sh) |
| <img src="assets/logos/oras.svg" alt="" height="28"> | [ORAS](clients/referrers.md) | ✓ | [`referrers-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/referrers-gate.sh) |

## PyPI

| | Tool | | Proven by |
|---|---|---|---|
| <img src="assets/logos/pypi.svg" alt="" height="28"> | [pip and twine](clients/pip.md) | ✓ | [`pypi-twine-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/pypi-twine-gate.sh), [`pypi-page-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/pypi-page-gate.sh) |
| <img src="assets/logos/uv.svg" alt="" height="28"> | [uv](clients/pip.md#uv) | ✓ | [`clients-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/clients-gate.sh) |
| <img src="assets/logos/poetry.svg" alt="" height="28"> | [Poetry](clients/pip.md#poetry) | ✓ | [`clients-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/clients-gate.sh) |

## npm

| | Tool | | Proven by |
|---|---|---|---|
| <img src="assets/logos/npm.svg" alt="" height="28"> | [npm](clients/npm.md) | ✓ | [`npm-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/npm-gate.sh) |
| <img src="assets/logos/pnpm.svg" alt="" height="28"> | [pnpm](clients/npm.md) | ✓ | [`npm-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/npm-gate.sh) |
| <img src="assets/logos/yarn.svg" alt="" height="28"> | [Yarn](clients/npm.md) | ✓ | [`npm-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/npm-gate.sh) |

## Hugging Face: models and datasets

| | Tool | | Proven by |
|---|---|---|---|
| <img src="assets/logos/huggingface.svg" alt="" height="28"> | [huggingface_hub, transformers, datasets](clients/huggingface.md) | ✓ | [`huggingface-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/huggingface-gate.sh) |
| <picture><source media="(prefers-color-scheme: dark)" srcset="assets/logos/vllm-dark.png"><img src="assets/logos/vllm.png" alt="" height="28"></picture> | [vLLM, air-gapped](clients/vllm.md) | ✓ | [`vllm-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/vllm-gate.sh), [`vllm-kind-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/vllm-kind-gate.sh) |

## Kubernetes

| | Tool | | Proven by |
|---|---|---|---|
| <picture><source media="(prefers-color-scheme: dark)" srcset="assets/logos/helm-dark.svg"><img src="assets/logos/helm.svg" alt="" height="28"></picture> | [Sindri's Helm chart](deploy/helm.md) | ✓ | [`helm-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/helm-gate.sh), [`ha-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/ha-gate.sh) |
| <img src="assets/logos/kubernetes.svg" alt="" height="28"> | [Admission webhook](kubernetes-admission.md) | ✓ | [`admission-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/admission-gate.sh) |
| <img src="assets/logos/argo.svg" alt="" height="28"> | [Argo CD](gitops.md) | ✓ | [`gitops-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/gitops-gate.sh) |

## Planned

| | Protocol | | When |
|---|---|---|---|
| <picture><source media="(prefers-color-scheme: dark)" srcset="assets/logos/maven-dark.svg"><img src="assets/logos/maven.svg" alt="" height="28"></picture> | Maven | ⏳ | M16, the fifth protocol: Maven by default |
| <img src="assets/logos/go.svg" alt="" height="28"> | Go modules | ⏳ | M16, if adopters ask for it before Maven |

The [roadmap](https://github.com/SPJDevOps/sindri/blob/main/roadmap.md#later) says how
the fifth protocol is chosen.

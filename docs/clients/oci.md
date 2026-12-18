# Using docker, podman, and crane

<!-- commands checked by: scripts/clients-gate.sh -->

Sindri is an OCI registry: any client that speaks the
[distribution specification](https://github.com/opencontainers/distribution-spec) can push
to it and pull from it. Pushing to a path creates a hosted repository for it, so
container images need no declaration in the configuration file.

Every request authenticates. The user name is ignored, and the password is your token:
the bootstrap token, a machine token, or a token from your identity provider. The
examples use `127.0.0.1:8080` over plain HTTP, as the [quickstart](../quickstart.md) does;
behind TLS, drop the flags that allow plain HTTP.

## docker

```bash
echo "$SINDRI_TOKEN" | docker login 127.0.0.1:8080 -u token --password-stdin
docker tag alpine:3.20 127.0.0.1:8080/demo/app:1.0
docker push 127.0.0.1:8080/demo/app:1.0
docker pull 127.0.0.1:8080/demo/app:1.0
```

docker allows plain HTTP to `localhost` and `127.0.0.1` only. For any other host
without TLS, list it under `insecure-registries` in the daemon's configuration.

## podman

<!-- oci:podman -->
```bash
echo "$SINDRI_TOKEN" | podman login 127.0.0.1:8080 -u token --password-stdin --tls-verify=false
podman tag docker.io/library/alpine:3.20 127.0.0.1:8080/demo/app:1.0
podman push --tls-verify=false 127.0.0.1:8080/demo/app:1.0
podman pull --tls-verify=false 127.0.0.1:8080/demo/app:1.0
```
<!-- /oci:podman -->

## crane

crane has no daemon: it copies between registries and writes pulled images to a file.

<!-- oci:crane -->
```bash
echo "$SINDRI_TOKEN" | crane auth login 127.0.0.1:8080 -u token --password-stdin
crane copy --insecure alpine:3.20 127.0.0.1:8080/demo/app:1.1
crane pull --insecure 127.0.0.1:8080/demo/app:1.1 image.tar
```
<!-- /oci:crane -->

Helm charts are OCI artifacts too. After
`helm registry login 127.0.0.1:8080 --username token --password-stdin --plain-http`,
`helm push chart.tgz oci://127.0.0.1:8080/charts --plain-http` publishes a chart and
`helm pull oci://127.0.0.1:8080/charts/NAME --version VERSION --plain-http` fetches it.
To sign images and attach SBOMs, see
[cosign and oras](referrers.md).

[`scripts/clients-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/clients-gate.sh)
runs the podman and crane blocks against a server of its own, and
[`scripts/oci-docker-gate.sh`](https://github.com/SPJDevOps/sindri/blob/main/scripts/oci-docker-gate.sh)
does the same for docker.

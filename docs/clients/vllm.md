# Serving models to vLLM from Sindri (air-gapped)

<!-- commands checked by: scripts/vllm-gate.sh -->
<!-- commands checked by: scripts/vllm-kind-gate.sh -->
<!-- The gate runs every block below that sits between vllm markers exactly as written, -->
<!-- in a Docker network with no route to the internet, and parses the Kubernetes YAML. -->

vLLM downloads its models from the Hugging Face Hub, and Sindri serves the Hub's API. Point
vLLM at a Sindri repository with one environment variable, and a server with no internet
access serves models that were carried in once. This page covers the vLLM side. The
repositories and the upload protocol are on the
[Hugging Face page](huggingface.md).

You need a Sindri server with a Hugging Face repository, as set up there:

```yaml
publicUrl: http://localhost:8080

repos:
  internal-models: { protocol: huggingface }                  # hosted: models you upload
  hf:              { upstream: huggingface }                  # proxy of huggingface.co
  models:          { members: [internal-models, hf] }         # virtual: what vLLM reads
```

Every example below is complete and runs as written against that setup, with Docker and a
Sindri token in `SINDRI_TOKEN`. They use vLLM's CPU image and a 135-million-parameter model,
so you can try them without a GPU. On a GPU host use `vllm/vllm-openai` instead, add
`--gpus all --ipc=host`, and drop the CPU flags (`--dtype`, `--enforce-eager`,
`VLLM_CPU_KVCACHE_SPACE`, `--cap-add SYS_NICE` and `--security-opt seccomp=unconfined`).
The same blocks run a real model: set `MODEL`, the `NAME` you upload it under, and
`DTYPE=bfloat16`, which a 3-billion-parameter model needs to fit in 12 GB on CPU.

## What vLLM asks the server

On the first start of a model, vLLM 0.34 makes these requests, in this order:

1. `GET /api/agent-harnesses`. Sindri answers `401` to it: there is no anonymous route, and
   this one carries no credential. vLLM carries on, and logs nothing. You can ignore the
   `401` in the server log.
2. `GET /api/models/{id}`, of which only `sha` is read.
3. `GET /api/models/{id}/tree/{revision}`, once with `recursive=true` and once with
   `recursive=false`.
4. `GET /api/models/{id}/revision/{revision}`.
5. `HEAD` and `GET` of `resolve/main/model.safetensors`, with `Range: bytes=0-100000`. A range
   on a branch name must answer `206`, and Sindri does.
6. `HEAD` and `GET` of **every other file in the repository**, nested paths such as `runs/...`
   included, and then the weights themselves.

vLLM does not use `paths-info`, `refs`, `whoami-v2` or Xet. With a warm cache and
`HF_HUB_OFFLINE=1` it makes no requests at all. Without `HF_HUB_OFFLINE`, it makes about a
dozen on every start, to check that its cached revision is still the branch's head.

## Serving a model

Point vLLM at the virtual repository and give it a token with read access. `HF_ENDPOINT` is
read by `huggingface_hub` inside the container, so it goes in with `-e`:

<!-- vllm:serve -->
```bash
MODEL="${MODEL:-HuggingFaceTB/SmolLM2-135M-Instruct}"
DTYPE="${DTYPE:-float32}"   # bfloat16 halves the memory a larger model needs on CPU
VLLM_IMAGE="${VLLM_IMAGE:-vllm/vllm-openai-cpu:v0.34.0}"
SINDRI_TOKEN="${SINDRI_TOKEN:?set SINDRI_TOKEN to a Sindri token with read access}"

# On Linux, Sindri must listen on an address the Docker bridge can reach, not only on
# 127.0.0.1, for host.docker.internal to work. Docker Desktop reaches a loopback Sindri.
docker rm -f vllm >/dev/null 2>&1 || true
docker run -d --name vllm \
  --security-opt seccomp=unconfined --cap-add SYS_NICE --shm-size=2g \
  --add-host host.docker.internal:host-gateway \
  -p 8000:8000 \
  -v vllm-models:/root/.cache/huggingface \
  -e HF_ENDPOINT=http://host.docker.internal:8080/huggingface/models \
  -e HF_TOKEN="$SINDRI_TOKEN" \
  -e VLLM_NO_USAGE_STATS=1 -e DO_NOT_TRACK=1 \
  -e VLLM_CPU_KVCACHE_SPACE=1 \
  "$VLLM_IMAGE" "$MODEL" --dtype "$DTYPE" --max-model-len 512 --enforce-eager

# The first start downloads the model through Sindri, which takes about a minute.
# Wait up to 10 minutes. The parentheses run the wait in a subshell, so a failure
# stops here without closing your terminal.
(
  for _ in $(seq 1 120); do
    curl -sf http://localhost:8000/health >/dev/null && exit 0
    docker inspect -f '{{.State.Running}}' vllm | grep -q true || { docker logs --tail 50 vllm; exit 1; }
    sleep 5
  done
  echo "vLLM was not healthy after 10 minutes" >&2; docker logs --tail 50 vllm; exit 1
) &&
curl -sf http://localhost:8000/v1/completions -H 'Content-Type: application/json' \
  -d "{\"model\": \"$MODEL\", \"prompt\": \"The capital of France is\", \"max_tokens\": 8, \"temperature\": 0}"
```
<!-- /vllm:serve -->

`host.docker.internal` is how a container reaches a Sindri running on the same Docker host.
Elsewhere, use the address your clients use. Each repository is one path segment, so the
endpoint is `/huggingface/models`, the virtual repository's name, and not the Hub's own
`/`. vLLM's cache in the `vllm-models` volume now holds the model.

These environment variables matter:

| Variable | What it does |
|---|---|
| `HF_ENDPOINT` | The Sindri repository to download from. Read once, when `huggingface_hub` is imported, so set it before the process starts. |
| `HF_TOKEN` | A Sindri token with read access. Sindri has no anonymous access. Pass it from a Secret, never in an image. |
| `HF_HUB_OFFLINE` | `1` makes no request at all and reads the cache only. Set it once the cache is seeded. |
| `HF_HOME` | Where the cache lives. In the vLLM images it is `/root/.cache/huggingface`. `--download-dir` moves only the weights. |
| `VLLM_NO_USAGE_STATS` | `1` stops vLLM reporting to `stats.vllm.ai`, which it does by default. `DO_NOT_TRACK=1` does the same. |

Pin a model to a commit with `--revision <40-character commit id>` on the vLLM command line.
A branch can move, a commit cannot. Sindri's commit id for a model you uploaded is in the
output of `hf upload`, and for a proxied model it is the Hub's.

## Getting models in

There are three ways, and you can mix them in one virtual repository.

**Carry and upload (recommended).** Download the model on a connected machine, carry the
directory across, and upload it into the hosted repository. The model is then yours: it is
there whatever happens to the Hub, and you can put it through
[promotion gates](#gating-models-before-production). On the connected side:

<!-- vllm:download -->
```bash
MODEL="${MODEL:-HuggingFaceTB/SmolLM2-135M-Instruct}"

# The files vLLM loads: configuration, tokenizer, chat template, weights. Many repositories
# also carry ONNX, GGUF or PyTorch .bin copies of the same weights, which vLLM never reads.
hf download "$MODEL" --local-dir ./model-dir \
  --include "*.json" --include "*.txt" --include "*.jinja" --include "*.model" \
  --include "*.tiktoken" --include "*.py" --include "*.safetensors"
```
<!-- /vllm:download -->

On the disconnected side, upload it. Upload goes to the hosted repository itself, not the
virtual one, and needs `HF_HUB_DISABLE_XET=1` until Xet upload is served in v1.11.0. It
goes through the address in Sindri's `publicUrl`, such as your Ingress host, because
Sindri's answers carry URLs built from it. Downloads have no such rule, so vLLM in a
cluster can read through the Service address:

<!-- vllm:upload -->
```bash
SINDRI_TOKEN="${SINDRI_TOKEN:?set SINDRI_TOKEN to a Sindri token with write access}"
NAME="${NAME:-acme/smollm2}"   # the name vLLM will ask for

export HF_ENDPOINT=http://localhost:8080/huggingface/internal-models
export HF_TOKEN="$SINDRI_TOKEN"
export HF_HUB_DISABLE_XET=1

hf upload "$NAME" ./model-dir --quiet
```
<!-- /vllm:upload -->

Serve it with the block above and `MODEL=acme/smollm2`. The hosted `acme/` organisation is
now claimed by that repository, so a proxy member of the virtual repository never answers for
`acme/anything` ([dependency confusion](huggingface.md#hosted-organisations-and-dependency-confusion)).

**Repeatable transfers.** Carrying a directory by hand works for one model. To bring models
across regularly, with each request tied to an identity and approved before anything
moves, use a transfer tool on the connected side. Fridr's
[Bifröst](https://www.fridr.io/docs/bifrost) (commercial) is one: it fetches Hugging Face
models, among other formats, and moves them across the gap. Sindri depends on no such tool.
Whatever brings the directory across, the upload above puts it into Sindri.

**Warm the proxy.** The first start of a model through the virtual repository fetches it from
the Hub and keeps it. The block under "Serving a model" does this with
`HuggingFaceTB/SmolLM2-135M-Instruct`. Run it once on a connected network, and from then on
the model comes from Sindri's cache. A cached file is checked against the Hub's hash as it
streams in and is never cached if it does not match. Start the model once for every revision
you need.

To warm the proxy without starting vLLM, download the **whole** repository through it, as in
`HF_ENDPOINT=http://localhost:8080/huggingface/models hf download <model>`, not a subset.
Besides configuration and weights, vLLM reads files such as `README.md` and
`.gitattributes`. Once the upstream is gone, a request for a file the cache lacks makes
Sindri try the Hub and answer `502`. vLLM carries on without the file, but the attempt is
what an air-gapped network's logs show.

The script below does something else: it seeds a vLLM cache straight from Sindri, with
only the files vLLM loads:

<!-- vllm:preseed -->
```python
import os

# Before any Hugging Face import: these are read once, at import time.
os.environ["HF_ENDPOINT"] = "http://localhost:8080/huggingface/models"
os.environ["HF_TOKEN"] = os.environ["SINDRI_TOKEN"]  # a token with read access
os.environ["HF_HOME"] = "./seeded-cache"

from huggingface_hub import HfApi, snapshot_download

model = "HuggingFaceTB/SmolLM2-135M-Instruct"
commit = HfApi().model_info(model).sha
# The files vLLM loads for most models: configuration, tokenizer, chat template, weights.
print(snapshot_download(model, revision=commit,
                        allow_patterns=["*.json", "*.txt", "*.jinja", "*.model", "*.tiktoken",
                                        "*.py", "*.safetensors"]))
print("pin vLLM to --revision", commit)
```
<!-- /vllm:preseed -->

The same script seeds a volume that vLLM mounts, which is what the init container below does.
A cache seeded by commit id is found by vLLM only when it is started with that id as
`--revision`: without it vLLM looks for the branch `main` in the cache, which a download by
commit id does not write.
It asks for the files vLLM loads for most models. A model with other file types, such as
`.bin` weights, needs its patterns added. After the proxy's `ttl`, Sindri re-checks a branch
name against the Hub, and serves its cached answer if the Hub is unreachable. A commit id is
never re-checked.

**Warm cache, no server.** A cache seeded by either route can be copied to hosts that have no
route to Sindri either. Mount it and set `HF_HUB_OFFLINE=1`:

<!-- vllm:offline -->
```bash
MODEL="${MODEL:-HuggingFaceTB/SmolLM2-135M-Instruct}"
DTYPE="${DTYPE:-float32}"   # bfloat16 halves the memory a larger model needs on CPU
VLLM_IMAGE="${VLLM_IMAGE:-vllm/vllm-openai-cpu:v0.34.0}"

docker rm -f vllm >/dev/null 2>&1 || true
docker run -d --name vllm \
  --security-opt seccomp=unconfined --cap-add SYS_NICE --shm-size=2g \
  -p 8000:8000 \
  -v vllm-models:/root/.cache/huggingface \
  -e HF_HUB_OFFLINE=1 \
  -e VLLM_NO_USAGE_STATS=1 -e DO_NOT_TRACK=1 \
  -e VLLM_CPU_KVCACHE_SPACE=1 \
  "$VLLM_IMAGE" "$MODEL" --dtype "$DTYPE" --max-model-len 512 --enforce-eager

# Wait up to 10 minutes. The parentheses run the wait in a subshell, so a failure
# stops here without closing your terminal.
(
  for _ in $(seq 1 120); do
    curl -sf http://localhost:8000/health >/dev/null && exit 0
    docker inspect -f '{{.State.Running}}' vllm | grep -q true || { docker logs --tail 50 vllm; exit 1; }
    sleep 5
  done
  echo "vLLM was not healthy after 10 minutes" >&2; docker logs --tail 50 vllm; exit 1
) &&
curl -sf http://localhost:8000/v1/completions -H 'Content-Type: application/json' \
  -d "{\"model\": \"$MODEL\", \"prompt\": \"The capital of France is\", \"max_tokens\": 8, \"temperature\": 0}"
```
<!-- /vllm:offline -->

This container makes no request to anything, Sindri included.

## On Kubernetes

A Deployment that reads from Sindri has four parts: the settings in a ConfigMap, the token in
a Secret, a PersistentVolumeClaim for the cache, and an **init container that seeds the
cache**. The init container downloads from Sindri, and the vLLM container runs with
`HF_HUB_OFFLINE=1`, so the server makes no request while it is serving and a restart never
waits on Sindri. `/dev/shm` is an in-memory `emptyDir`, because the default 64 MiB shared
memory is too small for vLLM's workers.

<!-- vllm:k8s-deployment -->
```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: vllm-config
data:
  HF_ENDPOINT: http://sindri.sindri.svc.cluster.local:8080/huggingface/models
  VLLM_NO_USAGE_STATS: "1"
  DO_NOT_TRACK: "1"
---
apiVersion: v1
kind: Secret
metadata:
  name: sindri-token
type: Opaque
stringData:
  token: replace-with-a-sindri-token-with-read-access
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: vllm-hf-cache
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 50Gi
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: vllm
spec:
  replicas: 1
  strategy:
    type: Recreate   # a ReadWriteOnce volume can be mounted by one Pod at a time
  selector:
    matchLabels:
      app: vllm
  template:
    metadata:
      labels:
        app: vllm
    spec:
      initContainers:
        - name: seed-cache
          image: vllm/vllm-openai:v0.34.0
          command: ["hf", "download", "acme/smollm2", "--revision", "0123456789abcdef0123456789abcdef01234567",
                    "--include", "*.json", "--include", "*.txt", "--include", "*.jinja",
                    "--include", "*.model", "--include", "*.tiktoken", "--include", "*.py",
                    "--include", "*.safetensors"]
          envFrom:
            - configMapRef:
                name: vllm-config
          env:
            - name: HF_TOKEN
              valueFrom:
                secretKeyRef:
                  name: sindri-token
                  key: token
          volumeMounts:
            - name: hf-cache
              mountPath: /root/.cache/huggingface
      containers:
        - name: vllm
          image: vllm/vllm-openai:v0.34.0
          args: ["acme/smollm2", "--revision", "0123456789abcdef0123456789abcdef01234567"]
          envFrom:
            - configMapRef:
                name: vllm-config
          env:
            - name: HF_HUB_OFFLINE
              value: "1"
          ports:
            - containerPort: 8000
          readinessProbe:
            httpGet:
              path: /health
              port: 8000
            periodSeconds: 10
          resources:
            limits:
              nvidia.com/gpu: 1
          volumeMounts:
            - name: hf-cache
              mountPath: /root/.cache/huggingface
            - name: dshm
              mountPath: /dev/shm
      volumes:
        - name: hf-cache
          persistentVolumeClaim:
            claimName: vllm-hf-cache
        - name: dshm
          emptyDir:
            medium: Memory
            sizeLimit: 2Gi
```
<!-- /vllm:k8s-deployment -->

Replace the commit id with your model's, and the Secret's value with a real token, or create
the Secret with `kubectl create secret generic sindri-token --from-literal=token=...` and
drop it from the file. The init container finishes in seconds once the PVC holds the
revision.

On a cluster with no GPU, use `vllm/vllm-openai-cpu` for both containers, remove the
`nvidia.com/gpu` limit, and set `VLLM_CPU_KVCACHE_SPACE` (in GiB) on the `vllm` container.
Without it, CPU vLLM sizes its KV cache at about 90% of the node's memory and fails to start
when anything else runs there.

### Keeping vLLM on Sindri

Offline settings fail closed only as long as the process obeys them. A NetworkPolicy makes the
network do it. This one lets the vLLM pods talk to Sindri and to the cluster DNS, and
nothing else:

<!-- vllm:k8s-networkpolicy -->
```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: vllm-egress-sindri-only
spec:
  podSelector:
    matchLabels:
      app: vllm
  policyTypes: [Egress]
  egress:
    - to:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: sindri
          podSelector:
            matchLabels:
              app.kubernetes.io/name: sindri
      ports:
        - protocol: TCP
          port: 8080
    - to:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: kube-system
          podSelector:
            matchLabels:
              k8s-app: kube-dns
      ports:
        - protocol: UDP
          port: 53
        - protocol: TCP
          port: 53
```
<!-- /vllm:k8s-networkpolicy -->

Adjust the namespace and labels to where your Sindri runs. A cluster with NodeLocal DNSCache
sends DNS to `169.254.20.10` on the node, which the `kube-dns` rule above does not match: add
`- to: [{ipBlock: {cidr: 169.254.20.10/32}}]` with the same two DNS ports. A Sindri outside the
cluster, or behind an Ingress, is not a Pod the selectors can name: replace its rule with an
`ipBlock` for the address clients reach it at, and port 8080 or the Ingress's own port. If you also filter egress at a
firewall or proxy, these are the hosts a vLLM process may try to reach, from the requests
observed in vLLM 0.34:

| Host | Why | What stops it |
|---|---|---|
| `stats.vllm.ai` | Usage statistics, on by default | `VLLM_NO_USAGE_STATS=1` |
| `huggingface.co` and `*.hf.co` | The Hub and its CDN, if `HF_ENDPOINT` is unset or wrong | `HF_ENDPOINT`, `HF_HUB_OFFLINE=1` |
| ModelScope | Only with `VLLM_USE_MODELSCOPE` | Leave it unset |
| `s3://` and Run:ai model URIs | Only when you name one as the model | Name a Sindri repository |
| OTLP collectors | Only with an OpenTelemetry endpoint set | Leave it unset |

vLLM's runtime does not hard-code `huggingface.co`. A vLLM that reaches it was told to, or
was given no endpoint.

## Gating models before production

A model is a commit in a hosted repository, and a commit is one subject for
[lifecycle promotion](../configuration.md#lifecycle): you promote a whole commit from one stage
to the next, and a gate can require approval, attached evidence or a signature before it
moves. Run production vLLM against a stage that only holds approved commits, and your data
scientists against the one that holds everything. A commit is not scanned in this release, so
use `approval` gates and evidence attached by other means (see
[Hosted repositories and lifecycle](huggingface.md#hosted-repositories-and-lifecycle)).

Pin production to a commit with `--revision`. Then a model that is uploaded under the same
name later changes nothing a running service reads.

## What has been verified

Each run below wiped vLLM's local model cache first, so every byte vLLM loaded came from
Sindri, not from an earlier download. vLLM had no route to the internet in any of them.

**A team's Sindri on its own network.** A Sindri behind a TLS reverse proxy, reached by its
internal DNS name. vLLM ran on a Docker network whose only way out was to that server:
huggingface.co, stats.vllm.ai and any other address were unreachable. The model was
Qwen2.5-3B-Instruct, which the Hub ships as `model.safetensors.index.json` and two shards,
5.8 GB in all. vLLM 0.34.0, CPU image, `bfloat16`.

| Step | Time | Sindri's peak memory |
|---|---|---|
| `hf upload` into the hosted repository | 409 s | 81 MiB |
| vLLM serves the uploaded model, empty cache to healthy | 414 s | 88 MiB |
| vLLM serves the model through the proxy, first fetch from the Hub | 844 s | 54 MiB |
| The same, with Sindri's upstream cut, empty vLLM cache | 438 s | 44 MiB |

With the upstream cut, a model Sindri had not cached answered `502`, and the cached one
served without error.

**Kubernetes.** On kind with Calico, which enforces NetworkPolicy, and Sindri installed from
the [Helm chart](../deploy/helm.md), the blocks of this page ran as written:

- the download and upload put the model into the hosted repository;
- the NetworkPolicy left a vLLM pod able to reach Sindri and nothing else, while a pod it
  does not select could reach huggingface.co;
- the Deployment's init container filled an empty PVC from Sindri, and vLLM served a
  completion offline;
- a replacement Pod on the same PVC served again.

The only changes were for a cluster with no GPU: the CPU image, no GPU limit, and
`VLLM_CPU_KVCACHE_SPACE`. `scripts/vllm-kind-gate.sh` repeats this run.

## Troubleshooting

Check what Sindri answers for the model, with the token vLLM uses:

<!-- vllm:check -->
```bash
SINDRI_TOKEN="${SINDRI_TOKEN:?set SINDRI_TOKEN to a Sindri token with read access}"
MODEL="${MODEL:-HuggingFaceTB/SmolLM2-135M-Instruct}"

curl -sf -H "Authorization: Bearer $SINDRI_TOKEN" \
  "http://localhost:8080/huggingface/models/api/models/$MODEL/revision/main"
```
<!-- /vllm:check -->

- **`401` or `Invalid credentials` from the Hub client.** `HF_TOKEN` is unset or not a Sindri
  token. A `401` on `/api/agent-harnesses` is expected and harmless.
- **`Repository Not Found` for a model that exists.** Sindri answers `404` for a repository
  the token may not read, and for a model that its hosted organisation shadows: the name
  `acme/anything` is answered by the hosted repository only. Check the model's organisation
  against your hosted repositories.
- **The server tries `huggingface.co` anyway.** `HF_ENDPOINT` was not set in the process that
  imports `huggingface_hub`. In Python, set `os.environ` before the import. In a container,
  use `-e`, not a shell variable that is not exported.
- **`Invalid HF URI: ... Unrecognized host` from `hf upload`.** The upload went to an
  address other than Sindri's `publicUrl`, a port-forward for example. Set `HF_ENDPOINT` to
  `<publicUrl>/huggingface/<repository>`.
- **A long wait on an air-gapped start.** vLLM is retrying a host it cannot reach, usually
  `stats.vllm.ai`. Set `VLLM_NO_USAGE_STATS=1`.
- **`Connection refused` to Sindri from the container.** `host.docker.internal` reaches a
  server that listens on the Docker host. A Sindri on `127.0.0.1` is reachable from Docker
  Desktop. On Linux, make Sindri listen on an address the container's bridge can reach and
  add `--add-host host.docker.internal:host-gateway`.
- **A proxied model is slow the first time.** The first request fetches the files from the
  Hub, one at a time, and streams them to vLLM. The second start is from the cache.
- **`No space left on device` in `/dev/shm`.** Give the Pod an in-memory `emptyDir` as above,
  or `--shm-size` on Docker.

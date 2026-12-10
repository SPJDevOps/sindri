# Shared by the kind gates (helm-gate.sh, vllm-kind-gate.sh): throwaway Postgres
# and MinIO in the deps namespace, standing in for the ones an operator brings.
# Source it, then call kind_deps with KUBECONFIG set. It exports DATABASE_URL,
# S3_ENDPOINT, S3_ACCESS_KEY_ID, S3_SECRET_ACCESS_KEY and SINDRI_TOKEN, the
# variables docs/deploy/helm.md's install block reads.

POSTGRES_IMAGE="postgres:18-alpine@sha256:0115267ab5a509022df9319c77be365cef335adb71556c75f60f5360ee247e71"
# The same pin as internal/testsupport; see ADR 11.
MINIO_IMAGE="bitnamilegacy/minio:2025.7.23-debian-12-r5"

# The body is not indented: its heredoc's closing YAML must start the line.
kind_deps() {
echo "== starting throwaway Postgres and MinIO"
PG_PASSWORD="$(openssl rand -hex 16)"
S3_SECRET="$(openssl rand -hex 16)"
kubectl create namespace deps >/dev/null
kubectl -n deps apply -f - >/dev/null <<YAML
apiVersion: apps/v1
kind: Deployment
metadata: {name: postgres}
spec:
  selector: {matchLabels: {app: postgres}}
  template:
    metadata: {labels: {app: postgres}}
    spec:
      containers:
        - name: postgres
          image: ${POSTGRES_IMAGE}
          env:
            - {name: POSTGRES_USER, value: sindri}
            - {name: POSTGRES_PASSWORD, value: ${PG_PASSWORD}}
            - {name: POSTGRES_DB, value: sindri}
          ports: [{containerPort: 5432}]
          readinessProbe:
            exec: {command: [pg_isready, -U, sindri, -d, sindri]}
            periodSeconds: 2
---
apiVersion: v1
kind: Service
metadata: {name: postgres}
spec:
  selector: {app: postgres}
  ports: [{port: 5432}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: minio}
spec:
  selector: {matchLabels: {app: minio}}
  template:
    metadata: {labels: {app: minio}}
    spec:
      containers:
        - name: minio
          image: ${MINIO_IMAGE}
          env:
            - {name: MINIO_ROOT_USER, value: gate-access-key}
            - {name: MINIO_ROOT_PASSWORD, value: ${S3_SECRET}}
            - {name: MINIO_DEFAULT_BUCKETS, value: sindri-blobs}
          ports: [{containerPort: 9000}]
          readinessProbe:
            httpGet: {path: /minio/health/ready, port: 9000}
            periodSeconds: 2
---
apiVersion: v1
kind: Service
metadata: {name: minio}
spec:
  selector: {app: minio}
  ports: [{port: 9000}]
YAML
kubectl -n deps rollout status deployment/postgres --timeout=300s >/dev/null
kubectl -n deps rollout status deployment/minio --timeout=300s >/dev/null

export DATABASE_URL="postgres://sindri:${PG_PASSWORD}@postgres.deps.svc:5432/sindri?sslmode=disable"
export S3_ENDPOINT="http://minio.deps.svc:9000"
export S3_ACCESS_KEY_ID="gate-access-key"
export S3_SECRET_ACCESS_KEY="${S3_SECRET}"
SINDRI_TOKEN="$(openssl rand -hex 32)"
export SINDRI_TOKEN
}

# wait_ingress_webhook: until ingress-nginx's admission webhook answers. Its
# Deployment reports ready before the webhook Service routes, and an Ingress
# created in that window fails with "connection refused". A server-side dry run
# calls the webhook without creating anything.
wait_ingress_webhook() {
local probe
probe='{"apiVersion":"networking.k8s.io/v1","kind":"Ingress","metadata":{"name":"webhook-probe","namespace":"default"},"spec":{"ingressClassName":"nginx","rules":[{"host":"probe.invalid","http":{"paths":[{"path":"/","pathType":"Prefix","backend":{"service":{"name":"probe","port":{"number":80}}}}]}}]}}'
for _ in $(seq 1 60); do
  if kubectl apply --dry-run=server -f - <<<"${probe}" >/dev/null 2>&1; then return 0; fi
  sleep 2
done
echo "ingress-nginx's admission webhook never answered" >&2
return 1
}

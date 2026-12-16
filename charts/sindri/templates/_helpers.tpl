{{- define "sindri.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "sindri.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "sindri.commonLabels" -}}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- end -}}

{{- define "sindri.labels" -}}
{{ include "sindri.selectorLabels" . }}
{{ include "sindri.commonLabels" . }}
{{- end -}}

{{/*
"true" when config.storage is the S3 backend, in either spelling: the short
form s3://bucket/prefix or a mapping with backend: s3.
*/}}
{{- define "sindri.usesS3" -}}
{{- $storage := .Values.config.storage -}}
{{- if kindIs "string" $storage -}}
{{- if hasPrefix "s3://" $storage -}}true{{- end -}}
{{- else if kindIs "map" $storage -}}
{{- if eq (toString $storage.backend) "s3" -}}true{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Sindri's defaults for these three are development values, so a chart install
that left them out would quietly run on a published credential.
*/}}
{{- define "sindri.validate" -}}
{{- $config := .Values.config -}}
{{- if not $config.database -}}
{{- fail "config.database is required: Sindri's default is a development database" -}}
{{- end -}}
{{- if not $config.storage -}}
{{- fail "config.storage is required" -}}
{{- end -}}
{{- $auth := default dict $config.auth -}}
{{- if not $auth.static_token -}}
{{- fail "config.auth.static_token is required: Sindri's default is a published development token. Use ${SINDRI_TOKEN} and supply it through envFrom" -}}
{{- end -}}
{{- if and (not (include "sindri.usesS3" .)) (not .Values.persistence.enabled) -}}
{{- fail "config.storage is the filesystem backend, so persistence.enabled must be true: without a volume every blob is lost when the pod restarts" -}}
{{- end -}}
{{- if and (include "sindri.shared" .) (not (include "sindri.usesS3" .)) -}}
{{- fail "replicaCount above 1 and workerDeployment.enabled need config.storage on the S3 backend: the filesystem backend serves one process (ADR 39)" -}}
{{- end -}}
{{- if and (include "sindri.shared" .) .Values.persistence.enabled -}}
{{- fail "replicaCount above 1 and workerDeployment.enabled need persistence.enabled false: its volume is ReadWriteOnce, so only one pod can mount it, and S3 needs no volume" -}}
{{- end -}}
{{- $worker := default dict $config.worker -}}
{{- if and (include "sindri.workerEnabled" .) (hasKey $worker "enabled") (not $worker.enabled) -}}
{{- fail "workerDeployment.enabled needs config.worker.enabled: a worker-only process with the worker off refuses to start" -}}
{{- end -}}
{{- end -}}

{{/*
The worker Deployment's pods. Their name differs from the API pods' so that
neither Deployment's selector, nor the Service's, matches the other's pods. The
API selector is the one every earlier chart used, and a Deployment's selector
cannot change on upgrade.
*/}}
{{- define "sindri.workerSelectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}-worker
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/*
"true" when more than one process can touch the blob store at once: several
API replicas, or a separate worker Deployment.
*/}}
{{- define "sindri.shared" -}}
{{- if or (gt (int (include "sindri.replicaCount" .)) 1) (include "sindri.workerEnabled" .) -}}true{{- end -}}
{{- end -}}

{{- define "sindri.workerLabels" -}}
{{ include "sindri.workerSelectorLabels" . }}
{{ include "sindri.commonLabels" . }}
{{- end -}}

{{/*
Values that charts before 1.12 did not have. `helm upgrade --reuse-values`
from such a release keeps that release's values, which lack them, so every
read goes through these helpers and their defaults rather than values.yaml.
*/}}
{{- define "sindri.replicaCount" -}}
{{- if hasKey .Values "replicaCount" -}}{{ int .Values.replicaCount }}{{- else -}}1{{- end -}}
{{- end -}}

{{- define "sindri.workerEnabled" -}}
{{- if (default dict .Values.workerDeployment).enabled -}}true{{- end -}}
{{- end -}}

{{- define "sindri.workerReplicaCount" -}}
{{- (default dict .Values.workerDeployment).replicaCount | default 1 | int -}}
{{- end -}}

{{- define "sindri.terminationGracePeriodSeconds" -}}
{{- if hasKey .Values "terminationGracePeriodSeconds" -}}{{ int .Values.terminationGracePeriodSeconds }}{{- else -}}45{{- end -}}
{{- end -}}

{{- define "sindri.pdbMaxUnavailable" -}}
{{- (default dict .Values.podDisruptionBudget).maxUnavailable | default 1 -}}
{{- end -}}

{{/*
"true" when the API Deployment rolls: on S3 with no volume mounted. A
ReadWriteOnce volume cannot be attached to a surge pod on another node, so with
one the old pod stops first, as it always did.
*/}}
{{- define "sindri.rolling" -}}
{{- if and (include "sindri.usesS3" .) (not .Values.persistence.enabled) -}}true{{- end -}}
{{- end -}}

{{/*
The preStop drain delay in seconds, or nothing. It only helps when another pod
takes the traffic, so only a rolling Deployment gets it, and the sleep action
needs Kubernetes 1.30 or later.
*/}}
{{- define "sindri.shutdownDelaySeconds" -}}
{{- $delay := 10 -}}
{{- if hasKey .Values "shutdownDelaySeconds" -}}{{- $delay = int .Values.shutdownDelaySeconds -}}{{- end -}}
{{- if and (include "sindri.rolling" .) (gt $delay 0) (semverCompare ">=1.30-0" .Capabilities.KubeVersion.Version) -}}{{ $delay }}{{- end -}}
{{- end -}}

{{/*
The admission webhook's preStop delay in seconds, or nothing (SIN-158). The
webhook has no volume and always rolls, so unlike the API's it does not depend
on the storage. It honours shutdownDelaySeconds, 0 included, and the sleep
action needs Kubernetes 1.30 or later.
*/}}
{{- define "sindri.admissionShutdownDelaySeconds" -}}
{{- $delay := 10 -}}
{{- if hasKey .Values "shutdownDelaySeconds" -}}{{- $delay = int .Values.shutdownDelaySeconds -}}{{- end -}}
{{- if and (gt $delay 0) (semverCompare ">=1.30-0" .Capabilities.KubeVersion.Version) -}}{{ $delay }}{{- end -}}
{{- end -}}

{{/*
The webhook's grace period: the delay, plus the 15 seconds its server waits for
requests in flight, plus 5 spare. A terminationGracePeriodSeconds set higher is
kept; a lower one is raised, so the webhook is never killed mid-drain.
*/}}
{{- define "sindri.admissionTerminationGracePeriodSeconds" -}}
{{- $floor := add 20 (int (include "sindri.admissionShutdownDelaySeconds" . | default 0)) | int -}}
{{- $set := 0 -}}
{{- if hasKey .Values "terminationGracePeriodSeconds" -}}{{- $set = int .Values.terminationGracePeriodSeconds -}}{{- end -}}
{{- max $floor $set -}}
{{- end -}}

{{/*
The admission webhook (SIN-40). Its objects carry their own selector labels so
that neither the API Deployment's selector nor the Service's matches them.
*/}}
{{- define "sindri.admissionName" -}}
{{- printf "%s-admission" (include "sindri.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "sindri.admissionSelectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}-admission
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "sindri.admissionLabels" -}}
{{ include "sindri.admissionSelectorLabels" . }}
{{ include "sindri.commonLabels" . }}
app.kubernetes.io/component: admission
{{- end -}}

{{/*
Cluster-scoped objects (the ClusterRole, its binding, and both webhook
configurations) have no namespace, so the release namespace is in their name:
the same release name in two namespaces must not collide.
*/}}
{{- define "sindri.admissionClusterName" -}}
{{- printf "%s-%s" (include "sindri.admissionName" .) .Release.Namespace -}}
{{- end -}}

{{/* Where the webhook reaches Sindri unless admission.sindriUrl says otherwise. */}}
{{- define "sindri.admissionSindriUrl" -}}
{{- default (printf "http://%s.%s.svc:%d" (include "sindri.fullname" .) .Release.Namespace (int .Values.service.port)) .Values.admission.sindriUrl -}}
{{- end -}}

{{/* The Secret the webhook serves its certificate from. */}}
{{- define "sindri.admissionTLSSecret" -}}
{{- printf "%s-tls" (include "sindri.admissionName" .) -}}
{{- end -}}

{{- define "sindri.admissionValidate" -}}
{{- $a := .Values.admission -}}
{{- if not (default dict $a.tokenSecret).name -}}
{{- fail "admission.tokenSecret.name is required when admission.enabled is true: name an existing Secret that holds a machine token with read access to the repositories the webhook decides about" -}}
{{- end -}}
{{- if and (default dict $a.certManager).enabled (not (default dict $a.certManager.issuerRef).name) -}}
{{- fail "admission.certManager.issuerRef.name is required when admission.certManager.enabled is true: name the cert-manager Issuer or ClusterIssuer that signs the serving certificate" -}}
{{- end -}}
{{- $ca := default dict $a.clientCA -}}
{{- if and $ca.secretName $ca.configMapName -}}
{{- fail "admission.clientCA.secretName and admission.clientCA.configMapName are both set: name exactly one place the API server's client CA comes from" -}}
{{- end -}}
{{- if and $ca.names (not (or $ca.secretName $ca.configMapName)) -}}
{{- fail "admission.clientCA.names needs admission.clientCA.secretName or admission.clientCA.configMapName: names are checked on certificates from that CA" -}}
{{- end -}}
{{- end -}}

{{/*
The configuration file of `sindri admission`: the admission section and
nothing else. Paths match the volumes in admission-deployment.yaml.
*/}}
{{- define "sindri.admissionConfig" -}}
{{- $a := .Values.admission -}}
{{- $section := dict
  "sindriUrl" (include "sindri.admissionSindriUrl" .)
  "tokenFile" (printf "/var/run/sindri-admission/token/%s" $a.tokenSecret.key)
  "environmentLabel" $a.environmentLabel
  "listen" ":8443"
  "metricsListen" ":9090"
  "tls" (dict "certFile" "/var/run/sindri-admission/tls/tls.crt" "keyFile" "/var/run/sindri-admission/tls/tls.key") -}}
{{- $ca := default dict $a.clientCA -}}
{{- if or $ca.secretName $ca.configMapName -}}
{{- $_ := set $section.tls "clientCAFile" (printf "/var/run/sindri-admission/client-ca/%s" ($ca.key | default "ca.crt")) -}}
{{- if $ca.names }}{{- $_ := set $section.tls "clientNames" $ca.names -}}{{- end -}}
{{- end -}}
{{- if $a.registries }}{{- $_ := set $section "registries" $a.registries -}}{{- end -}}
{{- if $a.cluster }}{{- $_ := set $section "cluster" $a.cluster -}}{{- end -}}
{{- toYaml (dict "admission" $section) -}}
{{- end -}}

{{/* The part both webhook configurations share. */}}
{{- define "sindri.admissionWebhook" -}}
{{- $root := .root -}}
clientConfig:
  service:
    name: {{ include "sindri.admissionName" $root }}
    namespace: {{ $root.Release.Namespace }}
    path: {{ .path }}
    port: 443
  {{- if .caBundle }}
  caBundle: {{ .caBundle }}
  {{- end }}
rules:
  - apiGroups: [""]
    apiVersions: ["v1"]
    # UPDATE too: `kubectl set image` changes a running pod's images.
    operations: ["CREATE", "UPDATE"]
    resources: ["pods"]
  - apiGroups: [""]
    apiVersions: ["v1"]
    operations: ["UPDATE"]
    resources: ["pods/ephemeralcontainers"]
# Only namespaces that name an environment are decided about, and never this
# release's own namespace or kube-system: the webhook's own pods must start
# when it is down.
namespaceSelector:
  matchExpressions:
    - key: {{ $root.Values.admission.environmentLabel | quote }}
      operator: Exists
    - key: kubernetes.io/metadata.name
      operator: NotIn
      values:
        - {{ $root.Release.Namespace | quote }}
        - kube-system
failurePolicy: Fail
sideEffects: None
timeoutSeconds: 10
matchPolicy: Equivalent
admissionReviewVersions: ["v1"]
{{- end }}

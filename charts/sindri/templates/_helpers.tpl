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

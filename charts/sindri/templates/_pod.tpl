{{/*
The pod template both Deployments share. Call it with a dict:
  root: the chart's top-level context
  mode: "" for one process that serves and works, "api" for --api-only,
        "worker" for --worker-only
*/}}
{{- define "sindri.podTemplate" -}}
{{- $root := .root -}}
{{- $mode := .mode -}}
{{- $values := $root.Values -}}
{{- $selector := include "sindri.selectorLabels" $root -}}
{{- $resources := $values.resources -}}
{{- $tag := $values.image.tag | default $root.Chart.AppVersion -}}
{{- $delay := include "sindri.shutdownDelaySeconds" $root -}}
{{- if eq $mode "worker" -}}
{{- $worker := default dict $values.workerDeployment -}}
{{- $selector = include "sindri.workerSelectorLabels" $root -}}
{{- $resources = $worker.resources -}}
{{- $tag = (default dict $worker.image).tag | default $tag -}}
{{- $delay = "" -}}
{{- end -}}
{{- /* API-only pods build no scanner, so only a process that works scans. */ -}}
{{- $scanCache := and (ne $mode "api") (or $values.config.scanning $values.scanning.cacheVolume) -}}
metadata:
  labels:
    {{- $selector | nindent 4 }}
    app.kubernetes.io/component: {{ eq $mode "worker" | ternary "worker" "api" }}
  annotations:
    # A changed configuration restarts the pod, which is what applies it.
    checksum/config: {{ include (print $root.Template.BasePath "/configmap.yaml") $root | sha256sum }}
    {{- with $values.podAnnotations }}
    {{- toYaml . | nindent 4 }}
    {{- end }}
spec:
  # Sindri never talks to the Kubernetes API.
  automountServiceAccountToken: false
  # At least shutdownDelaySeconds plus config.listen.shutdownTimeout, so a
  # request in flight is drained rather than cut.
  terminationGracePeriodSeconds: {{ include "sindri.terminationGracePeriodSeconds" $root }}
  securityContext:
    runAsNonRoot: true
    runAsUser: 65532
    runAsGroup: 65532
    # Makes a mounted volume writable by that user.
    fsGroup: 65532
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: sindri
      image: "{{ $values.image.repository }}:{{ $tag }}"
      imagePullPolicy: {{ $values.image.pullPolicy }}
      {{- if eq $mode "api" }}
      args: ["serve", "--config", "/etc/sindri/sindri.yaml", "--api-only"]
      {{- else if eq $mode "worker" }}
      args: ["serve", "--config", "/etc/sindri/sindri.yaml", "--worker-only"]
      {{- else }}
      args: ["serve", "--config", "/etc/sindri/sindri.yaml"]
      {{- end }}
      {{- with $values.envFrom }}
      envFrom:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      ports:
        - name: http
          containerPort: 8080
          protocol: TCP
      {{- with $delay }}
      # Keep serving while the Service and the Ingress controller stop routing
      # here; SIGTERM, and Sindri's own drain, follow. A worker takes no traffic.
      lifecycle:
        preStop:
          sleep:
            seconds: {{ . }}
      {{- end }}
      # Migrations run on startup, so the first start may take a while.
      startupProbe:
        httpGet:
          path: /readyz
          port: http
        periodSeconds: 5
        failureThreshold: 60
      readinessProbe:
        httpGet:
          path: /readyz
          port: http
        periodSeconds: 10
        timeoutSeconds: 5
      livenessProbe:
        httpGet:
          path: /healthz
          port: http
        periodSeconds: 20
        timeoutSeconds: 5
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities:
          drop: ["ALL"]
      {{- with $resources }}
      resources:
        {{- toYaml . | nindent 8 }}
      {{- end }}
      volumeMounts:
        - name: config
          mountPath: /etc/sindri
          readOnly: true
        - name: tmp
          mountPath: /tmp
        {{- if $scanCache }}
        - name: scan-cache
          mountPath: /var/cache/sindri
        {{- end }}
        {{- if $values.persistence.enabled }}
        - name: data
          mountPath: {{ $values.persistence.mountPath }}
        {{- end }}
  volumes:
    - name: config
      configMap:
        name: {{ include "sindri.fullname" $root }}
    - name: tmp
      emptyDir:
        sizeLimit: {{ $values.tmp.sizeLimit }}
    {{- if $scanCache }}
    - name: scan-cache
      emptyDir: {}
    {{- end }}
    {{- if $values.persistence.enabled }}
    - name: data
      persistentVolumeClaim:
        claimName: {{ include "sindri.fullname" $root }}
    {{- end }}
  {{- with $values.nodeSelector }}
  nodeSelector:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  affinity:
  {{- if $values.affinity }}
    {{- toYaml $values.affinity | nindent 4 }}
  {{- else }}
    # Spread replicas across nodes when the cluster has room, so one node
    # failing does not take every replica with it. Preferred, not required, so
    # a small cluster still schedules them all.
    podAntiAffinity:
      preferredDuringSchedulingIgnoredDuringExecution:
        - weight: 100
          podAffinityTerm:
            topologyKey: kubernetes.io/hostname
            labelSelector:
              matchLabels:
                {{- $selector | nindent 16 }}
  {{- end }}
  {{- with $values.tolerations }}
  tolerations:
    {{- toYaml . | nindent 4 }}
  {{- end }}
{{- end -}}

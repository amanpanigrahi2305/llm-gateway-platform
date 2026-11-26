{{/* Name of the release's objects: the release name, plus the chart name if it is not already in it. */}}
{{- define "llm-gateway.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{/* Labels that select the gateway pods. They must never change after install. */}}
{{- define "llm-gateway.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/* Labels on every object. */}}
{{- define "llm-gateway.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{ include "llm-gateway.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "llm-gateway.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "llm-gateway.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{/* The Secret with the gateway's environment variables, if any. */}}
{{- define "llm-gateway.secretName" -}}
{{- if .Values.existingSecret -}}
{{- .Values.existingSecret -}}
{{- else if .Values.secretEnv -}}
{{- printf "%s-env" (include "llm-gateway.fullname" .) -}}
{{- end -}}
{{- end -}}

{{/*
The gateway config file: .Values.config plus what the chart decides itself:
server.metrics_addr from metrics.port, and tracing from tracing.otlpEndpoint.
*/}}
{{- define "llm-gateway.configYAML" -}}
{{- $cfg := deepCopy .Values.config -}}
{{- $server := deepCopy (default (dict) $cfg.server) -}}
{{- $_ := set $server "metrics_addr" (printf ":%v" .Values.metrics.port) -}}
{{- $_ := set $cfg "server" $server -}}
{{- if .Values.tracing.otlpEndpoint -}}
{{- $_ := set $cfg "tracing" (dict "enabled" true "sample_ratio" .Values.tracing.sampleRatio) -}}
{{- end -}}
{{- toYaml $cfg -}}
{{- end -}}

{{/* The ConfigMap of this config version: the name ends with a hash of the config. */}}
{{- define "llm-gateway.configName" -}}
{{- printf "%s-config-%s" (include "llm-gateway.fullname" .) (include "llm-gateway.configYAML" . | sha256sum | trunc 10) -}}
{{- end -}}

{{/* The gateway image: by digest when image.digest is set, else by tag. */}}
{{- define "llm-gateway.image" -}}
{{- if .Values.image.digest -}}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository (.Values.image.tag | default .Chart.AppVersion) -}}
{{- end -}}
{{- end -}}

{{/* Labels for a dev-only component. Call with (list $ "name"). */}}
{{- define "llm-gateway.devLabels" -}}
{{- $root := index . 0 -}}
app.kubernetes.io/name: {{ index . 1 }}
app.kubernetes.io/instance: {{ $root.Release.Name }}
app.kubernetes.io/part-of: llm-gateway
app.kubernetes.io/managed-by: {{ $root.Release.Service }}
{{- end -}}

{{/* Security settings shared by every container of this chart. */}}
{{- define "llm-gateway.containerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop: [ALL]
{{- end -}}

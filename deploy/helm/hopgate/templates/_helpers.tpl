{{- define "selector" -}}
app.kubernetes.io/name: hopgate
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "labels" -}}
{{ include "selector" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "standby" -}}
{{- if gt (int .Values.replicas) 1 }}
{{- if not (or .Values.persistence.existingClaim (eq .Values.persistence.accessMode "ReadWriteMany")) }}
{{- fail "replicas > 1 needs persistence.accessMode=ReadWriteMany, or persistence.existingClaim that can be mounted on several nodes" }}
{{- end }}
{{- if not (or .Values.database .Values.config.database) }}
{{- fail "replicas > 1 needs database, the address of a MySQL or PostgreSQL server" }}
{{- end }}true
{{- end }}
{{- end }}

{{- define "active" -}}
{{ include "selector" . }}
{{- if include "standby" . }}
hopgate/role: active
{{- end }}
{{- end }}

{{- define "config" -}}
{{- $http := dict "address" ":8080" "public_url" (required "publicUrl is required" .Values.publicUrl) }}
{{- with .Values.ingress.trustedProxies }}{{ $_ := set $http "trusted_proxies" . }}{{ end }}
{{- $config := dict "name" (required "name is required" .Values.name) "http" $http "data_dir" "/var/lib/hopgate" }}
{{- with .Values.database }}{{ $_ := set $config "database" . }}{{ end }}
{{- if .Values.link.enabled }}
{{- $_ := set $config "listen" (dict "address" ":7000") }}
{{- end }}
{{- if include "standby" . }}{{ $_ := set $config "standby" (dict "lease" .Release.Name) }}{{ end }}
{{- toYaml (mergeOverwrite $config (deepCopy .Values.config)) }}
{{- end }}

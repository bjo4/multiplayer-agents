{{- define "agent-platform.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "agent-platform.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name (include "agent-platform.name" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "agent-platform.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: agent-platform
{{- end -}}

{{- define "agent-platform.image" -}}
{{- $tag := .Values.image.tag | default .Chart.AppVersion -}}
{{- if .Values.image.registry -}}
{{- printf "%s/%s:%s" .Values.image.registry .repository $tag -}}
{{- else -}}
{{- printf "%s:%s" .repository $tag -}}
{{- end -}}
{{- end -}}

{{- define "agent-platform.secretName" -}}
{{- .Values.secrets.existingSecret | default (printf "%s-secrets" (include "agent-platform.fullname" .)) -}}
{{- end -}}

{{/*
The Control Plane Service name. Agent Pods reach it by this address, and the
egress NetworkPolicy the worker writes selects its Pods by
app.kubernetes.io/name, so that label must stay exactly as the worker expects.
*/}}
{{- define "agent-platform.controlPlaneHost" -}}
{{- printf "%s-control-plane.%s.svc.cluster.local:8080" (include "agent-platform.fullname" .) .Release.Namespace -}}
{{- end -}}

{{- define "agent-platform.databaseURL" -}}
{{- if .Values.postgresql.bundled -}}
{{- printf "postgres://%s:$(POSTGRES_PASSWORD)@%s-postgresql.%s.svc.cluster.local:5432/%s?sslmode=disable"
      .Values.postgresql.username (include "agent-platform.fullname" .) .Release.Namespace .Values.postgresql.database -}}
{{- else -}}
{{- .Values.postgresql.externalURL -}}
{{- end -}}
{{- end -}}

{{- define "agent-platform.natsURL" -}}
{{- if .Values.nats.bundled -}}
{{- printf "nats://%s-nats.%s.svc.cluster.local:4222" (include "agent-platform.fullname" .) .Release.Namespace -}}
{{- else -}}
{{- .Values.nats.externalURL -}}
{{- end -}}
{{- end -}}

{{- define "agent-platform.objectEndpoint" -}}
{{- if .Values.objectStore.bundled -}}
{{- printf "%s-minio.%s.svc.cluster.local:9000" (include "agent-platform.fullname" .) .Release.Namespace -}}
{{- else -}}
{{- .Values.objectStore.externalEndpoint -}}
{{- end -}}
{{- end -}}

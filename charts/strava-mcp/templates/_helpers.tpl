{{- define "strava-mcp.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "strava-mcp.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "strava-mcp.labels" -}}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version | replace "+" "_" }}
app.kubernetes.io/name: {{ include "strava-mcp.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "strava-mcp.selectorLabels" -}}
app.kubernetes.io/name: {{ include "strava-mcp.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "strava-mcp.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "strava-mcp.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "strava-mcp.image" -}}
{{- $tag := default .Chart.AppVersion .Values.image.tag -}}
{{- printf "%s:%s" .Values.image.repository $tag -}}
{{- end -}}

{{- /*
strava-mcp.secretVolume / strava-mcp.secretVolumeMount render the read-only
projected volume used by every workload (PLAN.md §3.2): pre-created Secret
keys land as one file per key under /run/secrets, which the binary reads via
resolveSetting. Secret values are never injected via env or CLI args. Both
sources are optional so a missing Secret surfaces as a clear application
error (fail fast) rather than a stuck ContainerCreating.
*/ -}}
{{- define "strava-mcp.secretVolume" -}}
- name: strava-secrets
  projected:
    defaultMode: 0400
    sources:
      - secret:
          name: {{ default (printf "%s-db" (include "strava-mcp.fullname" .)) .Values.postgres.existingSecret }}
          optional: true
          items:
            - key: {{ .Values.postgres.databaseUrlKey }}
              path: STRAVA_MCP_DATABASE_URL
      - secret:
          name: {{ default (printf "%s-auth" (include "strava-mcp.fullname" .)) .Values.auth.existingSecret }}
          optional: true
          items:
            - key: STRAVA_CLIENT_ID
              path: STRAVA_CLIENT_ID
            - key: STRAVA_CLIENT_SECRET
              path: STRAVA_CLIENT_SECRET
            - key: STRAVA_ACCESS_TOKEN
              path: STRAVA_ACCESS_TOKEN
            - key: STRAVA_REFRESH_TOKEN
              path: STRAVA_REFRESH_TOKEN
            - key: STRAVA_TOKEN_EXPIRES_AT
              path: STRAVA_TOKEN_EXPIRES_AT
{{- end -}}

{{- define "strava-mcp.secretVolumeMount" -}}
- name: strava-secrets
  mountPath: /run/secrets
  readOnly: true
{{- end -}}

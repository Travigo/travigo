{{/*
Expand the name of the chart.
*/}}
{{- define "travigo-data-importer.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "travigo-data-importer.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "travigo-data-importer.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "travigo-data-importer.labels" -}}
helm.sh/chart: {{ include "travigo-data-importer.chart" . }}
{{ include "travigo-data-importer.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "travigo-data-importer.selectorLabels" -}}
app.kubernetes.io/name: {{ include "travigo-data-importer.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the service account to use
*/}}
{{- define "travigo-data-importer.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "travigo-data-importer.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{- define "travigo-data-importer.sops.env" -}}
- name: SOPS_AGE_KEY_FILE
  value: /var/run/secrets/sops/keys.txt
{{- end }}

{{- define "travigo-data-importer.sops.volumeMounts" -}}
- name: sops-age-key
  mountPath: /var/run/secrets/sops
  readOnly: true
{{- end }}

{{- define "travigo-data-importer.sops.volumes" -}}
- name: sops-age-key
  secret:
    secretName: travigo-sops-age-key
    items:
      - key: keys.txt
        path: keys.txt
{{- end }}

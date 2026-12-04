{{/*
Chart name, overridable with nameOverride.
*/}}
{{- define "marv.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Fully qualified name for the Deployment, Service and ConfigMap (the `helm create`
convention): fullnameOverride if set; otherwise the release name alone when it already
contains the chart name; otherwise <release>-<chart>. Truncated to 63 characters, the
limit for a DNS label.
*/}}
{{- define "marv.fullname" -}}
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
ConfigMap name: the full name plus "-config", kept within 63 characters.
*/}}
{{- define "marv.configName" -}}
{{- printf "%s-config" (include "marv.fullname" . | trunc 56 | trimSuffix "-") }}
{{- end }}

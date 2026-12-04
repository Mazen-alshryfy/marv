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

{{/*
Checksum over the data of every Secret named in envFromSecrets, read from the cluster
with `lookup`. Env vars from a Secret are only read at container start, so this goes in a
pod annotation: when a Secret's data changes, the next Helm install/upgrade renders a
different value and the Deployment rolls. A Secret that does not exist (yet) hashes as
empty. `lookup` returns nothing under `helm template` and client-side dry runs, so there
the value is the hash of empty data and does not reflect the cluster.
*/}}
{{- define "marv.secretsChecksum" -}}
{{- $data := dict -}}
{{- range .Values.envFromSecrets -}}
{{- $secret := lookup "v1" "Secret" $.Release.Namespace . -}}
{{- $_ := set $data . (default dict (get (default dict $secret) "data")) -}}
{{- end -}}
{{- toJson $data | sha256sum -}}
{{- end }}

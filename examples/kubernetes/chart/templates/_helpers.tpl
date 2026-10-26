{{/* Chart name, overridable. */}}
{{- define "shmem.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/* Fully qualified release name. */}}
{{- define "shmem.fullname" -}}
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

{{- define "shmem.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/name: {{ include "shmem.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Values.image.tag | default .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/component: memory-server
{{- end -}}

{{- define "shmem.selectorLabels" -}}
app.kubernetes.io/name: {{ include "shmem.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "shmem.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "shmem.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{/*
Image reference. Fails the render rather than deploying a broken pod: there
is no published shmem image to fall back to, so an unset repository is a
mistake we can catch at template time.
*/}}
{{- define "shmem.image" -}}
{{- if not .Values.image.repository -}}
{{- fail "image.repository is required. No public shmem image is published — build one with the Dockerfile in examples/kubernetes and push it to your own registry." -}}
{{- end -}}
{{- printf "%s:%s" .Values.image.repository (.Values.image.tag | default .Chart.AppVersion) -}}
{{- end -}}

{{/*
Name of the Secret holding keys.json: either the one the operator created or
the one this chart renders. Exactly one must be configured.
*/}}
{{- define "shmem.keysSecretName" -}}
{{- if and .Values.auth.existingSecret .Values.auth.keys -}}
{{- fail "Set only one of auth.existingSecret or auth.keys." -}}
{{- end -}}
{{- if .Values.auth.existingSecret -}}
{{- .Values.auth.existingSecret -}}
{{- else if .Values.auth.keys -}}
{{- printf "%s-keys" (include "shmem.fullname" .) -}}
{{- else -}}
{{- fail "No authentication configured. Set auth.existingSecret to a Secret containing keys.json, or configure OIDC via env.SHMEM_OAUTH_ISSUER and supply a keys.json for service accounts. An HTTP server with neither accepts every request unauthenticated." -}}
{{- end -}}
{{- end -}}

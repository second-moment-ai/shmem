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
The server root: where keys.json, groups.json, auth.db and the per-user data
roots all live. The data volume is mounted here, so the two cannot diverge.
*/}}
{{- define "shmem.dataRoot" -}}
{{- required "persistence.mountPath must not be empty" .Values.persistence.mountPath -}}
{{- end -}}

{{/* Non-empty when a static keys.json is configured either way. */}}
{{- define "shmem.keysConfigured" -}}
{{- if or .Values.auth.existingSecret .Values.auth.keys -}}true{{- end -}}
{{- end -}}

{{/* Non-empty when OIDC login is configured. */}}
{{- define "shmem.oidcEnabled" -}}
{{- if (get .Values.env "SHMEM_OAUTH_ISSUER") -}}true{{- end -}}
{{- end -}}

{{/*
Name of the Secret holding keys.json: either the one the operator created or
the one this chart renders. Only called when one of them is configured.
*/}}
{{- define "shmem.keysSecretName" -}}
{{- if and .Values.auth.existingSecret .Values.auth.keys -}}
{{- fail "Set only one of auth.existingSecret or auth.keys." -}}
{{- end -}}
{{- if .Values.auth.existingSecret -}}
{{- .Values.auth.existingSecret -}}
{{- else -}}
{{- printf "%s-keys" (include "shmem.fullname" .) -}}
{{- end -}}
{{- end -}}

{{/*
Render-time validation. Two things are worth refusing to deploy over,
because both produce a server that looks healthy and is not.
*/}}
{{- define "shmem.validate" -}}
{{- /*
  SHMEM_ROOT and HOME are set by the chart. Passing them through .Values.env
  would emit a second entry with the same name, and Kubernetes keeps the last
  one — moving the server root away from the volume where keys.json is
  mounted. The server then finds no keys file, and with no OIDC issuer it
  serves every request unauthenticated. Use persistence.mountPath instead,
  which moves the volume and the keys file together.
*/ -}}
{{- range $k := list "SHMEM_ROOT" "HOME" -}}
{{- if (get $.Values.env $k) -}}
{{- fail (printf "env.%s is set by the chart and must not be overridden — it would be emitted twice and the last value would win, moving the server root away from the mounted keys.json. Set persistence.mountPath to relocate the data root instead." $k) -}}
{{- end -}}
{{- end -}}
{{- /* An HTTP transport with neither static keys nor OIDC accepts everything. */ -}}
{{- if not (or (include "shmem.keysConfigured" .) (include "shmem.oidcEnabled" .)) -}}
{{- fail "No authentication configured. Set auth.existingSecret to a Secret containing keys.json, or set env.SHMEM_OAUTH_ISSUER (plus env.SHMEM_SERVER_DOMAIN) to authenticate against your identity provider. An HTTP server with neither accepts every request unauthenticated." -}}
{{- end -}}
{{- end -}}

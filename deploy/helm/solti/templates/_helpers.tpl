{{/* solti Helm chart helpers (solti-oss spec §10.2): names, labels
and image refs. Generated secret material lives ONLY in
templates/secrets.yaml (lookup-stable generation) — every other
template consumes it via secretKeyRef. */}}

{{- define "solti.name" -}} {{ .Chart.Name }} {{- end -}}

{{- define "solti.fullname" -}}
{{- if .Release.Name -}}{{ .Release.Name }}{{- else -}}{{ include "solti.name" . }}{{- end -}}
{{- end -}}

{{- define "solti.labels" -}}
app.kubernetes.io/name: {{ include "solti.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/part-of: {{ include "solti.name" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
{{- with .Values.deployment.cloud }}
solti.io/cloud: {{ . }}
{{- end }}
{{- end -}}

{{- define "solti.componentLabels" -}}
{{ include "solti.labels" .root }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{- define "solti.image" -}}
{{- $repo := .repo -}}
{{- if .root.Values.images.registry -}}{{- $repo = printf "%s/%s" .root.Values.images.registry .repo -}}{{- end -}}
{{- $tag := .root.Values.images.tag | default .root.Chart.AppVersion -}}
{{ printf "%s:%s" $repo $tag }}
{{- end -}}

{{- define "zhiqi.image" -}}
{{- $repository := required "image.repository is required" .Values.image.repository -}}
{{- if .Values.image.digest -}}
{{- if not (regexMatch "^sha256:[a-f0-9]{64}$" .Values.image.digest) -}}
{{- fail "image.digest must be a sha256 digest" -}}
{{- end -}}
{{- printf "%s@%s" $repository .Values.image.digest -}}
{{- else -}}
{{- printf "%s:%s" $repository (required "image.tag is required when image.digest is empty" .Values.image.tag) -}}
{{- end -}}
{{- end -}}

{{- define "zhiqi.selector" -}}
app.kubernetes.io/name: zhiqi
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end -}}

{{- define "zhiqi.consoleSelector" -}}
app.kubernetes.io/name: zhiqi-console
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end }}

{{- define "zhiqi.podSecurityContext" -}}
runAsNonRoot: true
runAsUser: 65532
runAsGroup: 65532
seccompProfile:
  type: RuntimeDefault
{{- end -}}

{{- define "zhiqi.containerSecurityContext" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop: ["ALL"]
{{- end -}}

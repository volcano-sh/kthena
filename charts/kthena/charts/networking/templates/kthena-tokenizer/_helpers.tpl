{{/*
Environment variables that limit the tokenizer's ModelServer watch to the
router watchScope, so the tokenizer only loads the models the router serves.
*/}}
{{- define "kthena.tokenizer.watchScopeEnv" -}}
{{- $watchScope := .Values.kthenaRouter.watchScope | default dict }}
{{- with $watchScope.namespace }}
- name: WATCH_NAMESPACE
  value: {{ . | quote }}
{{- end }}
{{- with ($watchScope.labelSelector | default dict).matchLabels }}
{{- $selector := list }}
{{- range $key, $value := . }}
{{- $selector = append $selector (printf "%s=%v" $key $value) }}
{{- end }}
- name: WATCH_LABEL_SELECTOR
  value: {{ join "," $selector | quote }}
{{- end }}
{{- end }}

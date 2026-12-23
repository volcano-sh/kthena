{{/* Keep cluster-wide names. Leave room for "kthena-" and "-router-webhook" in a Service name. */}}
{{- define "kthena.router.prefix" -}}
kthena-
{{- if (.Values.kthenaRouter.watchScope | default dict).namespace -}}
{{- $name := replace "." "-" .Release.Name -}}
{{/* Reserve the generated suffix so a literal release name cannot shadow a hashed one. */}}
{{- if or (ne $name .Release.Name) (gt (len $name) 41) (regexMatch "-[0-9a-f]{10}$" $name) -}}
{{- printf "%.30s-%.10s-" $name (sha256sum .Release.Name) -}}
{{- else -}}
{{- printf "%s-" $name -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* Releases in different namespaces may create watch roles in the same target namespace. */}}
{{- define "kthena.router.releaseID" -}}
{{- printf "%s.%s" .Release.Namespace .Release.Name -}}
{{- end -}}

{{/* Shown in the Helm release notes and as a comment in the rendered ConfigMap. */}}
{{- define "kthena.router.jwtClaimsNotice" -}}
{{- if .claimFields -}}
WARNING: networking.kthenaRouter.accessLog.claimFields is deprecated.
{{- if .jwtClaims }}
It is ignored because networking.kthenaRouter.accessLog.jwtClaims is non-empty. Check that jwtClaims contains all required mappings.
{{- else }}
Once all routers support jwtClaims, rename the key to networking.kthenaRouter.accessLog.jwtClaims and keep the mapping entries.
{{- end }}
Update log queries to read jwt_claims.<field>.
{{- end -}}
{{- end -}}

{{/* Prefix chart defaults only; explicitly named Secrets are supplied by the operator. */}}
{{- define "kthena.router.webhookSecret" -}}
{{- $name := .Values.kthenaRouter.webhook.tls.secretName -}}
{{- if eq $name "kthena-router-webhook-certs" -}}
{{ include "kthena.router.prefix" . }}router-webhook-certs
{{- else -}}
{{ $name }}
{{- end -}}
{{- end -}}

{{- define "kthena.router.tlsSecret" -}}
{{- $name := .Values.kthenaRouter.tls.secretName -}}
{{- if eq $name "kthena-router-tls" -}}
{{ include "kthena.router.prefix" . }}router-tls
{{- else -}}
{{ $name }}
{{- end -}}
{{- end -}}

{{- define "kthena.router.webhookService" -}}
{{- if (.Values.kthenaRouter.watchScope | default dict).namespace -}}
{{ include "kthena.router.prefix" . }}router-webhook
{{- else -}}
{{ .Values.kthenaRouter.webhook.tls.serviceName }}
{{- end -}}
{{- end -}}

{{- define "kthena.router.webhookName" -}}
kthena-router-validating-webhook
{{- if (.Values.kthenaRouter.watchScope | default dict).namespace -}}
-{{ include "kthena.router.releaseID" . }}
{{- end -}}
{{- end -}}

{{- define "kthena.router.webhookSelectors" -}}
{{- $scope := .Values.kthenaRouter.watchScope | default dict -}}
{{- if $scope.namespace }}
namespaceSelector:
  matchLabels:
    kubernetes.io/metadata.name: {{ $scope.namespace | quote }}
{{- with ($scope.labelSelector | default dict).matchLabels }}
objectSelector:
  matchLabels:
    {{- toYaml . | nindent 4 }}
{{- end }}
{{- end }}
{{- end -}}

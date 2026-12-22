{{/* Return the same non-empty CSV for WATCH_NAMESPACE and the namespaced
     manager roles. Only the latter adds the implicit operator namespace. */}}
{{- define "marklogic-operator-kubernetes.watchNamespaces" -}}
{{- $watch := .Values.scope.watchNamespaces -}}
{{- if not $watch -}}
  {{- $watch = list .Release.Namespace -}}
{{- else if kindIs "string" $watch -}}
  {{- $watch = splitList "," $watch -}}
{{- end -}}
{{- $namespaces := list -}}
{{- range $entry := $watch -}}
  {{- if not (kindIs "string" $entry) -}}
    {{- fail "scope.watchNamespaces entries must be strings. Quote namespace names in values files or use --set-string." -}}
  {{- end -}}
  {{- $ns := trim $entry -}}
  {{- if or (gt (len $ns) 63) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $ns)) -}}
    {{- fail "scope.watchNamespaces must contain valid, non-empty Kubernetes namespace names." -}}
  {{- end -}}
  {{- $namespaces = append $namespaces $ns -}}
{{- end -}}
{{- join "," (uniq $namespaces) -}}
{{- end -}}

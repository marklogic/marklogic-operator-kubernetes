{{/* The manager and the reloader installer must use the same image by default.
     Helm --set can parse numeric tags as integers, including zero. */}}
{{- define "marklogic-operator-kubernetes.managerImage" -}}
{{- $image := .Values.controllerManager.manager.image -}}
{{- $tag := .Chart.AppVersion -}}
{{- if ne $image.tag nil -}}
  {{- $tag = toString $image.tag | default .Chart.AppVersion -}}
{{- end -}}
{{- printf "%s:%s" (toString $image.repository) $tag -}}
{{- end -}}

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

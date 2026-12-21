{{/* Only normalize known configuration fields. Never rewrite user IDs, selectors,
     arbitrary Pod specs or Kubernetes security profiles. */}}
{{- define "kubepools.alias" -}}
{{- $map := index . 0 -}}
{{- $key := index . 1 -}}
{{- $old := index . 2 -}}
{{- if and (kindIs "map" $map) (hasKey $map $old) -}}
  {{- if hasKey $map $key -}}
    {{- fail (printf "Set only %s or its legacy spelling %s." $key $old) -}}
  {{- end -}}
  {{- $_ := set $map $key (get $map $old) -}}
  {{- $_ := unset $map $old -}}
{{- end -}}
{{- end -}}

{{- define "kubepools.normalize" -}}
{{- $c := .Values.controller -}}
{{- $g := .Values.gateway -}}
{{- include "kubepools.alias" (list $c "poolDefaults" "sandbox") -}}
{{- include "kubepools.alias" (list $c "pool" "profile") -}}
{{- include "kubepools.alias" (list $c.poolDefaults "poolChange" "profileChange") -}}
{{- include "kubepools.alias" (list $c.pool "poolChange" "profileChange") -}}
{{- include "kubepools.alias" (list (default dict .Values.docker).admission "pool" "profile") -}}
{{- range $scope := list .Values $c $g -}}
  {{- include "kubepools.alias" (list $scope "pools" "profiles") -}}
  {{- range $principal := $scope.principals -}}
    {{- include "kubepools.alias" (list $principal "pools" "profiles") -}}
  {{- end -}}
{{- end -}}
{{- if and (hasKey .Values "pools") (hasKey $c "pools") -}}
  {{- fail "Set only one of pools and controller.pools." -}}
{{- end -}}
{{- range $spec := default .Values.pools $c.pools -}}
  {{- include "kubepools.alias" (list $spec "poolChange" "profileChange") -}}
{{- end -}}
{{- range $routes := list $g.backends $g.pools -}}
  {{- range $route := $routes -}}
    {{- include "kubepools.alias" (list $route "pool" "profile") -}}
  {{- end -}}
{{- end -}}
{{- end -}}

{{- define "kubepools.controllerName" -}}
{{- $prefix := regexReplaceAll "-+$" (trunc 47 .Release.Name) "" -}}
{{- $name := default (printf "%s-pool-controller" $prefix) .Values.controller.serviceName -}}
{{- if not (regexMatch (include "kubepools.poolIDPattern" .) $name) -}}
  {{- fail "controller.serviceName must be a DNS label of at most 63 characters." -}}
{{- end -}}
{{- $name -}}
{{- end -}}

{{- define "kubepools.deploymentName" -}}
{{- $name := default (include "kubepools.controllerName" .) .Values.controller.deploymentName -}}
{{- if not (regexMatch (include "kubepools.poolIDPattern" .) $name) -}}
  {{- fail "controller.deploymentName must be a DNS label of at most 63 characters." -}}
{{- end -}}
{{- $name -}}
{{- end -}}

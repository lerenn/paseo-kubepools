{{/* Reject removed settings before any release is rendered. Scope checks to
     configuration fields, never user IDs or arbitrary Pod security profiles. */}}
{{- define "kubepools.checkNames" -}}
{{- $c := .Values.controller -}}
{{- $g := .Values.gateway -}}
{{- $removedParking := "Removed manualParking. Delete controller switches and principal workspace lists. Upgrade backends with complete values and --reset-values before the Gateway and plugin. See docs/manual-parking.md." -}}
{{- range $scope := list .Values $c $g -}}
  {{- if hasKey $scope "manualParking" -}}{{- fail $removedParking -}}{{- end -}}
  {{- range $old := list "legacyWorkspaceNames" "retainLegacyServingTLS" "sandbox" "profile" "profiles" -}}
    {{- if hasKey $scope $old -}}
      {{- fail (printf "Removed setting %s. Use poolDefaults, pool and pools. See docs/naming.md before upgrading." $old) -}}
    {{- end -}}
  {{- end -}}
  {{- range $principal := $scope.principals -}}
    {{- /* The JSON decoder also recognizes case variants of legacy principal fields. */ -}}
    {{- range $field := keys $principal -}}
      {{- if eq (lower $field) "manualparking" -}}{{- fail $removedParking -}}{{- end -}}
    {{- end -}}
    {{- if hasKey $principal "profiles" -}}{{- fail "Removed principal profiles. Use pools." -}}{{- end -}}
  {{- end -}}
{{- end -}}
{{- range $routes := list $g.backends $g.pools -}}
  {{- range $route := $routes -}}
    {{- if and (kindIs "map" $route) (hasKey $route "profile") -}}{{- fail "Removed route profile. Use pool." -}}{{- end -}}
  {{- end -}}
{{- end -}}
{{- if hasKey (default dict (default dict .Values.docker).admission) "profile" -}}{{- fail "Removed admission profile. Use pool." -}}{{- end -}}
{{- range $all := list .Values.pools $c.pools (list $c.poolDefaults $c.pool) -}}
  {{- range $spec := $all -}}
    {{- if and (kindIs "map" $spec) (hasKey $spec "manualParking") -}}{{- fail $removedParking -}}{{- end -}}
    {{- if and (kindIs "map" $spec) (hasKey $spec "profileChange") -}}{{- fail "Removed profileChange. Use poolChange." -}}{{- end -}}
  {{- end -}}
{{- end -}}
{{- if and (hasKey .Values "pools") (hasKey $c "pools") (not (deepEqual .Values.pools $c.pools)) -}}
  {{- fail "pools and controller.pools must agree." -}}
{{- end -}}
{{- if or (hasSuffix "-sandbox-controller" (default "" $c.serviceName)) (hasSuffix "-sandbox-controller" (default "" $c.deploymentName)) (hasSuffix "-sandbox-gateway" (default "" $g.serviceName)) -}}
  {{- fail "Removed Service or Deployment suffix. See docs/naming.md before switching controller or Gateway identity." -}}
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

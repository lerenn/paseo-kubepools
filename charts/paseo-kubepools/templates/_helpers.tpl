{{- define "kubepools.image" -}}
{{- default (printf "%s:v%s" .Values.imageRepository .Chart.AppVersion) .Values.image -}}
{{- end -}}

{{- /* The revision uses the original release inputs verbatim. The relay can
have a different repository and digest in each backend's effective pool. */ -}}
{{- define "kubepools.workspaceRelease" -}}
{{- if hasKey .Values.controller "workspaceRelease" -}}
  {{- $release := .Values.controller.workspaceRelease -}}
  {{- if not (and (kindIs "map" $release) (eq (len $release) 3) (kindIs "string" $release.appVersion) (kindIs "string" $release.image) (kindIs "string" $release.relayImage)) -}}
    {{- fail "controller.workspaceRelease requires exactly three strings: appVersion, image and relayImage. Use the original release inputs and effective relay." -}}
  {{- end -}}
  {{- if not (regexMatch "^[A-Za-z0-9][A-Za-z0-9.+_-]*$" $release.appVersion) -}}
    {{- fail "controller.workspaceRelease.appVersion must be the exact original chart AppVersion." -}}
  {{- end -}}
  {{- $part := "[a-z0-9]+(([.]|__?|-+)[a-z0-9]+)*" -}}
  {{- $repo := printf "^([a-zA-Z0-9.-]+:[0-9]+/)?(%s/)*%s" $part $part -}}
  {{- $tag := ":[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}" -}}
  {{- $pinned := printf "%s(%s)?@sha256:[a-f0-9]{64}$" $repo $tag -}}
  {{- if not (or (regexMatch $pinned $release.image) (regexMatch (printf "%s%s$" $repo $tag) $release.image)) -}}
    {{- fail "controller.workspaceRelease.image must be the exact tagged or digest-pinned image used to derive the previous Pod revision." -}}
  {{- end -}}
  {{- if not (regexMatch $pinned $release.relayImage) -}}
    {{- fail "controller.workspaceRelease.relayImage must be the exact digest-pinned relay image. Stop the upgrade if the old relay used only a tag." -}}
  {{- end -}}
  {{- $release | toJson -}}
{{- else -}}
  {{- $image := include "kubepools.image" . -}}
  {{- dict "appVersion" .Chart.AppVersion "image" $image "relayImage" $image | toJson -}}
{{- end -}}
{{- end -}}

{{- define "kubepools.podRevision" -}}
{{- $release := include "kubepools.workspaceRelease" . | fromJson -}}
{{- printf "%s:%s" $release.appVersion $release.image | sha256sum -}}
{{- end -}}

{{- define "kubepools.poolIDPattern" -}}
^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$
{{- end -}}

{{- define "kubepools.rawWorkspacePools" -}}
{{- $controller := default dict .Values.controller -}}
{{- $legacy := $controller.pools -}}
{{- if kindIs "invalid" $legacy -}}
  {{- $legacy = .Values.pools -}}
{{- end -}}
{{- $id := "" -}}
{{- $pool := dict -}}
{{- if not (kindIs "invalid" $controller.pool) -}}
  {{- if or $controller.pools .Values.pools -}}
    {{- fail "Use controller.pool or a legacy pools map. Remove legacy pools when migrating to controller.pool." -}}
  {{- end -}}
  {{- if not (kindIs "map" $controller.pool) -}}
    {{- fail "controller.pool must be an object." -}}
  {{- end -}}
  {{- $id = $controller.pool.id -}}
  {{- $pool = omit $controller.pool "id" -}}
{{- else -}}
  {{- if not (kindIs "map" $legacy) -}}
    {{- fail "Set controller.pool with a stable id and controller.image with a workspace image." -}}
  {{- end -}}
  {{- if gt (len $legacy) 1 -}}
    {{- fail "Each backend release supports one execution pool. Split the legacy pools map into separate backend releases and migrate Gateway routes and grants before upgrading." -}}
  {{- end -}}
  {{- range $name, $spec := $legacy -}}
    {{- $id = $name -}}
    {{- $pool = $spec -}}
  {{- end -}}
{{- end -}}
{{- if not (and (kindIs "string" $id) (regexMatch (include "kubepools.poolIDPattern" .) $id)) -}}
  {{- fail "Set controller.pool.id to a stable lowercase DNS label (the former map key when upgrading)." -}}
{{- end -}}
{{- if not (kindIs "map" $pool) -}}
  {{- fail "The execution pool must be an object." -}}
{{- end -}}
{{- $pool = deepCopy $pool -}}
{{- if not (kindIs "invalid" $controller.poolDefaults) -}}
  {{- $pool = include "kubepools.mergePool" (dict "id" $id "poolDefaults" $controller.poolDefaults "pool" $pool) | fromJson -}}
{{- end -}}
{{- $image := $controller.image -}}
{{- if hasKey $pool "image" -}}
  {{- /* An existing pool pin must take precedence over chart image defaults. */ -}}
  {{- $image = $pool.image -}}
{{- end -}}
{{- if not (and (kindIs "string" $image) (trim $image)) -}}
  {{- fail "Set controller.image to the workspace image containing your agent tools." -}}
{{- end -}}
{{- $_ := set $pool "image" $image -}}
{{- if and (kindIs "map" .Values.docker) (hasKey .Values.docker "admission") -}}
  {{- $admission := .Values.docker.admission -}}
  {{- if not (kindIs "map" $admission) -}}
    {{- fail "Legacy docker.admission must be an object. Move the guard settings to controller.pool.admission." -}}
  {{- end -}}
  {{- if hasKey $pool "admission" -}}
    {{- fail "Configure admission in one place. Move legacy docker.admission to controller.pool.admission and remove the old block." -}}
  {{- end -}}
  {{- if and $admission.enabled (not (deepEqual $admission.pool $id)) -}}
    {{- fail "Enabled legacy docker.admission.pool must match the sole execution pool ID." -}}
  {{- end -}}
  {{- $_ := set $pool "admission" (omit $admission "pool") -}}
{{- end -}}
{{- if hasKey $pool "admission" -}}
  {{- if not (and (kindIs "map" $pool.admission) (or (not (hasKey $pool.admission "enabled")) (kindIs "bool" $pool.admission.enabled))) -}}
    {{- fail "Pool admission must be an object with a boolean enabled field when supplied." -}}
  {{- end -}}
{{- end -}}
{{- dict $id $pool | toJson -}}
{{- end -}}

{{- /*
Pool-wide settings live in controller.poolDefaults (poolDefaults at the root of shared installation values),
and each backend's pool adds only what makes it different. Merge rules:
- Maps merge key by key, and the pool's value wins where it may set one.
- Lists and scalars from the pool replace the shared value whole. A null is an error.
- optionalMounts (by mount name) and sidecars (by container name) are unioned, and a name in both is an error.
- A pool may set only the keys below. Mounts, the MCP relay, session persistence and security
  contexts come from the shared block alone, so no pool can weaken them.
The resolved pool is validated as before and written to the controller config in the same shape.
*/ -}}
{{- define "kubepools.sharedKeys" -}}
{{- list "mcpRelay" "repository" "worktree" "sharedHome" "ssh" "optionalMounts" "sidecars" "container" "podSpec" "idleMinutes" "warmPoolCount" "poolChange" | toJson -}}
{{- end -}}
{{- define "kubepools.poolKeys" -}}
{{- dict
  "pool" (list "label" "description" "image" "admission" "docker" "firecrackerImage" "firecrackerResource" "appendPrivilegedSuffix" "container" "podSpec" "warmPoolCount" "warmPoolSizing" "idleMinutes" "poolChange" "optionalMounts" "sidecars" "mcpRelayEnabled")
  "container" (list "resources")
  "podSpec" (list "nodeSelector" "tolerations" "affinity" "topologySpreadConstraints" "priorityClassName" "runtimeClassName" "imagePullSecrets" "securityContext")
  "podSecurityContext" (list "supplementalGroups") | toJson -}}
{{- end -}}

{{- define "kubepools.rejectNull" -}}
{{- $path := index . 0 -}}
{{- $value := index . 1 -}}
{{- if kindIs "invalid" $value -}}
  {{- fail (printf "%s is null. Remove the key instead; a pool can't unset a pool-wide setting." $path) -}}
{{- end -}}
{{- if kindIs "map" $value -}}
  {{- range $key, $item := $value -}}
    {{- include "kubepools.rejectNull" (list (printf "%s.%s" $path $key) $item) -}}
  {{- end -}}
{{- end -}}
{{- if kindIs "slice" $value -}}
  {{- range $index, $item := $value -}}
    {{- include "kubepools.rejectNull" (list (printf "%s[%d]" $path $index) $item) -}}
  {{- end -}}
{{- end -}}
{{- end -}}

{{- define "kubepools.deepMerge" -}}
{{- $merged := deepCopy (index . 0) -}}
{{- range $key, $value := index . 1 -}}
  {{- if and (kindIs "map" $value) (kindIs "map" (get $merged $key)) -}}
    {{- $_ := set $merged $key (include "kubepools.deepMerge" (list (get $merged $key) $value) | fromJson) -}}
  {{- else -}}
    {{- $_ := set $merged $key $value -}}
  {{- end -}}
{{- end -}}
{{- $merged | toJson -}}
{{- end -}}

{{- define "kubepools.mergePool" -}}
{{- $id := .id -}}
{{- $poolDefaults := .poolDefaults -}}
{{- $pool := .pool -}}
{{- $where := "Set it under controller.poolDefaults (poolDefaults at the root of shared installation values) so every backend shares it." -}}
{{- if not (kindIs "map" $poolDefaults) -}}
  {{- fail "controller.poolDefaults must be an object." -}}
{{- end -}}
{{- include "kubepools.rejectNull" (list "controller.poolDefaults" $poolDefaults) -}}
{{- include "kubepools.rejectNull" (list (printf "Pool %s" $id) $pool) -}}
{{- $shared := include "kubepools.sharedKeys" . | fromJsonArray -}}
{{- range $key, $_ := $poolDefaults -}}
  {{- if not (has $key $shared) -}}
    {{- fail (printf "controller.poolDefaults.%s is not a pool-wide setting. Pool-wide settings: %s. Set per-backend settings in controller.pool." $key (join ", " $shared)) -}}
  {{- end -}}
{{- end -}}
{{- $allowed := include "kubepools.poolKeys" . | fromJson -}}
{{- range $key, $value := $pool -}}
  {{- /* Removed and backend-level keys fail later with their own migration message. */ -}}
  {{- if not (or (has $key $allowed.pool) (has $key (list "trustedSharedProjects" "sessionPersistence"))) -}}
    {{- fail (printf "Pool %s sets %s, which is pool-wide. %s" $id $key $where) -}}
  {{- end -}}
{{- end -}}
{{- range $key := list "container" "podSpec" -}}
  {{- if hasKey $pool $key -}}
    {{- if not (kindIs "map" (get $pool $key)) -}}
      {{- fail (printf "Pool %s %s must be an object." $id $key) -}}
    {{- end -}}
    {{- range $field, $_ := get $pool $key -}}
      {{- if not (has $field (get $allowed $key)) -}}
        {{- fail (printf "Pool %s sets %s.%s, which is pool-wide. A pool may set %s.%s only. %s" $id $key $field $key (join (printf ", %s." $key) (get $allowed $key)) $where) -}}
      {{- end -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- $podSecurity := (default dict $pool.podSpec).securityContext -}}
{{- if not (kindIs "invalid" $podSecurity) -}}
  {{- if not (kindIs "map" $podSecurity) -}}
    {{- fail (printf "Pool %s podSpec.securityContext must be an object." $id) -}}
  {{- end -}}
  {{- range $field, $_ := $podSecurity -}}
    {{- if not (has $field $allowed.podSecurityContext) -}}
      {{- fail (printf "Pool %s sets podSpec.securityContext.%s, which is pool-wide. A pool may set podSpec.securityContext.supplementalGroups only. %s" $id $field $where) -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- $merged := include "kubepools.deepMerge" (list (omit $poolDefaults "mcpRelay" "optionalMounts" "sidecars") (omit $pool "optionalMounts" "sidecars")) | fromJson -}}
{{- if or (hasKey $poolDefaults "optionalMounts") (hasKey $pool "optionalMounts") -}}
  {{- $mounts := default dict $poolDefaults.optionalMounts -}}
  {{- $extra := default dict $pool.optionalMounts -}}
  {{- if not (and (kindIs "map" $mounts) (kindIs "map" $extra)) -}}
    {{- fail "optionalMounts must be a map of mount names." -}}
  {{- end -}}
  {{- range $name, $mount := $extra -}}
    {{- if hasKey $mounts $name -}}
      {{- fail (printf "Pool %s defines optional mount %s, which controller.poolDefaults already defines. A pool may add mounts but not replace shared ones." $id $name) -}}
    {{- end -}}
  {{- end -}}
  {{- $_ := set $merged "optionalMounts" (merge (deepCopy $extra) (deepCopy $mounts)) -}}
{{- end -}}
{{- if or (hasKey $poolDefaults "sidecars") (hasKey $pool "sidecars") -}}
  {{- $sidecars := default list $poolDefaults.sidecars -}}
  {{- $extra := default list $pool.sidecars -}}
  {{- if not (and (kindIs "slice" $sidecars) (kindIs "slice" $extra)) -}}
    {{- fail "sidecars must be a list of containers." -}}
  {{- end -}}
  {{- range $container := concat $sidecars $extra -}}
    {{- if not (and (kindIs "map" $container) (kindIs "string" $container.name)) -}}
      {{- fail "Each sidecar must be a container object with a name." -}}
    {{- end -}}
  {{- end -}}
  {{- $own := list -}}
  {{- range $container := $extra -}}
    {{- range $sidecars -}}
      {{- if eq .name $container.name -}}
        {{- fail (printf "Pool %s defines sidecar %s, which controller.poolDefaults already defines. A pool may add sidecars but not replace shared ones." $id $container.name) -}}
      {{- end -}}
    {{- end -}}
    {{- /* A pool sidecar gets no volumes and runs as non-root, so it can't reach workspace files. */ -}}
    {{- range $field := list "volumeMounts" "volumeDevices" "securityContext" -}}
      {{- if hasKey $container $field -}}
        {{- fail (printf "Pool %s sidecar %s sets %s. Pool sidecars run as non-root with no volumes; define sidecars that need mounts or a security context under controller.poolDefaults." $id $container.name $field) -}}
      {{- end -}}
    {{- end -}}
    {{- $own = append $own (merge (dict "securityContext" (dict "runAsNonRoot" true)) $container) -}}
  {{- end -}}
  {{- $_ := set $merged "sidecars" (concat $sidecars $own) -}}
{{- end -}}
{{- $merged | toJson -}}
{{- end -}}

{{- /* The MCP relay settings: controller.poolDefaults.mcpRelay, or the legacy controller.mcpRelay. */ -}}
{{- define "kubepools.mcpRelaySettings" -}}
{{- $controller := default dict .Values.controller -}}
{{- $poolDefaults := default dict $controller.poolDefaults -}}
{{- $relay := $poolDefaults.mcpRelay -}}
{{- if not (kindIs "invalid" $controller.mcpRelay) -}}
  {{- if and (not (kindIs "invalid" $relay)) (not (deepEqual $relay $controller.mcpRelay)) -}}
    {{- fail "controller.mcpRelay differs from controller.poolDefaults.mcpRelay. Keep only controller.poolDefaults.mcpRelay." -}}
  {{- end -}}
  {{- $relay = $controller.mcpRelay -}}
{{- end -}}
{{- default dict $relay | toJson -}}
{{- end -}}

{{- /*
poolDefaults.ssh: { enabled: true, path: .ssh, hosts: [github.com] } by default. Active only with a shared home,
whose claim holds the daemon's home; otherwise NOTES and the installation helper warn.
*/ -}}
{{- define "kubepools.ssh" -}}
{{- $values := .values -}}
{{- if kindIs "invalid" $values -}}{{- $values = dict -}}{{- end -}}
{{- if not (kindIs "map" $values) -}}
  {{- fail "poolDefaults.ssh must be an object with enabled, path and hosts." -}}
{{- end -}}
{{- range $key, $_ := $values -}}
  {{- if not (has $key (list "enabled" "path" "hosts")) -}}
    {{- fail (printf "poolDefaults.ssh.%s is not a setting. Use enabled, path and hosts." $key) -}}
  {{- end -}}
{{- end -}}
{{- $enabled := true -}}
{{- if hasKey $values "enabled" -}}
  {{- if not (kindIs "bool" $values.enabled) -}}{{- fail "poolDefaults.ssh.enabled must be true or false." -}}{{- end -}}
  {{- $enabled = $values.enabled -}}
{{- end -}}
{{- $path := ".ssh" -}}
{{- if hasKey $values "path" -}}{{- $path = $values.path -}}{{- end -}}
{{- if not (and (kindIs "string" $path) (regexMatch `^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$` $path) (not (regexMatch `(^|/)\.\.?(/|$)` $path))) -}}
  {{- fail "poolDefaults.ssh.path must be a relative path on the shared home, such as .ssh." -}}
{{- end -}}
{{- $hosts := list "github.com" -}}
{{- if hasKey $values "hosts" -}}{{- $hosts = $values.hosts -}}{{- end -}}
{{- if not (and (kindIs "slice" $hosts) (ge (len $hosts) 1) (le (len $hosts) 16)) -}}
  {{- fail "poolDefaults.ssh.hosts must list 1 to 16 hosts or host/owner prefixes." -}}
{{- end -}}
{{- range $hosts -}}
  {{- if not (and (kindIs "string" .) (le (len .) 300) (le (len (first (splitList "/" .))) 253) (regexMatch `^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*(/[A-Za-z0-9_][A-Za-z0-9._-]{0,99})*$` .)) -}}
    {{- fail (printf "poolDefaults.ssh.hosts: %v is not a host or host/owner prefix." .) -}}
  {{- end -}}
{{- end -}}
{{- dict "enabled" $enabled "path" $path "hosts" $hosts "active" (and $enabled (not (kindIs "invalid" .sharedHome)) (not (empty .sharedHome))) | toJson -}}
{{- end -}}

{{- define "kubepools.gitConfigMap" -}}
{{- printf "%s-workspace-git" (include "kubepools.controllerName" . | trunc 49 | trimSuffix "-") -}}
{{- end -}}

{{- /* The generated system Git config; Git uses it inside SSH-enabled workspaces. */ -}}
{{- define "kubepools.gitConfig" -}}
{{- range . -}}
{{- $parts := splitList "/" . -}}
{{- $host := first $parts -}}
{{- $path := "" -}}
{{- if gt (len $parts) 1 }}{{ $path = printf "%s/" (rest $parts | join "/") }}{{ end -}}
[url "git@{{ $host }}:{{ $path }}"]
	insteadOf = https://{{ $host }}/{{ $path }}
	insteadOf = ssh://git@{{ $host }}/{{ $path }}
	insteadOf = git@{{ $host }}:{{ $path }}
	pushInsteadOf = https://{{ $host }}/{{ $path }}
	pushInsteadOf = ssh://git@{{ $host }}/{{ $path }}
	pushInsteadOf = git@{{ $host }}:{{ $path }}
{{ end -}}
[include]
	path = /etc/gitconfig
[core]
	sshCommand = ssh -o StrictHostKeyChecking=yes -o BatchMode=yes
{{ end -}}

{{- define "kubepools.workspacePools" -}}
{{- $pools := include "kubepools.rawWorkspacePools" . | fromJson -}}
{{- $release := include "kubepools.workspaceRelease" . | fromJson -}}
{{- /* Every workspace pod carries the MCP relay, so agents always reach Paseo's MCP tools. */ -}}
{{- $relay := include "kubepools.mcpRelaySettings" . | fromJson -}}
{{- if not (and (kindIs "string" $relay.upstreamURL) (regexMatch `^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?/mcp/agents$` $relay.upstreamURL) (kindIs "string" $relay.caSecretName) (regexMatch "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$" $relay.caSecretName)) -}}
  {{- fail "Every workspace needs the MCP relay to reach Paseo's tools. Set controller.poolDefaults.mcpRelay.upstreamURL to the daemon's private HTTPS /mcp/agents endpoint and controller.poolDefaults.mcpRelay.caSecretName to its CA Secret (poolDefaults.mcpRelay at the root of shared installation values). See docs/setup-advanced.md#paseo-mcp-tools-in-workspaces." -}}
{{- end -}}
{{- $resolved := dict -}}
{{- range $name, $pool := $pools -}}
  {{- $pool = deepCopy $pool -}}
  {{- if hasKey $pool "mcpRelay" -}}
    {{- fail "Configure the MCP relay once, in controller.poolDefaults.mcpRelay." -}}
  {{- end -}}
  {{- /* mcpRelayEnabled is accepted for one release, as true only; the relay can't be turned off. */ -}}
  {{- if and (hasKey $pool "mcpRelayEnabled") (not (and (kindIs "bool" $pool.mcpRelayEnabled) $pool.mcpRelayEnabled)) -}}
    {{- fail (printf "Pool %s sets mcpRelayEnabled: %v, but every workspace now has the MCP relay. Remove mcpRelayEnabled." $name $pool.mcpRelayEnabled) -}}
  {{- end -}}
  {{- $_ := set $pool "mcpRelay" (dict "upstreamURL" $relay.upstreamURL "caSecretName" $relay.caSecretName "image" $release.relayImage) -}}
  {{- $_ := unset $pool "mcpRelayEnabled" -}}
  {{- if hasKey $pool "description" -}}
    {{- $description := $pool.description -}}
    {{- if not (and (kindIs "string" $description) (trim $description) (regexMatch "^.{1,200}$" $description) (not (regexMatch `[\x00-\x1f\x7f-\x{9f}]` $description))) -}}
      {{- fail (printf "Pool %s description must be one line of 1 to 200 characters." $name) -}}
    {{- end -}}
  {{- end -}}
  {{- if hasKey $pool "trustedSharedProjects" -}}
    {{- fail (printf "Pool %s: trustedSharedProjects was removed. Each warm pod now mounts exactly one prepared checkout, so delete trustedSharedProjects and keep warmPoolCount (see docs/setup-advanced.md#warm-pods)." $name) -}}
  {{- end -}}
  {{- if hasKey $pool "warmPoolCount" -}}
    {{- $count := toJson $pool.warmPoolCount -}}
    {{- if or (not (regexMatch "^(0|[1-9][0-9]{0,3})$" $count)) (gt (int64 $count) 64) -}}
      {{- fail (printf "Pool %s warmPoolCount must be an integer between 0 and 64." $name) -}}
    {{- end -}}
    {{- if eq $count "0" -}}
      {{- $_ := unset $pool "warmPoolCount" -}}
    {{- end -}}
  {{- end -}}
  {{- if hasKey $pool "warmPoolSizing" -}}
    {{- $sizing := $pool.warmPoolSizing -}}
    {{- if or (ne $name "standard") (not (kindIs "map" $sizing)) -}}
      {{- fail "warmPoolSizing is available on the standard pool and requires min and max." -}}
    {{- end -}}
    {{- $min := toJson $sizing.min -}}
    {{- $max := toJson $sizing.max -}}
    {{- if or (ne (len $sizing) 2) (not (regexMatch "^[1-9][0-9]?$" $min)) (not (regexMatch "^[1-9][0-9]?$" $max)) (gt (int $min) (int $max)) (gt (int $max) 64) -}}
      {{- fail "warmPoolSizing requires integer bounds 1 <= min <= max <= 64." -}}
    {{- end -}}
  {{- end -}}
  {{- with $pool.sharedHome -}}
    {{- $enabled := true -}}
    {{- if hasKey . "gitConfig" -}}
      {{- if not (kindIs "bool" .gitConfig) -}}{{- fail "sharedHome.gitConfig must be true or false." -}}{{- end -}}
      {{- $enabled = .gitConfig -}}
      {{- $_ := unset . "gitConfig" -}}
    {{- end -}}
    {{- $mounts := default list .mounts -}}
    {{- range $mounts -}}
      {{- if eq .mountPath "/home/paseo/.gitconfig" -}}{{- $enabled = false -}}{{- end -}}
    {{- end -}}
    {{- if $enabled -}}
      {{- $_ := set . "mounts" (append $mounts (dict "subPath" ".gitconfig" "mountPath" "/home/paseo/.gitconfig" "access" "ro")) -}}
    {{- end -}}
  {{- end -}}
  {{- if and $pool.sharedHome (hasKey $pool.sharedHome "providers") -}}
    {{- $providers := $pool.sharedHome.providers -}}
    {{- if not (kindIs "map" $providers) -}}
      {{- fail "sharedHome.providers must be a map of codex and claude booleans." -}}
    {{- end -}}
    {{- $mounts := default (list) $pool.sharedHome.mounts -}}
    {{- $files := dict "codex" (list ".codex/auth.json" ".codex/config.toml" ".codex/.credentials.json") "claude" (list ".claude/.credentials.json" ".claude/settings.json") -}}
    {{- range $provider, $enabled := $providers -}}
      {{- if not (and (hasKey $files $provider) (kindIs "bool" $enabled)) -}}
        {{- fail "sharedHome.providers accepts only codex and claude booleans." -}}
      {{- end -}}
      {{- if $enabled -}}
        {{- range index $files $provider -}}
          {{- /* Workspaces mount the plugin's credential mirror, never the daemon's own files. */ -}}
          {{- $mounts = append $mounts (dict "subPath" (printf ".paseo-sandbox/credentials/%s" .) "mountPath" (printf "/home/paseo/%s" .) "access" "ro") -}}
        {{- end -}}
      {{- end -}}
    {{- end -}}
    {{- $_ := set $pool.sharedHome "mounts" $mounts -}}
    {{- $_ := unset $pool.sharedHome "providers" -}}
  {{- end -}}
  {{- /* SSH keys from the shared home (internal/podspec), on by default. */ -}}
  {{- $ssh := include "kubepools.ssh" (dict "values" $pool.ssh "sharedHome" $pool.sharedHome) | fromJson -}}
  {{- $_ := unset $pool "ssh" -}}
  {{- if $ssh.active -}}
    {{- /* The SSH directory must not be reachable through another shared-home mount (internal/podspec). */ -}}
    {{- $taken := list ".paseo" ".paseo-sandbox" ".claude" ".codex" -}}
    {{- range (default list $pool.sharedHome.mounts) -}}{{- $taken = append $taken .subPath -}}{{- end -}}
    {{- range $taken := $taken -}}
      {{- if or (eq $taken $ssh.path) (hasPrefix (printf "%s/" $taken) $ssh.path) (hasPrefix (printf "%s/" $ssh.path) $taken) -}}
        {{- fail (printf "poolDefaults.ssh.path %s overlaps %s on the shared home. Point it at a directory no other mount exposes." $ssh.path $taken) -}}
      {{- end -}}
    {{- end -}}
    {{- $_ := set $pool "ssh" (dict "path" $ssh.path "hosts" $ssh.hosts "gitConfigMap" (include "kubepools.gitConfigMap" $)) -}}
  {{- end -}}
  {{- if hasKey $pool "sessionPersistence" -}}
    {{- fail "Move pool.sessionPersistence storage settings to controller.sessionStorage; Claude and Codex session persistence is required." -}}
  {{- end -}}
  {{- $storage := default dict (default dict $.Values.controller).sessionStorage -}}
  {{- if not (and (kindIs "map" $storage) (kindIs "string" $storage.claimName) (regexMatch (include "kubepools.poolIDPattern" $) $storage.claimName)) -}}
    {{- fail "Set controller.sessionStorage.claimName to a dedicated, initialized session PVC before installing or upgrading a backend." -}}
  {{- end -}}
  {{- if omit $storage "claimName" "gid" "claudeConfigDir" "codexConfigDir" "nfsSyncExport" "accessMode" -}}
    {{- fail "controller.sessionStorage accepts claimName, gid, claudeConfigDir, codexConfigDir, nfsSyncExport and accessMode." -}}
  {{- end -}}
  {{- if and (hasKey $storage "nfsSyncExport") (not (kindIs "bool" $storage.nfsSyncExport)) -}}
    {{- fail "controller.sessionStorage.nfsSyncExport must be true or false." -}}
  {{- end -}}
  {{- $gid := get (merge $storage (dict "gid" 1000)) "gid" -}}
  {{- $harnesses := dict "claude" (dict "configDir" (default "/home/paseo/.claude" $storage.claudeConfigDir)) "codex" (dict "configDir" (default "/home/paseo/.codex" $storage.codexConfigDir)) -}}
  {{- if not (regexMatch "^[1-9][0-9]*$" (toString $gid)) -}}
    {{- fail "controller.sessionStorage.gid must be a positive numeric group ID." -}}
  {{- end -}}
  {{- range $mapping := $harnesses -}}
    {{- if not (and (kindIs "string" $mapping.configDir) (hasPrefix "/" $mapping.configDir)) -}}
      {{- fail "Session storage config directories must be absolute paths." -}}
    {{- end -}}
  {{- end -}}
  {{- $podSecurity := default dict (default dict $pool.podSpec).securityContext -}}
  {{- $mainSecurity := default dict (default dict $pool.container).securityContext -}}
  {{- $security := mergeOverwrite (deepCopy $podSecurity) $mainSecurity -}}
  {{- if or (not (regexMatch "^[1-9][0-9]*$" (toString $security.runAsUser))) (eq (int $security.runAsUser) 10001) (ne (int $security.runAsGroup) (int $gid)) (hasKey $podSecurity "fsGroup") -}}
    {{- fail "Configure a non-root workspace runAsUser other than 10001 and runAsGroup matching controller.sessionStorage.gid, with no pod fsGroup." -}}
  {{- end -}}
  {{- $_ := set $pool "sessionPersistence" (dict "claimName" $storage.claimName "gid" (int $gid) "harnesses" $harnesses) -}}
  {{- $_ := set $resolved $name $pool -}}
{{- end -}}
{{- $resolved | toJson -}}
{{- end -}}

{{- define "kubepools.pathPattern" -}}
{{- $segment := "[A-Za-z0-9_-][A-Za-z0-9._-]*" -}}
{{- if .pathDepth -}}
{{- printf "(%s/){%d}%s" $segment (sub (int .pathDepth) 1) $segment -}}
{{- else -}}
{{- printf "(%s/)*%s" $segment $segment -}}
{{- end -}}
{{- end -}}

{{- define "kubepools.backendTLSNames" -}}
{{- $controller := default dict .Values.controller -}}
{{- $name := include "kubepools.controllerName" . -}}
{{- $managed := printf "%s-mtls" ($name | trunc 57 | trimSuffix "-") -}}
{{- $serving := coalesce $controller.tlsSecretName .Values.tlsSecretName -}}
{{- $tls := default $managed $serving -}}
{{- dict "managed" $managed "serving" $tls "ca" (default $managed $controller.gatewayClientCASecretName) | toJson -}}
{{- end -}}

{{- define "kubepools.gatewayConfig" -}}
{{- $gateway := .Values.gateway -}}
{{- $pattern := include "kubepools.poolIDPattern" . -}}
{{- $backends := dict -}}
{{- $routes := dict -}}
{{- $legacy := $gateway.pools -}}
{{- if not (or (kindIs "invalid" $legacy) (kindIs "map" $legacy)) -}}
  {{- fail "Legacy gateway.pools must be a map." -}}
{{- end -}}
{{- range $id, $backend := required "Configure gateway.backends." $gateway.backends -}}
  {{- if not (and (regexMatch $pattern $id) (kindIs "map" $backend)) -}}
    {{- fail "Each Gateway backend requires a lowercase DNS label ID and a configuration object." -}}
  {{- end -}}
  {{- if $legacy -}}
    {{- if or (hasKey $backend "alias") (hasKey $backend "pool") (hasKey $backend "privileged") -}}
      {{- fail "Use routing fields under gateway.backends or the legacy gateway.pools map. Remove the legacy map after migrating all routes." -}}
    {{- end -}}
  {{- else -}}
    {{- $alias := $id -}}
    {{- if hasKey $backend "alias" -}}
      {{- $alias = $backend.alias -}}
    {{- end -}}
    {{- $pool := $alias -}}
    {{- if hasKey $backend "pool" -}}
      {{- $pool = $backend.pool -}}
    {{- end -}}
    {{- $privileged := false -}}
    {{- if hasKey $backend "privileged" -}}
      {{- $privileged = $backend.privileged -}}
    {{- end -}}
    {{- if not (and (kindIs "string" $alias) (regexMatch $pattern $alias)) -}}
      {{- fail (printf "Gateway backend %s requires a valid pool alias." $id) -}}
    {{- end -}}
    {{- if hasKey $routes $alias -}}
      {{- fail (printf "Gateway pool alias %s is configured on multiple backends." $alias) -}}
    {{- end -}}
    {{- $_ := set $routes $alias (dict "backend" $id "pool" $pool "privileged" $privileged) -}}
  {{- end -}}
  {{- $_ := set $backends $id (omit $backend "alias" "pool" "privileged") -}}
{{- end -}}
{{- if $legacy -}}
  {{- $routes = $legacy -}}
{{- end -}}
{{- $backendPools := dict -}}
{{- range $alias, $route := $routes -}}
  {{- if not (and (regexMatch $pattern $alias) (kindIs "map" $route) (kindIs "string" $route.backend) (hasKey $backends $route.backend) (kindIs "string" $route.pool) (regexMatch $pattern $route.pool) (kindIs "bool" $route.privileged)) -}}
    {{- fail (printf "Gateway route %s requires a valid backend, controller pool ID and boolean privilege setting." $alias) -}}
  {{- end -}}
  {{- if and (hasKey $backendPools $route.backend) (ne (get $backendPools $route.backend) $route.pool) -}}
    {{- fail (printf "Gateway backend %s routes to multiple controller pools. Split them into separate backend releases and migrate routes and grants before upgrading." $route.backend) -}}
  {{- end -}}
  {{- $_ := set $backendPools $route.backend $route.pool -}}
{{- end -}}
{{- $standard := get $routes "standard" -}}
{{- if or (not $standard) $standard.privileged -}}
  {{- fail "Configure an unprivileged standard Gateway pool." -}}
{{- end -}}
{{- with get $routes "docker" -}}
  {{- if or (not .privileged) (eq .backend $standard.backend) -}}
    {{- fail "The Docker Gateway pool requires a separate privileged backend." -}}
  {{- end -}}
{{- end -}}
{{- $principals := required "Configure gateway.principals." $gateway.principals -}}
{{- $owners := dict -}}
{{- range $name, $principal := $principals -}}
  {{- if not (and (kindIs "slice" $principal.pools) $principal.pools (kindIs "map" $principal.backendPrincipals)) -}}
    {{- fail (printf "Gateway principal %s requires explicit pools and backendPrincipals grants." $name) -}}
  {{- end -}}
  {{- range $alias := $principal.pools -}}
    {{- if not (and (kindIs "string" $alias) (hasKey $routes $alias)) -}}
      {{- fail (printf "Gateway principal %s grants unknown pool alias %v. Preserve the alias when migrating routes." $name $alias) -}}
    {{- end -}}
    {{- $backend := (get $routes $alias).backend -}}
    {{- $target := get $principal.backendPrincipals $backend -}}
    {{- if not (and (kindIs "string" $target) (regexMatch $pattern $target)) -}}
      {{- fail (printf "Gateway principal %s requires an explicit backend principal for pool %s." $name $alias) -}}
    {{- end -}}
    {{- $key := printf "%s/%s" $backend $target -}}
    {{- if and (hasKey $owners $key) (ne (get $owners $key) $name) -}}
      {{- fail "Each backend principal must belong to one Gateway principal." -}}
    {{- end -}}
    {{- $_ := set $owners $key $name -}}
  {{- end -}}
{{- end -}}
{{- dict "backends" $backends "pools" $routes "principals" $principals "clientIdentity" $gateway.clientIdentity | toJson -}}
{{- end -}}

{{- define "kubepools.installationRole" -}}
{{- include "kubepools.checkNames" . -}}
{{- default "gateway" (default dict .Values.installation).role -}}
{{- end -}}

{{- /*
The session bootstrap Job prepares the claim's data/ directory and moves a drained
v0.7.0/v0.8.0 root layout into it. It runs as the controller UID with no capabilities,
never deletes anything, and its exact command is pinned by the session-claim policy.
*/}}
{{- define "kubepools.sessionBootstrap" -}}
{{- $pools := include "kubepools.workspacePools" . | fromJson -}}
{{- $gid := int (first (values $pools)).sessionPersistence.gid -}}
{{- dict "name" (printf "%s-session-bootstrap" (include "kubepools.controllerName" . | trunc 45 | trimSuffix "-")) "command" (list "/paseo-session-bootstrap" (toString $gid)) | toJson -}}
{{- end -}}

{{- /* The controller image's repository, without its tag or digest. Policies pin the
repository rather than one release, so an upgrade's new pods pass the old policy too. */}}
{{- define "kubepools.imageRepository" -}}
{{- regexReplaceAll "(@sha256:[a-f0-9]+|:[^:/@]+)$" (include "kubepools.image" .) "" -}}
{{- end -}}

{{- /* CEL for the session bootstrap Job's pod, shared by every policy that admits it.
Expects a dict with the chart root as "root" and the Job controller username as "user". */}}
{{- define "kubepools.sessionBootstrapPodCEL" -}}
{{- $pools := include "kubepools.workspacePools" .root | fromJson -}}
{{- $sessions := (first (values $pools)).sessionPersistence -}}
{{- $bootstrap := include "kubepools.sessionBootstrap" .root | fromJson -}}
request.userInfo.username == {{ .user | toJson }} &&
has(object.metadata.ownerReferences) && size(object.metadata.ownerReferences) == 1 &&
object.metadata.ownerReferences[0].kind == 'Job' &&
object.metadata.ownerReferences[0].name == {{ $bootstrap.name | toJson }} &&
size(object.spec.volumes.filter(v, has(v.persistentVolumeClaim))) == 1 &&
object.spec.volumes.exists(v, v.name == 'session-storage' && has(v.persistentVolumeClaim) &&
  v.persistentVolumeClaim.claimName == {{ $sessions.claimName | toJson }}) &&
(!has(object.spec.initContainers) || size(object.spec.initContainers) == 0) &&
(!has(object.spec.ephemeralContainers) || size(object.spec.ephemeralContainers) == 0) &&
(!has(object.spec.hostNetwork) || !object.spec.hostNetwork) &&
(!has(object.spec.hostPID) || !object.spec.hostPID) &&
(!has(object.spec.hostIPC) || !object.spec.hostIPC) &&
size(object.spec.containers) == 1 &&
object.spec.containers.all(c, c.name == 'bootstrap' &&
  c.image.matches({{ printf "^%s[:@][^/]+$" (regexQuoteMeta (include "kubepools.imageRepository" .root)) | toJson }}) &&
  has(c.command) && c.command == {{ $bootstrap.command | toJson }} && !has(c.args) &&
  !has(c.env) && !has(c.envFrom) && !has(c.lifecycle) && !has(c.ports) &&
  has(c.volumeMounts) && size(c.volumeMounts) == 1 &&
  c.volumeMounts[0].name == 'session-storage' && c.volumeMounts[0].mountPath == '/claim' &&
  !has(c.volumeMounts[0].subPath) && !has(c.volumeMounts[0].subPathExpr) &&
  has(c.securityContext) &&
  has(c.securityContext.runAsUser) && c.securityContext.runAsUser == 10001 &&
  has(c.securityContext.runAsGroup) && c.securityContext.runAsGroup == {{ int $sessions.gid }} &&
  has(c.securityContext.runAsNonRoot) && c.securityContext.runAsNonRoot &&
  has(c.securityContext.allowPrivilegeEscalation) && !c.securityContext.allowPrivilegeEscalation &&
  has(c.securityContext.capabilities) && c.securityContext.capabilities.drop == ['ALL'] &&
  (!has(c.securityContext.capabilities.add) || size(c.securityContext.capabilities.add) == 0) &&
  (!has(c.securityContext.privileged) || !c.securityContext.privileged))
{{- end -}}

{{- define "kubepools.podHasLease" -}}
{{- $configured := false -}}
{{- range .spec.containers -}}
  {{- range .env -}}
    {{- if and (eq .name $.env) (eq .value "true") -}}
      {{- $configured = true -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- $configured -}}
{{- end -}}

{{- define "kubepools.rollingUpdate" -}}
{{- if not (deepEqual .settings.enabled true) -}}
  {{- fail (printf "%s.rollingUpdate.enabled must be true. Use rollingUpdate.bootstrap=true only for the maintenance bootstrap." .component) -}}
{{- end -}}
{{- if not (kindIs "bool" .settings.bootstrap) -}}
  {{- fail (printf "%s.rollingUpdate.bootstrap must be true or false." .component) -}}
{{- end -}}
{{- $rolling := not .settings.bootstrap -}}
{{- if .root.Release.IsUpgrade -}}
  {{- $namespace := .root.Release.Namespace -}}
  {{- $existing := lookup "apps/v1" "Deployment" $namespace .deployment -}}
  {{- if and $rolling $existing (ne (include "kubepools.podHasLease" (dict "spec" $existing.spec.template.spec "env" .leadershipEnv)) "true") -}}
    {{- fail (printf "%s is configured without Lease leadership. Drain it and use %s.rollingUpdate.bootstrap=true for the maintenance upgrade." .deployment .component) -}}
  {{- end -}}
  {{- $pods := lookup "v1" "Pod" $namespace "" -}}
  {{- range $pods.items -}}
    {{- $labels := default dict .metadata.labels -}}
    {{- $componentPod := eq (get $labels "app.kubernetes.io/name") $.deployment -}}
    {{- $workspacePod := and (eq $.component "controller") (has (get $labels "app.kubernetes.io/managed-by") (list "paseo-pool-controller" "paseo-sandbox-controller")) (eq (get $labels "app.kubernetes.io/instance") $.service) -}}
    {{- if or $componentPod $workspacePod -}}
      {{- if and $componentPod (ne (include "kubepools.podHasLease" (dict "spec" .spec "env" $.leadershipEnv)) "true") -}}
        {{- fail (printf "Lease-unaware Pod %s still exists. Drain and scale %s to zero before the maintenance upgrade." .metadata.name $.deployment) -}}
      {{- end -}}
      {{- $mounted := "" -}}
      {{- range .spec.volumes -}}
        {{- if and (eq .name $.volume) .persistentVolumeClaim -}}
          {{- $mounted = .persistentVolumeClaim.claimName -}}
        {{- end -}}
      {{- end -}}
      {{- if ne $mounted $.claim -}}
        {{- fail (printf "Pod %s is using claim %q. Retire the existing state writers before switching %s to %q." .metadata.name $mounted $.deployment $.claim) -}}
      {{- end -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- $rolling -}}
{{- end -}}

{{- define "kubepools.rolloutAccessMode" -}}
{{- if .rolling -}}
  {{- $declared := default dict (index (default dict .root.Values.persistentVolumeClaims) .claim) -}}
  {{- $existing := lookup "v1" "PersistentVolumeClaim" .root.Release.Namespace .claim -}}
  {{- $modes := default list $declared.accessModes -}}
  {{- if $existing -}}
    {{- if eq (default "Filesystem" $existing.spec.volumeMode) "Block" -}}
      {{- fail (printf "%s requires a filesystem claim for rolling updates." .setting) -}}
    {{- end -}}
    {{- $modes = $existing.spec.accessModes -}}
  {{- end -}}
  {{- $mode := default "" .mode -}}
  {{- if and (not $mode) (has "ReadWriteMany" $modes) -}}{{- $mode = "ReadWriteMany" -}}{{- end -}}
  {{- if and (not $mode) (has "ReadWriteOnce" $modes) -}}{{- $mode = "ReadWriteOnce" -}}{{- end -}}
  {{- if or (not (has $mode (list "ReadWriteMany" "ReadWriteOnce"))) (and $modes (not (has $mode $modes))) -}}
    {{- fail (printf "%s must match a ReadWriteMany or ReadWriteOnce claim for rolling updates. Set rollingUpdate.bootstrap=true to use Recreate." .setting) -}}
  {{- end -}}
  {{- $mode -}}
{{- end -}}
{{- end -}}

{{- define "kubepools.rolloutDrainGrace" -}}
{{- $value := .default -}}
{{- if and (hasKey .values "drainGraceMs") (ne .values.drainGraceMs nil) -}}
  {{- $value = .values.drainGraceMs -}}
{{- end -}}
{{- if or (not (regexMatch "^[0-9]+$" (toString $value))) (gt (int $value) 3540000) -}}
  {{- fail "drainGraceMs must be an integer between 0 and 3540000." -}}
{{- end -}}
{{- $value -}}
{{- end -}}

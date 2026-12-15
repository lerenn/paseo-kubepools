{{- define "sandbox.controllerName" -}}
{{- printf "%s-sandbox-controller" .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "sandbox.image" -}}
{{- default (printf "%s:v%s" .Values.imageRepository .Chart.AppVersion) .Values.image -}}
{{- end -}}

{{- define "sandbox.podRevision" -}}
{{- printf "%s:%s" .Chart.AppVersion (include "sandbox.image" .) | sha256sum -}}
{{- end -}}

{{- define "sandbox.profileIDPattern" -}}
^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$
{{- end -}}

{{- define "sandbox.rawWorkspaceProfiles" -}}
{{- $controller := default dict .Values.controller -}}
{{- $legacy := $controller.profiles -}}
{{- if kindIs "invalid" $legacy -}}
  {{- $legacy = .Values.profiles -}}
{{- end -}}
{{- $id := "" -}}
{{- $profile := dict -}}
{{- if not (kindIs "invalid" $controller.profile) -}}
  {{- if or $controller.profiles .Values.profiles -}}
    {{- fail "Use controller.profile or a legacy profiles map. Remove legacy profiles when migrating to controller.profile." -}}
  {{- end -}}
  {{- if not (kindIs "map" $controller.profile) -}}
    {{- fail "controller.profile must be an object." -}}
  {{- end -}}
  {{- $id = $controller.profile.id -}}
  {{- $profile = omit $controller.profile "id" -}}
{{- else -}}
  {{- if not (kindIs "map" $legacy) -}}
    {{- fail "Set controller.profile with a stable id and controller.image with a sandbox image." -}}
  {{- end -}}
  {{- if gt (len $legacy) 1 -}}
    {{- fail "Each backend release supports one execution profile. Split the legacy profiles map into separate backend releases and migrate Gateway routes and grants before upgrading." -}}
  {{- end -}}
  {{- range $name, $spec := $legacy -}}
    {{- $id = $name -}}
    {{- $profile = $spec -}}
  {{- end -}}
{{- end -}}
{{- if not (and (kindIs "string" $id) (regexMatch (include "sandbox.profileIDPattern" .) $id)) -}}
  {{- fail "Set controller.profile.id to a stable lowercase DNS label (the former map key when upgrading)." -}}
{{- end -}}
{{- if not (kindIs "map" $profile) -}}
  {{- fail "The execution profile must be an object." -}}
{{- end -}}
{{- $profile = deepCopy $profile -}}
{{- if not (kindIs "invalid" $controller.sandbox) -}}
  {{- $profile = include "sandbox.mergeProfile" (dict "id" $id "sandbox" $controller.sandbox "profile" $profile) | fromJson -}}
{{- end -}}
{{- $image := $controller.image -}}
{{- if hasKey $profile "image" -}}
  {{- /* An existing profile pin must take precedence over chart image defaults. */ -}}
  {{- $image = $profile.image -}}
{{- end -}}
{{- if not (and (kindIs "string" $image) (trim $image)) -}}
  {{- fail "Set controller.image to the workspace image containing your agent tools." -}}
{{- end -}}
{{- $_ := set $profile "image" $image -}}
{{- if and (kindIs "map" .Values.docker) (hasKey .Values.docker "admission") -}}
  {{- $admission := .Values.docker.admission -}}
  {{- if not (kindIs "map" $admission) -}}
    {{- fail "Legacy docker.admission must be an object. Move the guard settings to controller.profile.admission." -}}
  {{- end -}}
  {{- if hasKey $profile "admission" -}}
    {{- fail "Configure admission in one place. Move legacy docker.admission to controller.profile.admission and remove the old block." -}}
  {{- end -}}
  {{- if and $admission.enabled (not (deepEqual $admission.profile $id)) -}}
    {{- fail "Enabled legacy docker.admission.profile must match the sole execution profile ID." -}}
  {{- end -}}
  {{- $_ := set $profile "admission" (omit $admission "profile") -}}
{{- end -}}
{{- if hasKey $profile "admission" -}}
  {{- if not (and (kindIs "map" $profile.admission) (or (not (hasKey $profile.admission "enabled")) (kindIs "bool" $profile.admission.enabled))) -}}
    {{- fail "Profile admission must be an object with a boolean enabled field when supplied." -}}
  {{- end -}}
{{- end -}}
{{- dict $id $profile | toJson -}}
{{- end -}}

{{- /*
Sandbox-wide settings live in controller.sandbox (sandbox at the root of shared installation values),
and each backend's profile adds only what makes it different. Merge rules:
- Maps merge key by key, and the profile's value wins where it may set one.
- Lists and scalars from the profile replace the shared value whole. A null is an error.
- optionalMounts (by mount name) and sidecars (by container name) are unioned, and a name in both is an error.
- A profile may set only the keys below. Mounts, the MCP relay, session persistence and security
  contexts come from the shared block alone, so no profile can weaken them.
The resolved profile is validated as before and written to the controller config in the same shape.
*/ -}}
{{- define "sandbox.sharedKeys" -}}
{{- list "mcpRelay" "repository" "worktree" "sharedHome" "ssh" "optionalMounts" "sidecars" "container" "podSpec" "idleMinutes" "warmPoolCount" "profileChange" | toJson -}}
{{- end -}}
{{- define "sandbox.profileKeys" -}}
{{- dict
  "profile" (list "label" "description" "image" "admission" "docker" "firecrackerImage" "firecrackerResource" "appendPrivilegedSuffix" "container" "podSpec" "warmPoolCount" "warmPoolSizing" "idleMinutes" "profileChange" "optionalMounts" "sidecars" "mcpRelayEnabled")
  "container" (list "resources")
  "podSpec" (list "nodeSelector" "tolerations" "affinity" "topologySpreadConstraints" "priorityClassName" "runtimeClassName" "imagePullSecrets" "securityContext")
  "podSecurityContext" (list "supplementalGroups") | toJson -}}
{{- end -}}

{{- define "sandbox.rejectNull" -}}
{{- $path := index . 0 -}}
{{- $value := index . 1 -}}
{{- if kindIs "invalid" $value -}}
  {{- fail (printf "%s is null. Remove the key instead; a profile can't unset a sandbox-wide setting." $path) -}}
{{- end -}}
{{- if kindIs "map" $value -}}
  {{- range $key, $item := $value -}}
    {{- include "sandbox.rejectNull" (list (printf "%s.%s" $path $key) $item) -}}
  {{- end -}}
{{- end -}}
{{- if kindIs "slice" $value -}}
  {{- range $index, $item := $value -}}
    {{- include "sandbox.rejectNull" (list (printf "%s[%d]" $path $index) $item) -}}
  {{- end -}}
{{- end -}}
{{- end -}}

{{- define "sandbox.deepMerge" -}}
{{- $merged := deepCopy (index . 0) -}}
{{- range $key, $value := index . 1 -}}
  {{- if and (kindIs "map" $value) (kindIs "map" (get $merged $key)) -}}
    {{- $_ := set $merged $key (include "sandbox.deepMerge" (list (get $merged $key) $value) | fromJson) -}}
  {{- else -}}
    {{- $_ := set $merged $key $value -}}
  {{- end -}}
{{- end -}}
{{- $merged | toJson -}}
{{- end -}}

{{- define "sandbox.mergeProfile" -}}
{{- $id := .id -}}
{{- $sandbox := .sandbox -}}
{{- $profile := .profile -}}
{{- $where := "Set it under controller.sandbox (sandbox at the root of shared installation values) so every backend shares it." -}}
{{- if not (kindIs "map" $sandbox) -}}
  {{- fail "controller.sandbox must be an object." -}}
{{- end -}}
{{- include "sandbox.rejectNull" (list "controller.sandbox" $sandbox) -}}
{{- include "sandbox.rejectNull" (list (printf "Profile %s" $id) $profile) -}}
{{- $shared := include "sandbox.sharedKeys" . | fromJsonArray -}}
{{- range $key, $_ := $sandbox -}}
  {{- if not (has $key $shared) -}}
    {{- fail (printf "controller.sandbox.%s is not a sandbox-wide setting. Sandbox-wide settings: %s. Set per-backend settings in controller.profile." $key (join ", " $shared)) -}}
  {{- end -}}
{{- end -}}
{{- $allowed := include "sandbox.profileKeys" . | fromJson -}}
{{- range $key, $value := $profile -}}
  {{- /* Removed and backend-level keys fail later with their own migration message. */ -}}
  {{- if not (or (has $key $allowed.profile) (has $key (list "trustedSharedProjects" "sessionPersistence"))) -}}
    {{- fail (printf "Profile %s sets %s, which is sandbox-wide. %s" $id $key $where) -}}
  {{- end -}}
{{- end -}}
{{- range $key := list "container" "podSpec" -}}
  {{- if hasKey $profile $key -}}
    {{- if not (kindIs "map" (get $profile $key)) -}}
      {{- fail (printf "Profile %s %s must be an object." $id $key) -}}
    {{- end -}}
    {{- range $field, $_ := get $profile $key -}}
      {{- if not (has $field (get $allowed $key)) -}}
        {{- fail (printf "Profile %s sets %s.%s, which is sandbox-wide. A profile may set %s.%s only. %s" $id $key $field $key (join (printf ", %s." $key) (get $allowed $key)) $where) -}}
      {{- end -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- $podSecurity := (default dict $profile.podSpec).securityContext -}}
{{- if not (kindIs "invalid" $podSecurity) -}}
  {{- if not (kindIs "map" $podSecurity) -}}
    {{- fail (printf "Profile %s podSpec.securityContext must be an object." $id) -}}
  {{- end -}}
  {{- range $field, $_ := $podSecurity -}}
    {{- if not (has $field $allowed.podSecurityContext) -}}
      {{- fail (printf "Profile %s sets podSpec.securityContext.%s, which is sandbox-wide. A profile may set podSpec.securityContext.supplementalGroups only. %s" $id $field $where) -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- $merged := include "sandbox.deepMerge" (list (omit $sandbox "mcpRelay" "optionalMounts" "sidecars") (omit $profile "optionalMounts" "sidecars")) | fromJson -}}
{{- if or (hasKey $sandbox "optionalMounts") (hasKey $profile "optionalMounts") -}}
  {{- $mounts := default dict $sandbox.optionalMounts -}}
  {{- $extra := default dict $profile.optionalMounts -}}
  {{- if not (and (kindIs "map" $mounts) (kindIs "map" $extra)) -}}
    {{- fail "optionalMounts must be a map of mount names." -}}
  {{- end -}}
  {{- range $name, $mount := $extra -}}
    {{- if hasKey $mounts $name -}}
      {{- fail (printf "Profile %s defines optional mount %s, which controller.sandbox already defines. A profile may add mounts but not replace shared ones." $id $name) -}}
    {{- end -}}
  {{- end -}}
  {{- $_ := set $merged "optionalMounts" (merge (deepCopy $extra) (deepCopy $mounts)) -}}
{{- end -}}
{{- if or (hasKey $sandbox "sidecars") (hasKey $profile "sidecars") -}}
  {{- $sidecars := default list $sandbox.sidecars -}}
  {{- $extra := default list $profile.sidecars -}}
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
        {{- fail (printf "Profile %s defines sidecar %s, which controller.sandbox already defines. A profile may add sidecars but not replace shared ones." $id $container.name) -}}
      {{- end -}}
    {{- end -}}
    {{- /* A profile sidecar gets no volumes and runs as non-root, so it can't reach workspace files. */ -}}
    {{- range $field := list "volumeMounts" "volumeDevices" "securityContext" -}}
      {{- if hasKey $container $field -}}
        {{- fail (printf "Profile %s sidecar %s sets %s. Profile sidecars run as non-root with no volumes; define sidecars that need mounts or a security context under controller.sandbox." $id $container.name $field) -}}
      {{- end -}}
    {{- end -}}
    {{- $own = append $own (merge (dict "securityContext" (dict "runAsNonRoot" true)) $container) -}}
  {{- end -}}
  {{- $_ := set $merged "sidecars" (concat $sidecars $own) -}}
{{- end -}}
{{- $merged | toJson -}}
{{- end -}}

{{- /* The MCP relay settings: controller.sandbox.mcpRelay, or the legacy controller.mcpRelay. */ -}}
{{- define "sandbox.mcpRelaySettings" -}}
{{- $controller := default dict .Values.controller -}}
{{- $sandbox := default dict $controller.sandbox -}}
{{- $relay := $sandbox.mcpRelay -}}
{{- if not (kindIs "invalid" $controller.mcpRelay) -}}
  {{- if and (not (kindIs "invalid" $relay)) (not (deepEqual $relay $controller.mcpRelay)) -}}
    {{- fail "controller.mcpRelay differs from controller.sandbox.mcpRelay. Keep only controller.sandbox.mcpRelay." -}}
  {{- end -}}
  {{- $relay = $controller.mcpRelay -}}
{{- end -}}
{{- default dict $relay | toJson -}}
{{- end -}}

{{- /*
sandbox.ssh: { enabled: true, path: .ssh, hosts: [github.com] } by default. Active only with a shared home,
whose claim holds the daemon's home; otherwise NOTES and the installation helper warn.
*/ -}}
{{- define "sandbox.ssh" -}}
{{- $values := .values -}}
{{- if kindIs "invalid" $values -}}{{- $values = dict -}}{{- end -}}
{{- if not (kindIs "map" $values) -}}
  {{- fail "sandbox.ssh must be an object with enabled, path and hosts." -}}
{{- end -}}
{{- range $key, $_ := $values -}}
  {{- if not (has $key (list "enabled" "path" "hosts")) -}}
    {{- fail (printf "sandbox.ssh.%s is not a setting. Use enabled, path and hosts." $key) -}}
  {{- end -}}
{{- end -}}
{{- $enabled := true -}}
{{- if hasKey $values "enabled" -}}
  {{- if not (kindIs "bool" $values.enabled) -}}{{- fail "sandbox.ssh.enabled must be true or false." -}}{{- end -}}
  {{- $enabled = $values.enabled -}}
{{- end -}}
{{- $path := ".ssh" -}}
{{- if hasKey $values "path" -}}{{- $path = $values.path -}}{{- end -}}
{{- if not (and (kindIs "string" $path) (regexMatch `^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$` $path) (not (regexMatch `(^|/)\.\.?(/|$)` $path))) -}}
  {{- fail "sandbox.ssh.path must be a relative path on the shared home, such as .ssh." -}}
{{- end -}}
{{- $hosts := list "github.com" -}}
{{- if hasKey $values "hosts" -}}{{- $hosts = $values.hosts -}}{{- end -}}
{{- if not (and (kindIs "slice" $hosts) (ge (len $hosts) 1) (le (len $hosts) 16)) -}}
  {{- fail "sandbox.ssh.hosts must list 1 to 16 hosts or host/owner prefixes." -}}
{{- end -}}
{{- range $hosts -}}
  {{- if not (and (kindIs "string" .) (le (len .) 300) (le (len (first (splitList "/" .))) 253) (regexMatch `^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*(/[A-Za-z0-9_][A-Za-z0-9._-]{0,99})*$` .)) -}}
    {{- fail (printf "sandbox.ssh.hosts: %v is not a host or host/owner prefix." .) -}}
  {{- end -}}
{{- end -}}
{{- dict "enabled" $enabled "path" $path "hosts" $hosts "active" (and $enabled (not (kindIs "invalid" .sharedHome)) (not (empty .sharedHome))) | toJson -}}
{{- end -}}

{{- define "sandbox.gitConfigMap" -}}
{{- printf "%s-sandbox-git" (include "sandbox.controllerName" . | trunc 49 | trimSuffix "-") -}}
{{- end -}}

{{- /* The generated system Git config; Git uses it inside SSH-enabled sandboxes. */ -}}
{{- define "sandbox.gitConfig" -}}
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

{{- define "sandbox.workspaceProfiles" -}}
{{- $profiles := include "sandbox.rawWorkspaceProfiles" . | fromJson -}}
{{- /* Every sandbox pod carries the MCP relay, so agents always reach Paseo's MCP tools. */ -}}
{{- $relay := include "sandbox.mcpRelaySettings" . | fromJson -}}
{{- if not (and (kindIs "string" $relay.upstreamURL) (regexMatch `^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?/mcp/agents$` $relay.upstreamURL) (kindIs "string" $relay.caSecretName) (regexMatch "^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$" $relay.caSecretName)) -}}
  {{- fail "Every sandbox needs the MCP relay to reach Paseo's tools. Set controller.sandbox.mcpRelay.upstreamURL to the daemon's private HTTPS /mcp/agents endpoint and controller.sandbox.mcpRelay.caSecretName to its CA Secret (sandbox.mcpRelay at the root of shared installation values). See docs/setup-advanced.md#paseo-mcp-tools-in-sandboxes." -}}
{{- end -}}
{{- $resolved := dict -}}
{{- range $name, $profile := $profiles -}}
  {{- $profile = deepCopy $profile -}}
  {{- if hasKey $profile "mcpRelay" -}}
    {{- fail "Configure the MCP relay once, in controller.sandbox.mcpRelay." -}}
  {{- end -}}
  {{- /* mcpRelayEnabled is accepted for one release, as true only; the relay can't be turned off. */ -}}
  {{- if and (hasKey $profile "mcpRelayEnabled") (not (and (kindIs "bool" $profile.mcpRelayEnabled) $profile.mcpRelayEnabled)) -}}
    {{- fail (printf "Profile %s sets mcpRelayEnabled: %v, but every sandbox now has the MCP relay. Remove mcpRelayEnabled." $name $profile.mcpRelayEnabled) -}}
  {{- end -}}
  {{- $_ := set $profile "mcpRelay" (dict "upstreamURL" $relay.upstreamURL "caSecretName" $relay.caSecretName "image" (include "sandbox.image" $)) -}}
  {{- $_ := unset $profile "mcpRelayEnabled" -}}
  {{- if hasKey $profile "description" -}}
    {{- $description := $profile.description -}}
    {{- if not (and (kindIs "string" $description) (trim $description) (regexMatch "^.{1,200}$" $description) (not (regexMatch `[\x00-\x1f\x7f-\x{9f}]` $description))) -}}
      {{- fail (printf "Profile %s description must be one line of 1 to 200 characters." $name) -}}
    {{- end -}}
  {{- end -}}
  {{- if hasKey $profile "trustedSharedProjects" -}}
    {{- fail (printf "Profile %s: trustedSharedProjects was removed. Each warm pod now mounts exactly one prepared checkout, so delete trustedSharedProjects and keep warmPoolCount (see docs/setup-advanced.md#warm-pods)." $name) -}}
  {{- end -}}
  {{- if hasKey $profile "warmPoolCount" -}}
    {{- $count := toJson $profile.warmPoolCount -}}
    {{- if or (not (regexMatch "^(0|[1-9][0-9]{0,3})$" $count)) (gt (int64 $count) 64) -}}
      {{- fail (printf "Profile %s warmPoolCount must be an integer between 0 and 64." $name) -}}
    {{- end -}}
    {{- if eq $count "0" -}}
      {{- $_ := unset $profile "warmPoolCount" -}}
    {{- end -}}
  {{- end -}}
  {{- if hasKey $profile "warmPoolSizing" -}}
    {{- $sizing := $profile.warmPoolSizing -}}
    {{- if or (ne $name "standard") (not (kindIs "map" $sizing)) -}}
      {{- fail "warmPoolSizing is available on the standard profile and requires min and max." -}}
    {{- end -}}
    {{- $min := toJson $sizing.min -}}
    {{- $max := toJson $sizing.max -}}
    {{- if or (ne (len $sizing) 2) (not (regexMatch "^[1-9][0-9]?$" $min)) (not (regexMatch "^[1-9][0-9]?$" $max)) (gt (int $min) (int $max)) (gt (int $max) 64) -}}
      {{- fail "warmPoolSizing requires integer bounds 1 <= min <= max <= 64." -}}
    {{- end -}}
  {{- end -}}
  {{- with $profile.sharedHome -}}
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
  {{- if and $profile.sharedHome (hasKey $profile.sharedHome "providers") -}}
    {{- $providers := $profile.sharedHome.providers -}}
    {{- if not (kindIs "map" $providers) -}}
      {{- fail "sharedHome.providers must be a map of codex and claude booleans." -}}
    {{- end -}}
    {{- $mounts := default (list) $profile.sharedHome.mounts -}}
    {{- $files := dict "codex" (list ".codex/auth.json" ".codex/config.toml" ".codex/.credentials.json") "claude" (list ".claude/.credentials.json" ".claude/settings.json") -}}
    {{- range $provider, $enabled := $providers -}}
      {{- if not (and (hasKey $files $provider) (kindIs "bool" $enabled)) -}}
        {{- fail "sharedHome.providers accepts only codex and claude booleans." -}}
      {{- end -}}
      {{- if $enabled -}}
        {{- range index $files $provider -}}
          {{- /* Sandboxes mount the plugin's credential mirror, never the daemon's own files. */ -}}
          {{- $mounts = append $mounts (dict "subPath" (printf ".paseo-sandbox/credentials/%s" .) "mountPath" (printf "/home/paseo/%s" .) "access" "ro") -}}
        {{- end -}}
      {{- end -}}
    {{- end -}}
    {{- $_ := set $profile.sharedHome "mounts" $mounts -}}
    {{- $_ := unset $profile.sharedHome "providers" -}}
  {{- end -}}
  {{- /* SSH keys from the shared home (internal/podspec), on by default. */ -}}
  {{- $ssh := include "sandbox.ssh" (dict "values" $profile.ssh "sharedHome" $profile.sharedHome) | fromJson -}}
  {{- $_ := unset $profile "ssh" -}}
  {{- if $ssh.active -}}
    {{- /* The SSH directory must not be reachable through another shared-home mount (internal/podspec). */ -}}
    {{- $taken := list ".paseo" ".paseo-sandbox" ".claude" ".codex" -}}
    {{- range (default list $profile.sharedHome.mounts) -}}{{- $taken = append $taken .subPath -}}{{- end -}}
    {{- range $taken := $taken -}}
      {{- if or (eq $taken $ssh.path) (hasPrefix (printf "%s/" $taken) $ssh.path) (hasPrefix (printf "%s/" $ssh.path) $taken) -}}
        {{- fail (printf "sandbox.ssh.path %s overlaps %s on the shared home. Point it at a directory no other mount exposes." $ssh.path $taken) -}}
      {{- end -}}
    {{- end -}}
    {{- $_ := set $profile "ssh" (dict "path" $ssh.path "hosts" $ssh.hosts "gitConfigMap" (include "sandbox.gitConfigMap" $)) -}}
  {{- end -}}
  {{- if hasKey $profile "sessionPersistence" -}}
    {{- fail "Move profile.sessionPersistence storage settings to controller.sessionStorage; Claude and Codex session persistence is required." -}}
  {{- end -}}
  {{- $storage := default dict (default dict $.Values.controller).sessionStorage -}}
  {{- if not (and (kindIs "map" $storage) (kindIs "string" $storage.claimName) (regexMatch (include "sandbox.profileIDPattern" $) $storage.claimName)) -}}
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
  {{- $podSecurity := default dict (default dict $profile.podSpec).securityContext -}}
  {{- $mainSecurity := default dict (default dict $profile.container).securityContext -}}
  {{- $security := mergeOverwrite (deepCopy $podSecurity) $mainSecurity -}}
  {{- if or (not (regexMatch "^[1-9][0-9]*$" (toString $security.runAsUser))) (eq (int $security.runAsUser) 10001) (ne (int $security.runAsGroup) (int $gid)) (hasKey $podSecurity "fsGroup") -}}
    {{- fail "Configure a non-root sandbox runAsUser other than 10001 and runAsGroup matching controller.sessionStorage.gid, with no pod fsGroup." -}}
  {{- end -}}
  {{- $_ := set $profile "sessionPersistence" (dict "claimName" $storage.claimName "gid" (int $gid) "harnesses" $harnesses) -}}
  {{- $_ := set $resolved $name $profile -}}
{{- end -}}
{{- $resolved | toJson -}}
{{- end -}}

{{- define "sandbox.pathPattern" -}}
{{- $segment := "[A-Za-z0-9_-][A-Za-z0-9._-]*" -}}
{{- if .pathDepth -}}
{{- printf "(%s/){%d}%s" $segment (sub (int .pathDepth) 1) $segment -}}
{{- else -}}
{{- printf "(%s/)*%s" $segment $segment -}}
{{- end -}}
{{- end -}}

{{- define "sandbox.backendTLSNames" -}}
{{- $controller := default dict .Values.controller -}}
{{- $name := include "sandbox.controllerName" . -}}
{{- $managed := printf "%s-mtls" $name | trunc 63 | trimSuffix "-" -}}
{{- $serving := coalesce $controller.tlsSecretName .Values.tlsSecretName -}}
{{- $tls := default $managed $serving -}}
{{- if $controller.retainLegacyServingTLS -}}
{{- $tls = printf "%s-tls" $name -}}
{{- end -}}
{{- dict "managed" $managed "serving" $tls "ca" (default $managed $controller.gatewayClientCASecretName) | toJson -}}
{{- end -}}

{{- define "sandbox.gatewayConfig" -}}
{{- $gateway := .Values.gateway -}}
{{- $pattern := include "sandbox.profileIDPattern" . -}}
{{- $backends := dict -}}
{{- $routes := dict -}}
{{- $legacy := $gateway.profiles -}}
{{- if not (or (kindIs "invalid" $legacy) (kindIs "map" $legacy)) -}}
  {{- fail "Legacy gateway.profiles must be a map." -}}
{{- end -}}
{{- range $id, $backend := required "Configure gateway.backends." $gateway.backends -}}
  {{- if not (and (regexMatch $pattern $id) (kindIs "map" $backend)) -}}
    {{- fail "Each Gateway backend requires a lowercase DNS label ID and a configuration object." -}}
  {{- end -}}
  {{- if $legacy -}}
    {{- if or (hasKey $backend "alias") (hasKey $backend "profile") (hasKey $backend "privileged") -}}
      {{- fail "Use routing fields under gateway.backends or the legacy gateway.profiles map. Remove the legacy map after migrating all routes." -}}
    {{- end -}}
  {{- else -}}
    {{- $alias := $id -}}
    {{- if hasKey $backend "alias" -}}
      {{- $alias = $backend.alias -}}
    {{- end -}}
    {{- $profile := $alias -}}
    {{- if hasKey $backend "profile" -}}
      {{- $profile = $backend.profile -}}
    {{- end -}}
    {{- $privileged := false -}}
    {{- if hasKey $backend "privileged" -}}
      {{- $privileged = $backend.privileged -}}
    {{- end -}}
    {{- if not (and (kindIs "string" $alias) (regexMatch $pattern $alias)) -}}
      {{- fail (printf "Gateway backend %s requires a valid profile alias." $id) -}}
    {{- end -}}
    {{- if hasKey $routes $alias -}}
      {{- fail (printf "Gateway profile alias %s is configured on multiple backends." $alias) -}}
    {{- end -}}
    {{- $_ := set $routes $alias (dict "backend" $id "profile" $profile "privileged" $privileged) -}}
  {{- end -}}
  {{- $_ := set $backends $id (omit $backend "alias" "profile" "privileged") -}}
{{- end -}}
{{- if $legacy -}}
  {{- $routes = $legacy -}}
{{- end -}}
{{- $backendProfiles := dict -}}
{{- range $alias, $route := $routes -}}
  {{- if not (and (regexMatch $pattern $alias) (kindIs "map" $route) (kindIs "string" $route.backend) (hasKey $backends $route.backend) (kindIs "string" $route.profile) (regexMatch $pattern $route.profile) (kindIs "bool" $route.privileged)) -}}
    {{- fail (printf "Gateway route %s requires a valid backend, controller profile ID and boolean privilege setting." $alias) -}}
  {{- end -}}
  {{- if and (hasKey $backendProfiles $route.backend) (ne (get $backendProfiles $route.backend) $route.profile) -}}
    {{- fail (printf "Gateway backend %s routes to multiple controller profiles. Split them into separate backend releases and migrate routes and grants before upgrading." $route.backend) -}}
  {{- end -}}
  {{- $_ := set $backendProfiles $route.backend $route.profile -}}
{{- end -}}
{{- $standard := get $routes "standard" -}}
{{- if or (not $standard) $standard.privileged -}}
  {{- fail "Configure an unprivileged standard Gateway profile." -}}
{{- end -}}
{{- with get $routes "docker" -}}
  {{- if or (not .privileged) (eq .backend $standard.backend) -}}
    {{- fail "The Docker Gateway profile requires a separate privileged backend." -}}
  {{- end -}}
{{- end -}}
{{- $principals := required "Configure gateway.principals." $gateway.principals -}}
{{- range $name, $principal := $principals -}}
  {{- if not (and (kindIs "slice" $principal.profiles) $principal.profiles (kindIs "map" $principal.backendPrincipals)) -}}
    {{- fail (printf "Gateway principal %s requires explicit profiles and backendPrincipals grants." $name) -}}
  {{- end -}}
  {{- range $alias := $principal.profiles -}}
    {{- if not (and (kindIs "string" $alias) (hasKey $routes $alias)) -}}
      {{- fail (printf "Gateway principal %s grants unknown profile alias %v. Preserve the alias when migrating routes." $name $alias) -}}
    {{- end -}}
    {{- if not (regexMatch $pattern (toString (get $principal.backendPrincipals (get $routes $alias).backend))) -}}
      {{- fail (printf "Gateway principal %s requires an explicit backend principal for profile %s." $name $alias) -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- dict "backends" $backends "profiles" $routes "principals" $principals "clientIdentity" $gateway.clientIdentity | toJson -}}
{{- end -}}

{{- define "sandbox.installationRole" -}}
{{- default "gateway" (default dict .Values.installation).role -}}
{{- end -}}

{{- /*
The session bootstrap Job prepares the claim's data/ directory and moves a drained
v0.7.0/v0.8.0 root layout into it. It runs as the controller UID with no capabilities,
never deletes anything, and its exact command is pinned by the session-claim policy.
*/}}
{{- define "sandbox.sessionBootstrap" -}}
{{- $profiles := include "sandbox.workspaceProfiles" . | fromJson -}}
{{- $gid := int (first (values $profiles)).sessionPersistence.gid -}}
{{- dict "name" (printf "%s-session-bootstrap" (include "sandbox.controllerName" .) | trunc 63 | trimSuffix "-") "command" (list "/paseo-session-bootstrap" (toString $gid)) | toJson -}}
{{- end -}}

{{- /* The controller image's repository, without its tag or digest. Policies pin the
repository rather than one release, so an upgrade's new pods pass the old policy too. */}}
{{- define "sandbox.imageRepository" -}}
{{- regexReplaceAll "(@sha256:[a-f0-9]+|:[^:/@]+)$" (include "sandbox.image" .) "" -}}
{{- end -}}

{{- /* CEL for the session bootstrap Job's pod, shared by every policy that admits it.
Expects a dict with the chart root as "root" and the Job controller username as "user". */}}
{{- define "sandbox.sessionBootstrapPodCEL" -}}
{{- $profiles := include "sandbox.workspaceProfiles" .root | fromJson -}}
{{- $sessions := (first (values $profiles)).sessionPersistence -}}
{{- $bootstrap := include "sandbox.sessionBootstrap" .root | fromJson -}}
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
  c.image.matches({{ printf "^%s[:@][^/]+$" (regexQuoteMeta (include "sandbox.imageRepository" .root)) | toJson }}) &&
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

{{- define "sandbox.podHasLease" -}}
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

{{- define "sandbox.rollingUpdate" -}}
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
  {{- if and $rolling $existing (ne (include "sandbox.podHasLease" (dict "spec" $existing.spec.template.spec "env" .leadershipEnv)) "true") -}}
    {{- fail (printf "%s is configured without Lease leadership. Drain it and use %s.rollingUpdate.bootstrap=true for the maintenance upgrade." .deployment .component) -}}
  {{- end -}}
  {{- $pods := lookup "v1" "Pod" $namespace "" -}}
  {{- range $pods.items -}}
    {{- $labels := default dict .metadata.labels -}}
    {{- $componentPod := eq (get $labels "app.kubernetes.io/name") $.deployment -}}
    {{- $sandboxPod := and (eq $.component "controller") (eq (get $labels "app.kubernetes.io/managed-by") "paseo-sandbox-controller") (eq (get $labels "app.kubernetes.io/instance") $.deployment) -}}
    {{- if or $componentPod $sandboxPod -}}
      {{- if and $componentPod (ne (include "sandbox.podHasLease" (dict "spec" .spec "env" $.leadershipEnv)) "true") -}}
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

{{- define "sandbox.rolloutAccessMode" -}}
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

{{- define "sandbox.rolloutDrainGrace" -}}
{{- $value := .default -}}
{{- if and (hasKey .values "drainGraceMs") (ne .values.drainGraceMs nil) -}}
  {{- $value = .values.drainGraceMs -}}
{{- end -}}
{{- if or (not (regexMatch "^[0-9]+$" (toString $value))) (gt (int $value) 3540000) -}}
  {{- fail "drainGraceMs must be an integer between 0 and 3540000." -}}
{{- end -}}
{{- $value -}}
{{- end -}}

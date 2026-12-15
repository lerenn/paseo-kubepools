#!/usr/bin/env bash
# Sandbox-wide settings in the root sandbox block, with per-profile overrides:
# - the shared and legacy layouts of one installation render identical manifests, so upgrading
#   changes no pod and no profile revision;
# - the merge rules and the guards on overrides hold;
# - drift between backends in the legacy layout is reported.
set -euo pipefail
chart=charts/paseo-sandboxes
fixtures=.github/fixtures/sandbox-defaults
work=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/sandbox-defaults.XXXXXX")
trap 'rm -rf -- "$work"' EXIT

for role in gateway standard docker; do
  scripts/helm-installation "$fixtures/legacy.yaml" "$role" template "$role" "$chart" > "$work/legacy-$role.yaml" 2> /dev/null
  scripts/helm-installation "$fixtures/shared.yaml" "$role" template "$role" "$chart" > "$work/shared-$role.yaml"
  diff -u "$work/legacy-$role.yaml" "$work/shared-$role.yaml"
done
config() { yq -r 'select(.kind == "ConfigMap" and .data."config.json" != null) | .data."config.json"' "$1" | jq -c ".profiles.$2"; }
config "$work/shared-docker.yaml" docker | jq -e '
  .label == "Pod (+ Docker)" and .description == "A workspace pod with its own Docker daemon" and .idleMinutes == 120 and
  .podSpec == {"imagePullSecrets": [{"name": "registry-pull"}], "securityContext": {"supplementalGroups": [1000]}} and
  .container.securityContext.runAsUser == 1000 and .container.resources.limits.memory == "4Gi" and
  .worktree.claimName == "paseo-worktrees" and .mcpRelay.caSecretName == "paseo-mcp-ca" and
  (.sharedHome.mounts | length) == 6' > /dev/null

for role in standard docker; do
  scripts/helm-installation "$fixtures/shared.yaml" "$role" > "$work/$role-values.yaml"
done
render() { helm template standard "$chart" -n standard -f "$work/standard-values.yaml" "$@"; }
resolved() { render "$@" | yq -r 'select(.kind == "ConfigMap" and .data."config.json" != null) | .data."config.json"' | jq -c '.profiles.standard'; }
fails_with() {
  local message=$1 output
  shift
  if output=$(render "$@" 2>&1); then
    echo "Rendered, but expected: $message" >&2
    exit 1
  fi
  grep -qF -- "$message" <<< "$output" || { echo "Expected '$message', got: $output" >&2; exit 1; }
}

# Overrides: scalars and lists replace, maps merge, and zero values still win.
resolved --set controller.profile.warmPoolCount=0 --set controller.sandbox.warmPoolCount=3 | jq -e 'has("warmPoolCount") | not' > /dev/null
resolved --set controller.sandbox.warmPoolCount=3 | jq -e '.warmPoolCount == 3' > /dev/null
resolved --set controller.profile.idleMinutes=0 | jq -e '.idleMinutes == 0' > /dev/null
resolved --set controller.profile.podSpec.nodeSelector.pool=fast |
  jq -e '.podSpec == {"imagePullSecrets": [{"name": "registry-pull"}], "nodeSelector": {"pool": "fast"}}' > /dev/null
resolved --set 'controller.profile.podSpec.imagePullSecrets[0].name=other' |
  jq -e '.podSpec.imagePullSecrets == [{"name": "other"}]' > /dev/null
resolved --set controller.profile.container.resources.limits.cpu=3 |
  jq -e '.container.resources.limits == {"cpu": 3, "memory": "2Gi"} and .container.securityContext.runAsUser == 1000' > /dev/null
# Optional mounts and sidecars are additive.
mounts=(--set controller.sandbox.optionalMounts.shared.claimName=data --set controller.sandbox.optionalMounts.shared.mountPath=/home/paseo/mounts/shared
  --set controller.profile.optionalMounts.extra.claimName=data --set controller.profile.optionalMounts.extra.mountPath=/home/paseo/mounts/extra)
resolved "${mounts[@]}" | jq -e '.optionalMounts | keys == ["extra", "shared"]' > /dev/null
fails_with "may add mounts but not replace shared ones" "${mounts[@]}" --set controller.profile.optionalMounts.shared.claimName=other
sidecars=(--set 'controller.sandbox.sidecars[0].name=a' --set 'controller.sandbox.sidecars[0].image=busybox')
resolved "${sidecars[@]}" --set 'controller.profile.sidecars[0].name=b' --set 'controller.profile.sidecars[0].image=busybox' |
  jq -e '[.sidecars[].name] == ["a", "b"]' > /dev/null
fails_with "may add sidecars but not replace shared ones" "${sidecars[@]}" --set 'controller.profile.sidecars[0].name=a'
# A profile's sidecars run as non-root with no volumes, so they can't reach workspace files.
resolved --set 'controller.profile.sidecars[0].name=b' --set 'controller.profile.sidecars[0].image=busybox' |
  jq -e '.sidecars == [{"name": "b", "image": "busybox", "securityContext": {"runAsNonRoot": true}}]' > /dev/null
for field in "volumeMounts[0].name=worktree" "volumeDevices[0].name=worktree" "securityContext.runAsUser=0"; do
  fails_with "Profile sidecars run as non-root with no volumes" --set 'controller.profile.sidecars[0].name=b' \
    --set "controller.profile.sidecars[0].$field"
done
fails_with "Each sidecar must be a container object with a name" --set-json 'controller.profile.sidecars=["busybox"]'
fails_with "Profile standard.podSpec.tolerations[0] is null" -f <(printf 'controller:\n  profile:\n    podSpec:\n      tolerations: [null]\n')
resolved --set controller.profile.podSpec.runtimeClassName=gvisor | jq -e '.podSpec.runtimeClassName == "gvisor"' > /dev/null
fails_with "description must be one line of 1 to 200 characters" -f <(printf 'controller:\n  profile:\n    description: "two\\nlines"\n')
fails_with "description must be one line of 1 to 200 characters" --set "controller.profile.description=$(printf 'x%.0s' {1..201})"

# Guards: a profile can't set or weaken sandbox-wide settings.
fails_with "Profile standard sets repository, which is sandbox-wide" --set controller.profile.repository.claimName=other
fails_with "Profile standard sets sharedHome, which is sandbox-wide" --set controller.profile.sharedHome.claimName=other
fails_with "Move profile.sessionPersistence storage settings to controller.sessionStorage" --set controller.profile.sessionPersistence.claimName=x
fails_with "Profile standard sets container.securityContext, which is sandbox-wide" --set controller.profile.container.securityContext.runAsUser=0
fails_with "Profile standard sets podSpec.volumes, which is sandbox-wide" --set 'controller.profile.podSpec.volumes[0].name=x'
fails_with "Profile standard sets podSpec.hostNetwork, which is sandbox-wide" --set controller.profile.podSpec.hostNetwork=true
fails_with "Profile standard sets podSpec.securityContext.runAsUser, which is sandbox-wide" --set controller.profile.podSpec.securityContext.runAsUser=0
fails_with "controller.sandbox.image is not a sandbox-wide setting" --set controller.sandbox.image=other
fails_with "Profile standard.label is null" -f <(printf 'controller:\n  profile:\n    label: null\n')
# The merged profile is still validated as a whole.
fails_with "Configure a non-root sandbox runAsUser" --set controller.sandbox.container.securityContext.runAsUser=10001

# Installation values: sandbox is root-only, and the relay compares by content, not key order.
yq '.controllers.standard.sandbox = {"idleMinutes": 5}' "$fixtures/shared.yaml" > "$work/backend-sandbox.yaml"
if scripts/helm-installation "$work/backend-sandbox.yaml" standard > /dev/null 2> "$work/err"; then exit 1; fi
grep -q 'controllers.standard.sandbox is not supported' "$work/err"
yq '.mcpRelay = {"caSecretName": "paseo-mcp-ca", "upstreamURL": "https://paseo-mcp.example.internal/mcp/agents"}' \
  "$fixtures/shared.yaml" > "$work/reordered.yaml"
scripts/helm-installation "$work/reordered.yaml" standard 2> /dev/null | yq -e '.controller.sandbox.mcpRelay.caSecretName == "paseo-mcp-ca" and (.controller | has("mcpRelay") | not)' > /dev/null
yq '.mcpRelay.caSecretName = "other"' "$fixtures/shared.yaml" > "$work/conflict.yaml"
if scripts/helm-installation "$work/conflict.yaml" standard > /dev/null 2> "$work/err"; then exit 1; fi
grep -q 'differs from the other MCP relay setting' "$work/err"

# Legacy layout: drift between backends is reported on stderr and in NOTES.
yq '.controllers.docker.profile.repository.claimName = "other-repositories"' "$fixtures/legacy.yaml" > "$work/drift.yaml"
scripts/helm-installation "$work/drift.yaml" docker > "$work/drift-values.yaml" 2> "$work/err"
grep -q 'Backends differ in the sandbox-wide setting profile.repository' "$work/err"
if grep -q 'profile.worktree' "$work/err"; then exit 1; fi
helm install --dry-run=client docker "$chart" -n docker -f "$work/drift-values.yaml" > "$work/notes"
grep -q 'WARNING: Backends differ in the sandbox-wide setting profile.repository' "$work/notes"
grep -q 'profile docker uses the legacy layout' "$work/notes"
# Any shared container setting counts, not only the security context; resources may differ.
yq '.controllers.docker.profile.container.env = [{"name": "A", "value": "1"}]' "$fixtures/legacy.yaml" > "$work/env-drift.yaml"
scripts/helm-installation "$work/env-drift.yaml" docker 2> "$work/err" > /dev/null
grep -q 'Backends differ in the sandbox-wide setting profile.container' "$work/err"
yq '.controllers.docker.profile.mcpRelayEnabled = true' "$fixtures/legacy.yaml" > "$work/flag.yaml"
scripts/helm-installation "$work/flag.yaml" docker 2> "$work/err" > /dev/null
if grep -q 'Backends differ' "$work/err"; then exit 1; fi
scripts/helm-installation "$fixtures/legacy.yaml" docker 2> "$work/err" > /dev/null
if grep -q 'Backends differ' "$work/err"; then exit 1; fi
helm install --dry-run=client docker "$chart" -n docker -f "$work/docker-values.yaml" > "$work/notes"
if grep -q 'WARNING' "$work/notes"; then exit 1; fi
echo "Sandbox defaults: identical renders for both layouts, merge rules, override guards and drift warnings passed."

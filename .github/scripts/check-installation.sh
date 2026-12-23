#!/usr/bin/env bash
set -euo pipefail

chart=charts/paseo-kubepools
values=config/installation-values.example.yaml
helper=scripts/helm-installation
dir=$(mktemp -d)
trap 'rm -rf -- "$dir"' EXIT

config() {
  yq -r 'select(.kind == "ConfigMap").data."config.json"' "$1" | jq -cS .
}

reject() {
  local expected=$1
  shift
  if "$@" > "$dir/error" 2>&1; then
    echo "Unexpectedly accepted input. Expected: $expected" >&2
    exit 1
  fi
  grep -F "$expected" "$dir/error"
}

for id in gateway standard docker; do
  "$helper" "$values" "$id" template "$id" "$chart" > "$dir/$id.yaml"
done
# The controller switch must leave workspace and Gateway settings unchanged.
yq '.controllers.standard.disableIdleEviction = true' "$values" > "$dir/retain.yaml"
"$helper" "$dir/retain.yaml" standard template standard "$chart" > "$dir/retained.yaml"
config "$dir/standard.yaml" | jq -e 'has("disableIdleEviction") | not' > /dev/null
diff -u <(config "$dir/standard.yaml" | jq -cS '.disableIdleEviction = true') <(config "$dir/retained.yaml")
"$helper" "$dir/retain.yaml" gateway template gateway "$chart" > "$dir/retain-gateway.yaml"
diff -u <(config "$dir/gateway.yaml") <(config "$dir/retain-gateway.yaml")
reject 'controller.disableIdleEviction must be true or false' "$helper" "$values" standard template standard "$chart" \
  --set-string controller.disableIdleEviction=false
# Default installs use a single Lease-backed Deployment that rolls without an enable switch.
for id in gateway standard docker; do
  yq -o=json 'select(.kind == "Deployment")' "$dir/$id.yaml" | jq -e '
    .spec.replicas == 1 and .spec.strategy.type == "RollingUpdate" and
    .spec.strategy.rollingUpdate == {maxSurge: 1, maxUnavailable: 0} and
    any(.spec.template.spec.containers[0].env[];
      (.name == "GATEWAY_LEADERSHIP_ENABLED" or .name == "CONTROLLER_LEADERSHIP_ENABLED") and .value == "true")'
done
yq -o=json 'select(.kind == "PersistentVolumeClaim")' "$dir/gateway.yaml" | jq -e '
  .metadata.name == "gateway-kubepools-gateway-state" and
  .metadata.namespace == "paseo-kubepools" and
  .metadata.annotations["helm.sh/resource-policy"] == "keep" and
  .metadata.annotations["argocd.argoproj.io/sync-options"] == "Prune=confirm,Delete=confirm" and
  .spec.accessModes == ["ReadWriteMany"] and
  .spec.storageClassName == "REPLACE_WITH_RWX_STORAGE_CLASS" and
  .spec.resources.requests.storage == "1Gi"'
"$helper" "$values" gateway template gateway "$chart" --set gateway.replicas=0 \
  --set 'gateway.stateStorage.claimName=routes-rwx,gateway.stateStorage.storageClassName=shared-nfs,gateway.stateStorage.size=5Gi' \
  > "$dir/staged-gateway.yaml"
yq -o=json 'select(.kind == "Deployment")' "$dir/staged-gateway.yaml" | jq -e '
  .spec.replicas == 0 and .spec.strategy.type == "RollingUpdate" and
  any(.spec.template.spec.volumes[]; .name == "state" and .persistentVolumeClaim.claimName == "routes-rwx") and
  any(.spec.template.spec.containers[0].volumeMounts[]; .name == "state" and .mountPath == "/state")'
yq -o=json 'select(.kind == "PersistentVolumeClaim")' "$dir/staged-gateway.yaml" | jq -e '
  .metadata.name == "routes-rwx" and .spec.storageClassName == "shared-nfs" and .spec.resources.requests.storage == "5Gi"'
"$helper" "$values" gateway template gateway "$chart" --set 'gateway.stateClaimName=existing,gateway.stateAccessMode=ReadWriteOnce' \
  > "$dir/external-gateway.yaml"
if grep -q '^kind: PersistentVolumeClaim$' "$dir/external-gateway.yaml"; then exit 1; fi
yq -o=json 'select(.kind == "Deployment")' "$dir/external-gateway.yaml" | jq -e '
  .spec.template.spec.affinity.podAffinity.requiredDuringSchedulingIgnoredDuringExecution[0].topologyKey == "kubernetes.io/hostname" and
  any(.spec.template.spec.volumes[]; .name == "state" and .persistentVolumeClaim.claimName == "existing")'
reject 'Set gateway.stateStorage.storageClassName' "$helper" "$values" gateway template gateway "$chart" \
  --set gateway.stateStorage.storageClassName=
reject 'Choose one claim owner' "$helper" "$values" gateway template gateway "$chart" \
  --set-json 'persistentVolumeClaims={"gateway-kubepools-gateway-state":{"accessModes":["ReadWriteMany"],"size":"1Gi"}}'
reject 'gateway.replicas must be 0 or 1' "$helper" "$values" gateway template gateway "$chart" --set gateway.replicas=2
reject 'gateway.stateAccessMode must match' "$helper" "$values" gateway template gateway "$chart" \
  --set 'gateway.stateClaimName=legacy,gateway.stateAccessMode=ReadWriteOncePod'
reject 'controller.sessionStorage.accessMode must match' "$helper" "$values" standard template standard "$chart" \
  --set controller.sessionStorage.accessMode=ReadWriteOncePod
for component in gateway controller; do
  role=$component
  if [ "$role" = controller ]; then role=standard; fi
  reject "$component.rollingUpdate.enabled must be true" "$helper" "$values" "$role" template "$role" "$chart" \
    --set "$component.rollingUpdate.enabled=false"
done
"$helper" "$values" gateway template gateway "$chart" \
  --set 'gateway.stateClaimName=legacy,gateway.stateAccessMode=ReadWriteOncePod,gateway.rollingUpdate.bootstrap=true' \
  | yq -o=json 'select(.kind == "Deployment")' | jq -e '
    .spec.strategy.type == "Recreate" and any(.spec.template.spec.containers[0].env[];
      .name == "GATEWAY_LEADERSHIP_ENABLED" and .value == "true")'

yq 'del(.controllers)' "$values" > "$dir/no-controllers.yaml"
reject 'Configure at least one controller under controllers' "$helper" "$dir/no-controllers.yaml" gateway template gateway "$chart"
yq '.controllers = {}' "$values" > "$dir/empty-controllers.yaml"
reject 'Configure at least one controller under controllers' "$helper" "$dir/empty-controllers.yaml" gateway template gateway "$chart"
reject 'or set gateway.backends when installing the Gateway directly' helm template gateway "$chart"

for id in standard docker; do
  if grep -Eq '^kind: (Namespace|Issuer|ClusterIssuer)$' "$dir/$id.yaml"; then
    echo "Backend $id must leave its pre-existing Namespace and the Gateway issuer alone." >&2
    exit 1
  fi
done
"$helper" "$values" gateway > "$dir/gateway-values.yaml"
yq -e '.gateway.internalTLS.bootstrap == true and
  .gateway.internalTLS.clusterResourceNamespace == "cert-manager" and
  .internalTLS.issuerName == "kubepools-internal" and .internalTLS.bootstrap == null' "$dir/gateway-values.yaml"

yq '.gateway.internalTLS.clusterResourceNamespace = "pki-system"' "$dir/gateway-values.yaml" > "$dir/tls.yaml"
yq '.internalTLS = (.internalTLS * .gateway.internalTLS) | del(.gateway.internalTLS)' "$dir/tls.yaml" > "$dir/legacy-tls.yaml"
helm template gateway "$chart" -n paseo-kubepools -f "$dir/tls.yaml" > "$dir/tls-render.yaml"
helm template gateway "$chart" -n paseo-kubepools -f "$dir/legacy-tls.yaml" > "$dir/legacy-tls-render.yaml"
diff "$dir/tls-render.yaml" "$dir/legacy-tls-render.yaml"
yq -r 'select(.kind == "Issuer").metadata.namespace' "$dir/tls-render.yaml" | grep -Fx pki-system
helm template gateway "$chart" -n paseo-kubepools -f "$dir/tls.yaml" --set gateway.internalTLS.bootstrap=false > "$dir/unmanaged-tls.yaml"
if grep -Eq '^kind: (Issuer|ClusterIssuer)$' "$dir/unmanaged-tls.yaml"; then
  exit 1
fi

config "$dir/gateway.yaml" | jq -e '
  .backends.standard.url == "https://standard-pool-controller.standard.svc" and
  .backends.docker.url == "https://docker-pool-controller.docker.svc" and
  .pools == {
    standard: {backend: "standard", pool: "standard", privileged: false},
    docker: {backend: "docker", pool: "docker", privileged: true}
  } and
  .principals["paseo-daemon"].pools == ["standard", "docker"]
'
config "$dir/standard.yaml" | jq -e '
  (.pools | keys) == ["standard"] and
  .pools.standard.container.resources.requests == {cpu: "250m", memory: "256Mi"}
'
config "$dir/docker.yaml" | jq -e '
  (.pools | keys) == ["docker"] and
  .pools.docker.container.resources.requests == {cpu: "500m", memory: "512Mi"} and
  .pools.docker.docker.resources.requests == {cpu: "500m", memory: "512Mi"}
'

yq '
  .controllers.old-standard = .controllers.standard |
  .controllers.old-standard.alias = "standard" |
  .controllers.old-standard.pool.id = "internal-standard" |
  .controllers.old-standard.principals.paseo-daemon.pools = ["internal-standard"] |
  .controllers.old-standard.principals.standard-only = .controllers.old-standard.principals.paseo-daemon |
  .controllers.old-standard.url = "https://legacy.example.test" |
  .controllers.old-standard.caFile = "/backend-trust/legacy-ca.crt" |
  .controllers.old-standard.clusterDisplayName = "Legacy cluster" |
  .principals.paseo-daemon.backendPrincipals.old-standard = .principals.paseo-daemon.backendPrincipals.standard |
  del(.controllers.standard, .principals.paseo-daemon.backendPrincipals.standard) |
  .principals.standard-only = {"tokenSha256": "example", "pools": ["standard"], "backendPrincipals": {"old-standard": "standard-only"}}
' "$values" > "$dir/alias.yaml"
"$helper" "$dir/alias.yaml" gateway template gateway "$chart" > "$dir/canonical-gateway.yaml"
"$helper" "$dir/alias.yaml" old-standard template standard "$chart" > "$dir/canonical-controller.yaml"
config "$dir/canonical-gateway.yaml" | jq -e '
  .backends["old-standard"] == {url: "https://legacy.example.test", caFile: "/backend-trust/legacy-ca.crt", clusterDisplayName: "Legacy cluster"} and
  .pools.standard == {backend: "old-standard", pool: "internal-standard", privileged: false} and
  .principals["standard-only"].pools == ["standard"] and
  .principals["standard-only"].backendPrincipals == {"old-standard": "standard-only"}
'
# Direct values and --set overrides can render routes before any backend is running.
"$helper" "$dir/alias.yaml" gateway > "$dir/direct-values.yaml"
helm template gateway "$chart" -n paseo-kubepools -f "$dir/direct-values.yaml" \
  --set gateway.backends.old-standard.url=https://override.example.test > "$dir/direct-render.yaml"
config "$dir/direct-render.yaml" | jq -e '
  .backends["old-standard"].url == "https://override.example.test" and
  .pools.standard == {backend: "old-standard", pool: "internal-standard", privileged: false}
'
config "$dir/canonical-controller.yaml" | jq -e '
  (.pools | keys) == ["internal-standard"] and
  .principals["paseo-daemon"].pools == ["internal-standard"]
'

"$helper" "$dir/alias.yaml" gateway | yq -o=json | jq '
  .gateway.pools = {
    standard: {backend: "old-standard", pool: "internal-standard", privileged: false},
    docker: {backend: "docker", pool: "docker", privileged: true}
  } |
  del(.gateway.backends[].alias, .gateway.backends[].pool, .gateway.backends[].privileged) |
  del(.namespace.create) |
  {releases: {gateway: .}}
' > "$dir/legacy-gateway.yaml"
"$helper" "$dir/legacy-gateway.yaml" gateway template gateway "$chart" > "$dir/legacy-render.yaml"
diff "$dir/canonical-gateway.yaml" "$dir/legacy-render.yaml"
reject 'routes to multiple controller pools' "$helper" "$dir/legacy-gateway.yaml" gateway template gateway "$chart" \
  --set-json 'gateway.pools.other={"backend":"old-standard","pool":"other","privileged":false}'
reject 'grants unknown pool alias' "$helper" "$values" gateway template gateway "$chart" \
  --set 'gateway.principals.paseo-daemon.pools={standard,missing}'
reject 'requires an explicit backend principal' "$helper" "$values" gateway template gateway "$chart" \
  --set gateway.principals.paseo-daemon.backendPrincipals.standard=123
reject 'must belong to one Gateway principal' "$helper" "$values" gateway template gateway "$chart" \
  --set-json 'gateway.principals.other={"pools":["standard"],"backendPrincipals":{"standard":"paseo-daemon"}}'
yq '.controllers.standard.allowDirectMigration = true' "$values" > "$dir/direct.yaml"
reject 'Gateway-only access' "$helper" "$dir/direct.yaml" gateway
reject 'Gateway-only access' "$helper" "$dir/direct.yaml" standard
yq '.controllers.standard.allowDirectMigration = false' "$values" > "$dir/no-direct.yaml"
"$helper" "$dir/no-direct.yaml" standard template standard "$chart" > "$dir/no-direct-render.yaml"
diff "$dir/standard.yaml" "$dir/no-direct-render.yaml"
for setting in allowDirectMigration=true principals.paseo-daemon.gatewayIdentity= principals.paseo-daemon.tokenSha256=obsolete; do
  reject 'Gateway-only access' "$helper" "$values" standard template standard "$chart" --set "controller.$setting"
done
for setting in poolDefaults.repository.claimName= poolDefaults.worktree.claimName='*' \
    poolDefaults.sharedHome.claimName=../other pool.optionalMounts.extra.mountPath=/extra \
    'poolDefaults.podSpec.volumes[0].persistentVolumeClaim.claimName=bad/name'; do
  reject 'valid PVC claimName' "$helper" "$values" standard template standard "$chart" --set "controller.$setting"
done
reject 'which is unavailable on this backend' "$helper" "$values" standard template standard "$chart" \
  --set 'controller.principals.paseo-daemon.pools={docker}'

yq '.controllers.standard.namespace.create = true | .controllers.standard.namespace.labels.team = "workspaces"' "$values" > "$dir/namespace.yaml"
"$helper" "$dir/namespace.yaml" standard template standard "$chart" --namespace=standard > "$dir/namespace-render.yaml"
yq -r 'select(.kind == "Namespace") | .metadata.name + ":" + .metadata.labels.team' "$dir/namespace-render.yaml" | grep -Fx 'standard:workspaces'
reject 'conflicts with standard namespace' "$helper" "$dir/namespace.yaml" standard template standard "$chart" -n wrong
"$helper" "$dir/namespace.yaml" standard > "$dir/backend-values.yaml"
helm template standard "$chart" -n legacy-standard -f "$dir/backend-values.yaml" > "$dir/raw-render.yaml"
yq -r 'select(.kind == "Namespace").metadata.name' "$dir/raw-render.yaml" | grep -Fx 'legacy-standard'
"$helper" "$dir/legacy-gateway.yaml" gateway template gateway "$chart" --set namespace.create=true > "$dir/owned-legacy.yaml"
yq -r 'select(.kind == "Namespace").metadata.name' "$dir/owned-legacy.yaml" | grep -Fx paseo-kubepools

# Mount edits only opt the selected backend into the dedicated state ConfigMap.
"$helper" "$values" standard template standard "$chart" \
  --set-json 'controller.pool.optionalMounts={"samples":{"claimName":"datasets","subPath":"approved/samples","mountPath":"/home/paseo/mounts/samples"}}' \
  --set 'controller.principals.paseo-daemon.mountEditors={standard}' > "$dir/mounts.yaml"
state=$(yq -r 'select(.kind == "ConfigMap" and .metadata.annotations."helm.sh/resource-policy" == "keep").metadata.name' "$dir/mounts.yaml")
test "$state" = standard-pool-controller-mounts
yq -o=json 'select(.kind == "Role")' "$dir/mounts.yaml" | jq -e --arg state "$state" '
  any(.rules[]; .resources == ["configmaps"] and .resourceNames == [$state] and .verbs == ["get", "patch"])
'
yq -o=json 'select(.kind == "Deployment")' "$dir/mounts.yaml" | jq -e --arg state "$state" '
  any(.spec.template.spec.containers[0].env[]; .name == "MOUNT_SELECTIONS_CONFIG_MAP" and .value == $state)
'
for id in standard docker gateway; do
  # Only the Deployment's environment counts; the session-claim policy names the variable in its allowlist.
  if yq -r 'select(.kind == "Deployment") | .spec.template.spec.containers[].env[]?.name' "$dir/$id.yaml" | grep -Fxq MOUNT_SELECTIONS_CONFIG_MAP; then
    echo "Mount state was enabled for a release without approved optional mounts." >&2
    exit 1
  fi
done

# The controller mounts only the session PVC's data/ directory, never the claim root, and the
# Docker guard pins every slot below data/slots/.
"$helper" "$values" docker template docker "$chart" \
  --set controller.pool.admission.enabled=true \
  --set image=registry.example.invalid/controller@sha256:1111111111111111111111111111111111111111111111111111111111111111 \
  --set controller.image=registry.example.invalid/workspace@sha256:2222222222222222222222222222222222222222222222222222222222222222 \
  --set controller.pool.docker.image=registry.example.invalid/dind@sha256:3333333333333333333333333333333333333333333333333333333333333333 \
  > "$dir/session-data.yaml"
yq -o=json 'select(.kind == "Deployment")' "$dir/session-data.yaml" | jq -e '
  [.spec.template.spec.containers[0].volumeMounts[] | select(.name == "session-storage")] ==
    [{"name": "session-storage", "mountPath": "/sessions", "subPath": "data"}]
'
grep -Fq "m.subPath == 'data/slots/' + object.metadata.name" "$dir/session-data.yaml"
grep -Fq "m.mountPath == '/sessions' && has(m.subPath) && m.subPath == 'data'" "$dir/session-data.yaml"
# Both guards preserve the writer fences and accept only a controller-created
# digest. The session guard also preserves absence on legacy Pods.
test "$(grep -Fc "['paseo.dev/parking-launch'].matches('^[a-f0-9]{64}$')" "$dir/session-data.yaml")" = 2
grep -Fq "oldObject.metadata.annotations['paseo.dev/parking-launch']" "$dir/session-data.yaml"
grep -Fq "k.startsWith('paseo.dev/')" "$dir/session-data.yaml"
if grep -Eq 'MANUAL_PARKING|PARKING_BACKEND' "$dir/session-data.yaml"; then exit 1; fi
reject 'accepts claimName' "$helper" "$values" standard template standard "$chart" --set 'controller.sessionStorage.subPath=other'

# A controller upgrade can retain the same release identity on both backends
# while each pool has its own effective relay. Exercise both entry points.
release_image=example.invalid/controller@sha256:$(printf '1%.0s' {1..64})
deployed=deploy.invalid/controller@sha256:$(printf '2%.0s' {1..64})
standard_relay=standard.invalid/agent/relay@sha256:$(printf '3%.0s' {1..64})
docker_relay=docker.invalid/guest/relay@sha256:$(printf '4%.0s' {1..64})
revision() {
  printf '%s:%s' "$1" "$2" | sha256sum | cut -d' ' -f1
}
pod_revision() {
  yq -r 'select(.kind == "Deployment").spec.template.spec.containers[0].env[] |
    select(.name == "PASEO_SANDBOX_POD_REVISION").value' "$1"
}
yq '
  .controllers.docker.pool.admission.enabled = true |
  .controllers.docker.image = "example.invalid/workspace@sha256:5555555555555555555555555555555555555555555555555555555555555555" |
  .controllers.docker.pool.docker.image = "example.invalid/dind@sha256:6666666666666666666666666666666666666666666666666666666666666666"
' "$values" > "$dir/base.yaml"
DEPLOYED="$deployed" RELEASE_IMAGE="$release_image" STANDARD_RELAY="$standard_relay" DOCKER_RELAY="$docker_relay" yq '
  .controllers[].deploymentImage = strenv(DEPLOYED) |
  .controllers[].workspaceRelease = {"appVersion":"0.9.34","image":strenv(RELEASE_IMAGE)} |
  .controllers.standard.workspaceRelease.relayImage = strenv(STANDARD_RELAY) |
  .controllers.docker.workspaceRelease.relayImage = strenv(DOCKER_RELAY)
' "$dir/base.yaml" > "$dir/pinned.yaml"
"$helper" "$dir/pinned.yaml" gateway template gateway "$chart" > "$dir/pinned-gateway.yaml"
diff -u "$dir/gateway.yaml" "$dir/pinned-gateway.yaml"
for id in standard docker; do
  relay=$standard_relay
  if [[ "$id" == docker ]]; then relay=$docker_relay; fi
  "$helper" "$dir/base.yaml" "$id" > "$dir/base-$id.yaml"
  "$helper" "$dir/pinned.yaml" "$id" template "$id" "$chart" > "$dir/shared-$id.yaml"
  helm template "$id" "$chart" -n "$id" -f "$dir/base-$id.yaml" --set-string "image=$deployed" \
    --set-string "controller.workspaceRelease.appVersion=0.9.34,controller.workspaceRelease.image=$release_image,controller.workspaceRelease.relayImage=$relay" \
    > "$dir/direct-$id.yaml"
  diff -u "$dir/direct-$id.yaml" "$dir/shared-$id.yaml"
  test "$(pod_revision "$dir/shared-$id.yaml")" = "$(revision 0.9.34 "$release_image")"
  config "$dir/shared-$id.yaml" | jq -e --arg id "$id" --arg relay "$relay" '
    .pools[$id].mcpRelay.image == $relay and (has("workspaceRelease") | not)'
  for kind in Deployment Job; do
    test "$(KIND=$kind yq -r 'select(.kind == strenv(KIND)).spec.template.spec.containers[0].image' "$dir/shared-$id.yaml")" = "$deployed"
  done
  grep -F -A1 "c.name == 'bootstrap'" "$dir/shared-$id.yaml" | grep -F 'c.image.matches("^deploy\\.invalid/controller[:@][^/]+$")'
done
grep -F -A1 "c.name == 'controller'" "$dir/shared-docker.yaml" | grep -F "c.image == \"$deployed\""
grep -F -A1 'c.name == "mcp-relay"' "$dir/shared-docker.yaml" | grep -F "c.image == \"$docker_relay\""

# Preserve merged release inputs when selecting just one backend.
{
  printf 'retained: &retained\n  workspaceRelease:\n    appVersion: "0.9.34"\n    image: %s\n    relayImage: %s\n' "$release_image" "$standard_relay"
  sed '/^  standard:$/a\    <<: *retained' "$dir/base.yaml"
} > "$dir/merged.yaml"
"$helper" "$dir/merged.yaml" standard template standard "$chart" --set-string "image=$deployed" > "$dir/merged-standard.yaml"
diff -u "$dir/direct-standard.yaml" "$dir/merged-standard.yaml"

# Identity changes must remain visible. A tag-only historical relay has no
# shape-preserving conversion to a digest, even when it matched the release.
"$helper" "$dir/pinned.yaml" standard > "$dir/pinned-standard.yaml"
direct=(helm template standard "$chart" -n standard -f "$dir/pinned-standard.yaml")
"${direct[@]}" --set-string controller.workspaceRelease.appVersion=0.9.35 > "$dir/changed.yaml"
test "$(pod_revision "$dir/changed.yaml")" = "$(revision 0.9.35 "$release_image")"
"${direct[@]}" --set-string "controller.workspaceRelease.image=$deployed" > "$dir/changed.yaml"
test "$(pod_revision "$dir/changed.yaml")" = "$(revision 0.9.34 "$deployed")"
tag=ghcr.io/lerenn/paseo-kubepools:v0.9.34
"${direct[@]}" --set-string "controller.workspaceRelease.image=$tag" > "$dir/changed.yaml"
test "$(pod_revision "$dir/changed.yaml")" = "$(revision 0.9.34 "$tag")"
test "$(config "$dir/changed.yaml" | jq -r '.pools.standard.mcpRelay.image')" = "$standard_relay"
reject 'digest-pinned' "${direct[@]}" --set-string "controller.workspaceRelease.image=$tag,controller.workspaceRelease.relayImage=$tag"
TAG_IMAGE="$tag" yq '.controllers.docker.workspaceRelease.relayImage = strenv(TAG_IMAGE)' "$dir/pinned.yaml" > "$dir/tag.yaml"
reject 'digest-pinned' "$helper" "$dir/tag.yaml" standard
for bad in '.workspaceRelease = {}' '.controllers.standard.workspaceRelease = null' '.controllers.docker.workspaceRelease.image = "bare"' '.controllers.standard.workspaceRelease.podRevision = "override"'; do
  yq "$bad" "$dir/pinned.yaml" > "$dir/invalid-release.yaml"
  reject 'workspaceRelease' "$helper" "$dir/invalid-release.yaml" gateway
done
for bad in 'false' '{}' '{"appVersion":"0.9.34","image":"repo:v1"}'; do
  reject 'workspaceRelease' helm template standard "$chart" -n standard -f "$dir/base-standard.yaml" --set-json "controller.workspaceRelease=$bad"
done
for bad in "revision=$(revision 0.9.34 "$release_image")" 'appVersion= 0.9.34' 'image=bad value' 'relayImage=repo@sha256:123'; do
  reject 'workspaceRelease' "${direct[@]}" --set-string "controller.workspaceRelease.$bad"
done

# Provider presets mount the plugin's credential mirror, never the daemon's own files.
"$helper" "$values" standard template standard "$chart" \
  --set-json 'controller.poolDefaults.sharedHome={"claimName":"paseo-home","providers":{"claude":true,"codex":true}}' \
  > "$dir/providers.yaml"
yq -r 'select(.kind == "ConfigMap" and .data."config.json") | .data."config.json"' "$dir/providers.yaml" | jq -e '
  [.pools[].sharedHome.mounts[] | select(.mountPath != "/home/paseo/.gitconfig")] as $mounts |
  ($mounts | length) == 5 and
  ($mounts | all(.subPath | startswith(".paseo-sandbox/credentials/"))) and
  ($mounts | all(.access == "ro")) and
  ($mounts | map(.mountPath) | sort) == ["/home/paseo/.claude/.credentials.json", "/home/paseo/.claude/settings.json",
    "/home/paseo/.codex/.credentials.json", "/home/paseo/.codex/auth.json", "/home/paseo/.codex/config.toml"]
'

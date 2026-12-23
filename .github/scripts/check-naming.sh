#!/usr/bin/env bash
# Local renders only. Keep the release, namespace, claim and policy names
# independent of the chart path. Refuse obsolete settings even when a new key is present.
set -euo pipefail
chart=charts/paseo-kubepools
helper=scripts/helm-installation
shared=config/installation-values.example.yaml
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
reject() {
  if "$@" > "$work/unexpected" 2>&1; then
    echo "Expected a naming conflict" >&2
    exit 1
  fi
  grep -Ei 'removed|must agree' "$work/unexpected"
}
test ! -d charts/paseo-sandboxes
if git ls-files | grep -Ei 'sandbox|sbx-|profile'; then exit 1; fi
helm package "$chart" --destination "$work"
version=$(yq '.version' "$chart/Chart.yaml")
pkg="$work/paseo-kubepools-$version.tgz"
test "$(helm show chart "$pkg" | yq .name)" = paseo-kubepools
test "$(helm show chart "$pkg" | yq .appVersion)" = "$version"
for component in standard docker gateway; do
  "$helper" "$shared" "$component" template "$component" "$pkg" > "$work/$component-current"
done
test "$(yq 'select(.kind == "Deployment") | .spec.template.spec.securityContext.runAsUser' "$work/gateway-current")" = 1000
for field in '.sandbox = .poolDefaults' '.controllers.standard.profile = .controllers.standard.pool' \
    '.principals."paseo-daemon".profiles = []' '.controllers.docker.legacyWorkspaceNames = false' \
    '.controllers.standard.principals."paseo-daemon".profiles = ["standard"]' \
    '.poolDefaults.profileChange = "immediate"' '.controllers.standard.pool.profileChange = "graceful"'; do
  yq "$field" "$shared" > "$work/removed"
  reject "$helper" "$work/removed" gateway
  reject "$helper" "$work/removed" standard
done
"$helper" "$shared" standard > "$work/backend"
for option in controller.profile.id=standard controller.sandbox.idleMinutes=10 \
    controller.legacyWorkspaceNames=true controller.legacyWorkspaceNames=false \
    controller.retainLegacyServingTLS=true controller.pool.profileChange=immediate \
    controller.serviceName=standard-sandbox-controller controller.deploymentName=standard-sandbox-controller; do
  reject helm template standard "$pkg" -n standard -f "$work/backend" --set "$option"
done
"$helper" "$shared" gateway > "$work/edge"
for option in gateway.backends.standard.profile=standard gateway.serviceName=edge-sandbox-gateway; do
  reject helm template gateway "$pkg" -n paseo-kubepools -f "$work/edge" --set "$option"
done
helm template standard "$pkg" -n standard -f "$work/backend" --set controller.pool.poolChange=immediate |
  yq -r 'select(.kind == "ConfigMap" and .data."config.json" != null) | .data."config.json"' |
  jq -e '(.pools.standard.poolChange == "immediate") and
    ([.. | objects | keys[] | select(. == "legacyWorkspaceNames" or . == "profileChange" or . == "profiles")] | length == 0)' >/dev/null

render() {
  local release=$1
  shift
  helm template "$release" "$pkg" -n standard --is-upgrade -f "$work/backend" "$@" > "$work/render"
  yq -o=json '.' "$work/render" | jq -s 'map(select(.kind)) | INDEX(.kind)' > "$work/tree"
}
references() {
  jq -e --arg service "$1" --arg deployment "$2" '
    .Deployment as $d | $d.spec.template.spec as $spec |
    $spec.containers[0].securityContext.runAsUser == 10001 and
    $d.metadata.name == $deployment and
    $d.spec.selector.matchLabels == .Service.spec.selector and
    $d.spec.selector.matchLabels == $d.spec.template.metadata.labels and
    .Service.metadata.name == $service and
    .ServiceAccount.metadata.name == $service and
    .Role.metadata.name == $service and
    .RoleBinding.roleRef.name == $service and
    .RoleBinding.subjects[0].name == $service and
    $spec.serviceAccountName == $service and
    ($spec.containers[0].env | any(.name=="CONTROLLER_SERVICE" and .value==$service)) and
    (.Certificate.spec.dnsNames | index($service+".standard.svc") != null) and
    .Certificate.spec.secretName == ($spec.volumes[]|select(.name=="tls").secret.secretName) and
    (.ValidatingAdmissionPolicyBinding.spec.policyName == .ValidatingAdmissionPolicy.metadata.name)
  ' "$work/tree" >/dev/null
}
render standard
references standard-pool-controller standard-pool-controller
# The normal rollout keeps both Services and allows only one surge Pod.
for release in standard gateway; do
  yq -o=json 'select(.kind == "Deployment")' "$work/$release-current" |
    jq -e '.spec.strategy == {"type":"RollingUpdate","rollingUpdate":{"maxSurge":1,"maxUnavailable":0}}' >/dev/null
done
test "$(yq 'select(.kind == "Deployment") | .metadata.name' "$work/gateway-current")" = gateway-kubepools-gateway
# Upgrade with the complete reviewed values, without legacy switches or workspace
# lists. Check every backend before the Gateway. Roles remain namespace-local.
for component in standard docker gateway; do
  "$helper" "$shared" "$component" template "$component" "$pkg" --is-upgrade > "$work/upgrade"
  for manifest in "$work/$component-current" "$work/upgrade"; do
    if grep -Eq 'MANUAL_PARKING|manualParking|PARKING_BACKEND' "$manifest"; then
      echo "Obsolete parking configuration in $component" >&2
      exit 1
    fi
    yq -o=json '.' "$manifest" | jq -se --arg component "$component" '
      [.[] | select(.kind=="Role" or .kind=="ClusterRole") | .rules[] |
        select(.resources | any(.=="persistentvolumeclaims" or .=="*"))] as $reads |
      if $component=="gateway" then $reads==[] else
        $reads==[{"apiGroups":[""],"resources":["persistentvolumeclaims"],"verbs":["get"],
          "resourceNames":["paseo-repositories","paseo-workspace-sessions","paseo-worktrees"]}] and
        any(.[]; .kind=="ConfigMap" and (.data."config.json" | fromjson | .allowDirect==false)) and
        any(.[]; .kind=="Deployment" and
          any(.spec.template.spec.containers[0].env[];
            .name=="CONTROLLER_LEADERSHIP_ENABLED" and .value=="true"))
      end' >/dev/null
  done
done
# Several essential mounts can be distinct subpaths on one PVC.
for component in standard docker; do
  "$helper" "$shared" "$component" template "$component" "$pkg" --is-upgrade \
    --set controller.poolDefaults.worktree.claimName=content,controller.poolDefaults.worktree.subPath=trees \
    --set controller.poolDefaults.repository.claimName=content,controller.poolDefaults.repository.subPath=repositories \
    --set controller.poolDefaults.sharedHome.claimName=content |
    yq -o=json 'select(.kind == "Role")' | jq -e '
      [.rules[] | select(.resources | index("persistentvolumeclaims"))] ==
        [{"apiGroups":[""],"resources":["persistentvolumeclaims"],"verbs":["get"],
          "resourceNames":["content","paseo-workspace-sessions"]}]' >/dev/null
done
# Resolve the final mount set, deduplicate subpaths, and ignore temporary
# volumes and unrelated PVC declarations even when Helm owns those claims.
cat > "$work/mounts" <<'EOF'
persistentVolumeClaims:
  unrelated: {accessModes: [ReadWriteMany], size: 1Gi}
controller:
  poolDefaults:
    sharedHome: {claimName: home, gitConfig: true}
    podSpec:
      volumes:
        - {name: scratch, emptyDir: {}}
        - {name: assets, persistentVolumeClaim: {claimName: static.assets}}
    optionalMounts:
      shared: {claimName: shared-data, subPath: public, mountPath: /home/paseo/mounts/shared}
  pool:
    optionalMounts:
      second: {claimName: shared-data, subPath: second, mountPath: /home/paseo/mounts/second}
      extra: {claimName: local-data, subPath: local, mountPath: /home/paseo/mounts/extra}
EOF
helm template standard "$pkg" -n standard -f "$work/backend" -f "$work/mounts" |
  yq -o=json 'select(.kind == "Role")' | jq -e '
    [.rules[] | select(.resources | index("persistentvolumeclaims"))] ==
      [{"apiGroups":[""],"resources":["persistentvolumeclaims"],"verbs":["get"],
        "resourceNames":["home","local-data","paseo-repositories","paseo-workspace-sessions","paseo-worktrees","shared-data","static.assets"]}]
  ' >/dev/null
# Reject old state even when selecting a different component or using legacy releases.
for field in '.controllers.standard.manualParking.enabled = false' '.controllers.docker.manualParking.enabled = true' \
    '.controllers.docker.pool.manualParking = false' '.principals.paseo-daemon.ManualParking.demo = "standard"' \
    '.principals.paseo-daemon.manualParking.demo = "standard"' '.controllers.standard.principals.paseo-daemon.manualParking = {}'; do
  yq "$field" "$shared" > "$work/stale"
  reject "$helper" "$work/stale" gateway
  reject "$helper" "$work/stale" standard
done
yq '{"releases": {"standard": .}} | .releases.standard.controller.manualParking.enabled = false' "$work/backend" > "$work/stale"
reject "$helper" "$work/stale" standard
yq '{"releases": {"gateway": .}} | .releases.gateway.gateway.principals.paseo-daemon.manualParking = {}' "$work/edge" > "$work/stale"
reject "$helper" "$work/stale" gateway
for setting in enabled=true enabled=false enabled=local unexpected=true; do
  reject helm template standard "$pkg" -n standard -f "$work/backend" --is-upgrade --set "controller.manualParking.$setting"
done
reject helm template gateway "$pkg" -n paseo-kubepools -f "$work/edge" --is-upgrade \
  --set 'gateway.principals.paseo-daemon.manualParking.demo=standard'
policy=$(jq -r '.ValidatingAdmissionPolicy.metadata.name' "$work/tree")
render standard --set controller.serviceName=custom-pool-controller
references custom-pool-controller custom-pool-controller
test "$policy" = "$(jq -r '.ValidatingAdmissionPolicy.metadata.name' "$work/tree")"
render standard --set controller.serviceName=custom-pool-controller,controller.deploymentName=standard-pool-controller,controller.suspended=true
references custom-pool-controller standard-pool-controller
jq -e '.Deployment.spec.replicas==0 and (.Deployment.spec.template.spec.containers[0].env | any(.name=="CONTROLLER_DEPLOYMENT" and .value=="standard-pool-controller"))' "$work/tree" >/dev/null
long=$(printf 'a%.0s' {1..53})
render "$long"
name="${long:0:47}-pool-controller"
references "$name" "$name"
test "${#name}" = 63
ID="$long" yq '(.controllers.standard | key) = strenv(ID)' "$shared" > "$work/long"
"$helper" "$work/long" gateway > "$work/gateway"
test "$(ID="$long" yq -r '.gateway.backends[strenv(ID)].url' "$work/gateway")" = "https://$name.standard.svc"

# Render the documented snippets, supplying only installation-specific values
# from the example. Never let a fallback poolDefaults mask a misspelled key.
grep -Fq 'root <code>poolDefaults</code> block' website/reference.html
grep -Fq '`poolDefaults` accepts `mcpRelay`' docs/setup-advanced.md
grep -Fq 'out of `poolDefaults`' docs/setup-advanced.md
awk '/^### Pool-wide settings and pools$/ { section = 1 }
     section && /^```yaml$/ { capture = 1; next }
     capture && /^```$/ { exit } capture' docs/setup-advanced.md > "$work/shared-snippet"
yq -e '.poolDefaults.mcpRelay.upstreamURL and .controllers.standard.pool.id and .controllers.docker.pool.id' "$work/shared-snippet" >/dev/null
yq 'del(.poolDefaults, .controllers[].pool)' "$shared" > "$work/base"
yq ea '. as $item ireduce ({}; . * $item)' "$work/base" "$work/shared-snippet" > "$work/documented"
for id in standard docker; do
  "$helper" "$work/documented" "$id" template "$id" "$pkg" > "$work/$id-doc"
  yq -r 'select(.kind == "ConfigMap" and .data."config.json" != null) | .data."config.json"' "$work/$id-doc" |
    jq -e --arg id "$id" '.pools[$id].worktree.claimName == "paseo-worktrees"' >/dev/null
done
awk '/^```yaml$/ { capture = 1; next } capture && /^```$/ { exit } capture' examples/docker-guest/README.md |
  sed "s/<approved-digest>/$(printf 'a%.0s' {1..64})/g" > "$work/guest-snippet"
yq -e '.controller.poolDefaults.worktree.claimName == "docker-worktrees"' "$work/guest-snippet" >/dev/null
"$helper" "$shared" docker | yq 'del(.controller.poolDefaults, .controller.pool)' > "$work/docker-base"
helm template paseo-docker "$pkg" -n paseo-docker-guest -f "$work/docker-base" -f "$work/guest-snippet" > "$work/guest-doc"
yq -r 'select(.kind == "ConfigMap" and .data."config.json" != null) | .data."config.json"' "$work/guest-doc" |
  jq -e '.pools.docker.worktree.claimName == "docker-worktrees" and .pools.docker.docker.enabled' >/dev/null
echo "Standard, Docker and guest documentation examples rendered with poolDefaults."

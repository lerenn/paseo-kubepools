#!/usr/bin/env bash
# Local renders only. Keep the release, namespace, claim and policy names
# independent of the chart path. Exercise both settings formats and conflicts.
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
  grep -Ei 'must agree' "$work/unexpected"
}
test ! -d charts/paseo-sandboxes
if git ls-files | grep -Ei 'sandbox|sbx-|profile'; then exit 1; fi
helm package "$chart" --destination "$work"
version=$(yq '.version' "$chart/Chart.yaml")
pkg="$work/paseo-kubepools-$version.tgz"
test "$(helm show chart "$pkg" | yq .name)" = paseo-kubepools
test "$(helm show chart "$pkg" | yq .appVersion)" = "$version"
yq '(.poolDefaults | key) = "sandbox" | (.controllers[].pool | key) = "profile" |
    (.principals[].pools | key) = "profiles" | (.controllers[].principals[].pools | key) = "profiles"' "$shared" > "$work/legacy"
for component in standard docker gateway; do
  for source in "$shared" "$work/legacy"; do
    "$helper" "$source" "$component" template "$component" "$pkg" > "$work/$component-${source##*/}"
  done
  diff -u "$work/$component-${shared##*/}" "$work/$component-legacy"
done
test "$(yq 'select(.kind == "Deployment") | .spec.template.spec.securityContext.runAsUser' "$work/gateway-legacy")" = 1000
yq '.sandbox = (.poolDefaults | sort_keys(.)) |
  .controllers[] |= (.profile = (.pool | sort_keys(.))) |
  .principals[] |= (.profiles = .pools) | .controllers[].principals[] |= (.profiles = .pools)' "$shared" > "$work/matching"
for component in standard docker gateway; do
  "$helper" "$work/matching" "$component" template "$component" "$pkg" > "$work/mixed"
  diff -u "$work/$component-legacy" "$work/mixed"
done
yq '.sandbox.profileChange = "graceful" | .poolDefaults.poolChange = "graceful"' "$work/matching" > "$work/changes"
yq '.sandbox.profileChange = "graceful"' "$work/legacy" > "$work/old-order"
yq '.poolDefaults.poolChange = "graceful"' "$shared" > "$work/new-order"
for component in standard docker; do
  for source in old-order changes new-order; do
    "$helper" "$work/$source" "$component" template "$component" "$pkg" > "$work/$source-render"
  done
  diff -u "$work/old-order-render" "$work/changes-render"
  diff -u "$work/old-order-render" "$work/new-order-render"
done
yq '.poolDefaults.profileChange = "immediate"' "$work/changes" > "$work/bad"
reject "$helper" "$work/bad" standard
yq '.controllers.standard.profile.id = "other"' "$work/matching" > "$work/conflict"
reject "$helper" "$work/conflict" gateway
yq '.principals."paseo-daemon".profiles = []' "$work/matching" > "$work/disagree"
reject "$helper" "$work/disagree" gateway template gateway "$pkg"
yq '.sandbox = {}' "$shared" > "$work/conflict"
reject "$helper" "$work/conflict" standard
"$helper" "$shared" standard > "$work/backend"
yq '.controller |= (.profile = .pool | .sandbox = .poolDefaults)' "$work/backend" > "$work/direct"
helm template standard "$pkg" -n standard -f "$work/direct" > "$work/equal"
diff -u "$work/standard-legacy" "$work/equal"
reject helm template standard "$chart" -n standard -f "$work/backend" --set controller.profile.id=other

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
  yq -o=json 'select(.kind == "Deployment")' "$work/$release-legacy" |
    jq -e '.spec.strategy == {"type":"RollingUpdate","rollingUpdate":{"maxSurge":1,"maxUnavailable":0}}' >/dev/null
done
test "$(yq 'select(.kind == "Deployment") | .metadata.name' "$work/gateway-legacy")" = gateway-kubepools-gateway
# Exercise the exact opt-in from the guide and the disabled default.
! grep -q MANUAL_PARKING "$work/render"
jq -e '[.Role.rules[].resources[]] | index("persistentvolumeclaims") == null' "$work/tree" >/dev/null
awk '/^```yaml$/ { capture = 1; next } capture && /^```$/ { exit } capture' docs/manual-parking.md > "$work/parking-snippet"
yq ea '. as $item ireduce ({}; . * $item)' "$shared" "$work/parking-snippet" > "$work/parking"
"$helper" "$work/parking" gateway template gateway "$pkg" |
  yq -r 'select(.kind == "ConfigMap" and .data."config.json" != null) | .data."config.json"' |
  jq -e '.principals["paseo-daemon"].manualParking == {"demo":"standard"}' >/dev/null
"$helper" "$work/parking" standard > "$work/parking-backend"
helm template standard "$pkg" -n standard -f "$work/parking-backend" > "$work/local"
yq -o=json '.' "$work/local" | jq -se '
  map(select(.kind)) | INDEX(.kind) |
  (.Deployment.spec.template.spec.containers[0].env | map(select(.name=="MANUAL_PARKING"))) ==
    [{"name":"MANUAL_PARKING","value":"local"}] and
  [.Role.rules[] | select(.resources | index("persistentvolumeclaims"))] ==
    [{"apiGroups":[""],"resources":["persistentvolumeclaims"],"verbs":["get"],
      "resourceNames":["paseo-repositories","paseo-workspace-sessions","paseo-worktrees"]}]
' >/dev/null
grep -Fq "c.env.filter(e, e.name == 'MANUAL_PARKING').size() == 1" "$work/local"
grep -Fq "e.name == 'MANUAL_PARKING' && e.value == 'local' && !has(e.valueFrom)" "$work/local"
# Shared and pool-specific mounts are keyed by mount name. Multiple mounts
# of the same PVC must grant exactly one read of that claim.
cat > "$work/mounts" <<'EOF'
controller:
  poolDefaults:
    optionalMounts:
      shared: {claimName: shared-data, subPath: public, mountPath: /home/paseo/mounts/shared}
  pool:
    optionalMounts:
      second: {claimName: shared-data, subPath: second, mountPath: /home/paseo/mounts/second}
      extra: {claimName: local-data, subPath: local, mountPath: /home/paseo/mounts/extra}
EOF
for mode in disabled enabled; do
  values="$work/backend"
  if [[ $mode == enabled ]]; then values="$work/parking-backend"; fi
  helm template standard "$pkg" -n standard -f "$values" -f "$work/mounts" > "$work/$mode"
  yq -o=json 'select(.kind == "Role")' "$work/$mode" | jq -e --arg mode "$mode" '
    [.rules[] | select(.resources | index("persistentvolumeclaims"))] ==
    (if $mode == "enabled" then
      [{"apiGroups":[""],"resources":["persistentvolumeclaims"],"verbs":["get"],
        "resourceNames":["local-data","paseo-repositories","paseo-workspace-sessions","paseo-worktrees","shared-data"]}]
    else [] end)
  ' >/dev/null
done
for setting in allowDirectMigration=true manualParking.enabled=local manualParking.unexpected=true; do
  if helm template standard "$pkg" -n standard -f "$work/parking-backend" --set "controller.$setting" >"$work/unexpected" 2>&1; then
    echo "Expected parking configuration rejection for $setting" >&2
    exit 1
  fi
  grep -Ei 'Gateway-only|manualParking.enabled' "$work/unexpected"
done
policy=$(jq -r '.ValidatingAdmissionPolicy.metadata.name' "$work/tree")
render standard --set controller.serviceName=standard-sandbox-controller
references standard-sandbox-controller standard-sandbox-controller
test "$policy" = "$(jq -r '.ValidatingAdmissionPolicy.metadata.name' "$work/tree")"
render standard --set controller.serviceName=standard-sandbox-controller,controller.deploymentName=standard-pool-controller,controller.suspended=true
references standard-sandbox-controller standard-pool-controller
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

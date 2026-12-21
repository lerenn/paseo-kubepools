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
  grep -Ei 'only one|only .*legacy spelling' "$work/unexpected"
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
yq '.sandbox = {}' "$shared" > "$work/conflict"
reject "$helper" "$work/conflict" standard
"$helper" "$shared" standard > "$work/backend"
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

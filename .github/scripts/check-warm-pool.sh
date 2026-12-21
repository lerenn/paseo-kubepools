#!/usr/bin/env bash
set -euo pipefail

chart=charts/paseo-kubepools
values=$1
dir=$(mktemp -d)
trap 'rm -rf -- "$dir"' EXIT
render() {
  helm template standard "$chart" -n standard -f "$values" "$@"
}
config() {
  yq -r 'select(.kind == "ConfigMap" and .data."config.json") | .data."config.json"'
}

yq 'del(.controller.pool.warmPoolCount)' "$values" > "$dir/omitted-values"
helm template standard "$chart" -n standard -f "$dir/omitted-values" > "$dir/default"
render --set controller.pool.warmPoolCount=0 > "$dir/disabled"
cmp "$dir/default" "$dir/disabled"
render --set controller.pool.warmPoolCount=2 > "$dir/enabled"
# The controller builds warm pods itself; the chart renders no warm or image-warmer workload.
test -z "$(yq 'select(.kind == "Deployment" and .metadata.annotations."paseo.dev/profile")' "$dir/enabled")"
config < "$dir/enabled" | yq -e '.pools.standard.warmPoolCount == 2' - > /dev/null
config < "$dir/default" | yq -e '.pools.standard | has("warmPoolCount") | not' - > /dev/null

render --set controller.pool.warmPoolCount=2 \
  --set-json 'controller.pool.warmPoolSizing={"min":1,"max":6}' > "$dir/dynamic"
config < "$dir/dynamic" | yq -e '.pools.standard.warmPoolCount == 2' - > /dev/null
config < "$dir/dynamic" | yq -e '.pools.standard.warmPoolSizing.min == 1' - > /dev/null
config < "$dir/dynamic" | yq -e '.pools.standard.warmPoolSizing.max == 6' - > /dev/null
for invalid in '{"min":0,"max":6}' '{"min":7,"max":6}' '{"min":1,"max":65}' '{"min":1}' '{"min":"1","max":6}' null; do
  if render --set-json "controller.pool.warmPoolSizing=$invalid" > "$dir/invalid" 2>&1; then
    echo "Unexpectedly accepted warmPoolSizing=$invalid" >&2
    exit 1
  fi
  grep -Fq 'warmPoolSizing' "$dir/invalid"
done
if scripts/helm-installation config/installation-values.example.yaml docker template docker "$chart" \
  --set-json 'controller.pool.warmPoolSizing={"min":1,"max":6}' > "$dir/invalid" 2>&1; then
  echo "Unexpectedly accepted warmPoolSizing for Docker" >&2
  exit 1
fi
grep -Fq 'warmPoolSizing is available on the standard pool' "$dir/invalid"

# Docker accepts a positive count together with chart-generated admission.
scripts/helm-installation config/installation-values.example.yaml docker template docker "$chart" \
  --set controller.pool.warmPoolCount=1 > "$dir/docker"
test -z "$(yq 'select(.kind == "Deployment" and .metadata.annotations."paseo.dev/profile")' "$dir/docker")"
config < "$dir/docker" | yq -e '.pools.docker.warmPoolCount == 1' - > /dev/null

for invalid in -1 1.5 65 true null '"1"'; do
  if render --set-json "controller.pool.warmPoolCount=$invalid" > "$dir/invalid" 2>&1; then
    echo "Unexpectedly accepted warmPoolCount=$invalid" >&2
    exit 1
  fi
  # A null can't unset the shared warmPoolCount either.
  grep -Eq 'warmPoolCount must be an integer|warmPoolCount is null' "$dir/invalid"
done

if render --set controller.pool.warmPoolCount=1 \
  --set-json 'controller.pool.trustedSharedProjects={"daemonHome":"/home/paseo","projects":[]}' > "$dir/trusted" 2>&1; then
  echo "Unexpectedly accepted trustedSharedProjects" >&2
  exit 1
fi
grep -Fq 'trustedSharedProjects was removed' "$dir/trusted"

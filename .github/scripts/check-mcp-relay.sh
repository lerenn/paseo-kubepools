#!/usr/bin/env bash
# Every sandbox carries the MCP relay: each backend's profile gets it from the shared sandbox block,
# the per-profile opt-out is rejected, and a backend without a relay doesn't render.
set -euo pipefail
chart=charts/paseo-sandboxes
relay=controller.sandbox.mcpRelay
endpoint=https://mcp.internal.example/mcp/agents

profile_config() {
  local profile=$1
  shift
  helm template "$profile" "$chart" -n "$profile" -f "$RUNNER_TEMP/$profile-values.yaml" "$@" |
    yq -r 'select(.kind == "ConfigMap" and .data."config.json" != null) | .data."config.json"' |
    jq -ce --arg name "$profile" '.profiles[$name]'
}

# Expects the render to fail with the given message.
fails_with() {
  local message=$1 output
  shift
  if output=$(helm template "$@" 2>&1); then
    echo "Rendered, but expected: $message" >&2
    exit 1
  fi
  grep -qF -- "$message" <<< "$output" || { echo "Expected '$message', got: $output" >&2; exit 1; }
}

for profile in standard docker; do
  # From sandbox.mcpRelay of the shared example values.
  profile_config "$profile" | jq -e '.mcpRelay.upstreamURL == "https://paseo-mcp.example.internal/mcp/agents" and
    .mcpRelay.caSecretName == "paseo-mcp-ca" and (.mcpRelay.image | startswith("ghcr.io/lerenn/paseo-kubepools:v"))'
  profile_config "$profile" --set "$relay.upstreamURL=$endpoint,$relay.caSecretName=other-ca" |
    jq -e --arg endpoint "$endpoint" '.mcpRelay.upstreamURL == $endpoint and .mcpRelay.caSecretName == "other-ca"'
  # The opt-out is gone: false fails, and true renders with a deprecation warning for one release.
  fails_with "every sandbox now has the MCP relay" "$profile" "$chart" -n "$profile" -f "$RUNNER_TEMP/$profile-values.yaml" \
    --set controller.profile.mcpRelayEnabled=false
  fails_with "every sandbox now has the MCP relay" "$profile" "$chart" -n "$profile" -f "$RUNNER_TEMP/$profile-values.yaml" \
    --set-string controller.profile.mcpRelayEnabled=true
  helm install --dry-run=client "$profile" "$chart" -n "$profile" -f "$RUNNER_TEMP/$profile-values.yaml" \
    --set controller.profile.mcpRelayEnabled=true | grep -q 'mcpRelayEnabled, which is deprecated'
  profile_config "$profile" --set controller.profile.mcpRelayEnabled=true | jq -e 'has("mcpRelay") and (has("mcpRelayEnabled") | not)'
  # A profile can't carry its own relay.
  fails_with "which is sandbox-wide" "$profile" "$chart" -n "$profile" -f "$RUNNER_TEMP/$profile-values.yaml" \
    --set "controller.profile.mcpRelay.upstreamURL=$endpoint"
done

# A backend without a complete relay setting fails to render.
yq 'del(.controller.sandbox.mcpRelay)' "$RUNNER_TEMP/standard-values.yaml" > "$RUNNER_TEMP/no-relay-values.yaml"
yq 'del(.controller.sandbox.mcpRelay.caSecretName)' "$RUNNER_TEMP/standard-values.yaml" > "$RUNNER_TEMP/partial-relay-values.yaml"
for values in no-relay partial-relay; do
  fails_with "Every sandbox needs the MCP relay" standard "$chart" -n standard -f "$RUNNER_TEMP/$values-values.yaml"
done
# The legacy controller.mcpRelay still works for one release, with a warning, and may not contradict the shared one.
legacy=(standard "$chart" -n standard -f "$RUNNER_TEMP/no-relay-values.yaml"
  --set "controller.mcpRelay.upstreamURL=$endpoint,controller.mcpRelay.caSecretName=legacy-ca")
helm template "${legacy[@]}" | yq -r 'select(.kind == "ConfigMap" and .data."config.json" != null) | .data."config.json"' |
  jq -e '.profiles.standard.mcpRelay.caSecretName == "legacy-ca"' > /dev/null
helm install --dry-run=client "${legacy[@]}" | grep -q 'controller.mcpRelay is deprecated'
fails_with "controller.mcpRelay differs from controller.sandbox.mcpRelay" standard "$chart" -n standard \
  -f "$RUNNER_TEMP/standard-values.yaml" --set "controller.mcpRelay.upstreamURL=$endpoint,controller.mcpRelay.caSecretName=legacy-ca"

# Warm pods are built by the controller with the same relay sidecar as cold pods; the chart renders no warm workload.
helm template standard "$chart" -n standard -f "$RUNNER_TEMP/standard-values.yaml" \
  --set "controller.profile.warmPoolCount=1" |
  yq -e 'select(.kind == "Deployment" and .metadata.annotations."paseo.dev/profile")' | grep -q . && exit 1
true

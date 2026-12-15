#!/usr/bin/env bash
# SSH keys in sandboxes (sandbox.ssh): on by default with a shared home, off without one or when
# disabled, validated, and rendered as a generated Git config only for the configured hosts.
set -euo pipefail
chart=charts/paseo-sandboxes
work=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/ssh.XXXXXX")
trap 'rm -rf -- "$work"' EXIT
scripts/helm-installation .github/fixtures/sandbox-defaults/shared.yaml standard > "$work/values.yaml"
render() { helm template standard "$chart" -n standard -f "$work/values.yaml" "$@"; }
profile() { render "$@" | yq -r 'select(.kind == "ConfigMap" and .data."config.json" != null) | .data."config.json"' | jq -c '.profiles.standard'; }
gitconfig() { render "$@" | yq -r 'select(.kind == "ConfigMap" and .data.gitconfig != null) | .data.gitconfig'; }
fails_with() {
  local message=$1 output
  shift
  if output=$(render "$@" 2>&1); then echo "Rendered, but expected: $message" >&2; exit 1; fi
  grep -qF -- "$message" <<< "$output" || { echo "Expected '$message', got: $output" >&2; exit 1; }
}

# The daemon's global Git config is independent of SSH. Explicit mounts win.
profile --set controller.sandbox.ssh.enabled=false | jq -e '.sharedHome.mounts | contains([{"mountPath":"/home/paseo/.gitconfig","subPath":".gitconfig","access":"ro"}])' >/dev/null
profile --set controller.sandbox.sharedHome.gitConfig=false | jq -e 'all(.sharedHome.mounts[]?; .mountPath != "/home/paseo/.gitconfig")' >/dev/null
profile --set-json 'controller.sandbox.sharedHome.mounts=[{"mountPath":"/home/paseo/.gitconfig","subPath":"custom","access":"ro"}]' | jq -e '[.sharedHome.mounts[] | select(.mountPath=="/home/paseo/.gitconfig").subPath] == ["custom"]' >/dev/null
fails_with "sharedHome.gitConfig must be true or false" --set controller.sandbox.sharedHome.gitConfig=no

# On by default with a shared home.
profile | jq -e '.ssh == {"path": ".ssh", "hosts": ["github.com"], "gitConfigMap": "standard-sandbox-controller-sandbox-git"}' > /dev/null
gitconfig | grep -qF 'insteadOf = https://github.com/'
gitconfig | grep -qF 'path = /etc/gitconfig'
gitconfig | grep -qF 'sshCommand = ssh -o StrictHostKeyChecking=yes -o BatchMode=yes'
# Configured path and hosts.
profile --set controller.sandbox.ssh.path=.ssh/paseo-sandbox --set-json 'controller.sandbox.ssh.hosts=["github.com","gitlab.example.com"]' |
  jq -e '.ssh.path == ".ssh/paseo-sandbox" and .ssh.hosts == ["github.com", "gitlab.example.com"]' > /dev/null
gitconfig --set-json 'controller.sandbox.ssh.hosts=["gitlab.example.com"]' | grep -qF '[url "git@gitlab.example.com:"]'
if gitconfig --set-json 'controller.sandbox.ssh.hosts=["gitlab.example.com"]' | grep -qF github.com; then exit 1; fi
# Owner prefixes: only those owners go over SSH.
gitconfig --set-json 'controller.sandbox.ssh.hosts=["github.com/example-org"]' | grep -qF '[url "git@github.com:example-org/"]'
gitconfig --set-json 'controller.sandbox.ssh.hosts=["github.com/example-org"]' | grep -qF 'insteadOf = git@github.com:example-org/'
# Off: no setting, no Git config.
profile --set controller.sandbox.ssh.enabled=false | jq -e 'has("ssh") | not' > /dev/null
test -z "$(gitconfig --set controller.sandbox.ssh.enabled=false)"
# Without a shared home it stays off, with a warning.
yq 'del(.controller.sandbox.sharedHome)' "$work/values.yaml" > "$work/no-home.yaml"
helm template standard "$chart" -n standard -f "$work/no-home.yaml" | yq -r 'select(.kind == "ConfigMap" and .data."config.json" != null) | .data."config.json"' |
  jq -e '.profiles.standard | has("ssh") | not' > /dev/null
helm install --dry-run=client standard "$chart" -n standard -f "$work/no-home.yaml" | grep -q 'sandbox.ssh is enabled, but profile standard has no shared home'
if helm install --dry-run=client standard "$chart" -n standard -f "$work/no-home.yaml" --set controller.sandbox.ssh.enabled=false |
  grep -q 'sandbox.ssh is enabled'; then exit 1; fi
# Validation, and a profile can't set it.
fails_with "sandbox.ssh.path must be a relative path" --set controller.sandbox.ssh.path=/root/.ssh
fails_with "sandbox.ssh.path must be a relative path" --set controller.sandbox.ssh.path=../.ssh
fails_with "sandbox.ssh.hosts must list 1 to 16 hosts or host/owner prefixes" --set-json 'controller.sandbox.ssh.hosts=[]'
fails_with "is not a host or host/owner prefix" --set-json 'controller.sandbox.ssh.hosts=["git@github.com"]'
fails_with "is not a host or host/owner prefix" --set-json 'controller.sandbox.ssh.hosts=["github.com/../x"]'
fails_with "is not a host or host/owner prefix" --set-json "controller.sandbox.ssh.hosts=[\"$(printf 'a%.0s' {1..63}).$(printf 'b%.0s' {1..63}).$(printf 'c%.0s' {1..63}).$(printf 'd%.0s' {1..63})\"]"
fails_with "sandbox.ssh.enabled must be true or false" --set-string controller.sandbox.ssh.enabled=yes
fails_with "sandbox.ssh.keys is not a setting" --set controller.sandbox.ssh.keys=x
fails_with "Profile standard sets ssh, which is sandbox-wide" --set controller.profile.ssh.enabled=false
fails_with "sandbox.ssh.path .claude overlaps" --set controller.sandbox.ssh.path=.claude
fails_with "sandbox.ssh.path .ssh overlaps .ssh/config" \
  --set-json 'controller.sandbox.sharedHome.mounts=[{"subPath":".ssh/config","mountPath":"/home/paseo/.ssh-config","access":"rw"}]'
# Verify the generated rewrite table with Git, including canonical SSH and push URLs.
gitconfig --set-json 'controller.sandbox.ssh.hosts=["github.com/example-org","gitlab.example.com/a/b"]' > "$work/gitconfig"
for scope in github.com/example-org gitlab.example.com/a/b; do
  host=${scope%%/*}
  owner=${scope#*/}
  canonical="git@$host:$owner/"
  expected=$(printf '%s\n' "https://$host/$owner/" "ssh://git@$host/$owner/" "$canonical")
  for rule in insteadOf pushInsteadOf; do
    test "$(git config --file "$work/gitconfig" --get-all "url.$canonical.$rule")" = "$expected"
  done
done
# The image may rewrite SSH to HTTPS. The generated system config must take
# precedence for both fetch and push while preserving behavior outside its scope.
cat > "$work/image-gitconfig" <<'EOF'
[url "https://github.com/"]
  insteadOf = git@github.com:
  insteadOf = ssh://git@github.com/
  pushInsteadOf = git@github.com:
  pushInsteadOf = ssh://git@github.com/
EOF
export GIT_CONFIG_SYSTEM="$work/system-gitconfig" GIT_CONFIG_GLOBAL=/dev/null
git init -q "$work/repo"
git -C "$work/repo" remote add fixture https://github.com/example-org/x
for scope in github.com github.com/example-org; do
  gitconfig --set "controller.sandbox.ssh.hosts={$scope}" |
    sed "s@/etc/gitconfig@$work/image-gitconfig@" > "$GIT_CONFIG_SYSTEM"
  for url in git@github.com:example-org/x https://github.com/example-org/x ssh://git@github.com/example-org/x; do
    test "$(git -C "$work/repo" ls-remote --get-url "$url")" = git@github.com:example-org/x
    git -C "$work/repo" remote set-url fixture "$url"
    git -C "$work/repo" remote get-url --push fixture |
      grep -Fxq 'git@github.com:example-org/x'
  done
done
test "$(git -C "$work/repo" ls-remote --get-url git@github.com:other/y)" = https://github.com/other/y
test "$(git -C "$work/repo" ls-remote --get-url https://github.com/example-orgx/y)" = https://github.com/example-orgx/y
echo "SSH: on by default with a shared home, off when disabled or without one, validated, Git config per host."

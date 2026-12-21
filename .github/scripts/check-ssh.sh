#!/usr/bin/env bash
# SSH keys in workspaces (poolDefaults.ssh): on by default with a shared home, off without one or when
# disabled, validated, and rendered as a generated Git config only for the configured hosts.
set -euo pipefail
chart=charts/paseo-kubepools
work=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/ssh.XXXXXX")
trap 'rm -rf -- "$work"' EXIT
scripts/helm-installation .github/fixtures/pool-defaults/shared.yaml standard > "$work/values.yaml"
render() { helm template standard "$chart" -n standard -f "$work/values.yaml" "$@"; }
pool() { render "$@" | yq -r 'select(.kind == "ConfigMap" and .data."config.json" != null) | .data."config.json"' | jq -c '.pools.standard'; }
gitconfig() { render "$@" | yq -r 'select(.kind == "ConfigMap" and .data.gitconfig != null) | .data.gitconfig'; }
fails_with() {
  local message=$1 output
  shift
  if output=$(render "$@" 2>&1); then echo "Rendered, but expected: $message" >&2; exit 1; fi
  grep -qF -- "$message" <<< "$output" || { echo "Expected '$message', got: $output" >&2; exit 1; }
}

# The daemon's global Git config is independent of SSH. Explicit mounts win.
pool --set controller.poolDefaults.ssh.enabled=false | jq -e '.sharedHome.mounts | contains([{"mountPath":"/home/paseo/.gitconfig","subPath":".gitconfig","access":"ro"}])' >/dev/null
pool --set controller.poolDefaults.sharedHome.gitConfig=false | jq -e 'all(.sharedHome.mounts[]?; .mountPath != "/home/paseo/.gitconfig")' >/dev/null
pool --set-json 'controller.poolDefaults.sharedHome.mounts=[{"mountPath":"/home/paseo/.gitconfig","subPath":"custom","access":"ro"}]' | jq -e '[.sharedHome.mounts[] | select(.mountPath=="/home/paseo/.gitconfig").subPath] == ["custom"]' >/dev/null
fails_with "sharedHome.gitConfig must be true or false" --set controller.poolDefaults.sharedHome.gitConfig=no

# On by default with a shared home.
pool | jq -e '.ssh == {"path": ".ssh", "hosts": ["github.com"], "gitConfigMap": "standard-pool-controller-workspace-git"}' > /dev/null
gitconfig | grep -qF 'insteadOf = https://github.com/'
gitconfig | grep -qF 'path = /etc/gitconfig'
gitconfig | grep -qF 'sshCommand = ssh -o StrictHostKeyChecking=yes -o BatchMode=yes'
# Configured path and hosts.
pool --set controller.poolDefaults.ssh.path=.ssh/kubepools --set-json 'controller.poolDefaults.ssh.hosts=["github.com","gitlab.example.com"]' |
  jq -e '.ssh.path == ".ssh/kubepools" and .ssh.hosts == ["github.com", "gitlab.example.com"]' > /dev/null
gitconfig --set-json 'controller.poolDefaults.ssh.hosts=["gitlab.example.com"]' | grep -qF '[url "git@gitlab.example.com:"]'
if gitconfig --set-json 'controller.poolDefaults.ssh.hosts=["gitlab.example.com"]' | grep -qF github.com; then exit 1; fi
# Owner prefixes: only those owners go over SSH.
gitconfig --set-json 'controller.poolDefaults.ssh.hosts=["github.com/example-org"]' | grep -qF '[url "git@github.com:example-org/"]'
gitconfig --set-json 'controller.poolDefaults.ssh.hosts=["github.com/example-org"]' | grep -qF 'insteadOf = git@github.com:example-org/'
# Off: no setting, no Git config.
pool --set controller.poolDefaults.ssh.enabled=false | jq -e 'has("ssh") | not' > /dev/null
test -z "$(gitconfig --set controller.poolDefaults.ssh.enabled=false)"
# Without a shared home it stays off, with a warning.
yq 'del(.controller.poolDefaults.sharedHome)' "$work/values.yaml" > "$work/no-home.yaml"
helm template standard "$chart" -n standard -f "$work/no-home.yaml" | yq -r 'select(.kind == "ConfigMap" and .data."config.json" != null) | .data."config.json"' |
  jq -e '.pools.standard | has("ssh") | not' > /dev/null
helm install --dry-run=client standard "$chart" -n standard -f "$work/no-home.yaml" | grep -q 'poolDefaults.ssh is enabled, but pool standard has no shared home'
if helm install --dry-run=client standard "$chart" -n standard -f "$work/no-home.yaml" --set controller.poolDefaults.ssh.enabled=false |
  grep -q 'poolDefaults.ssh is enabled'; then exit 1; fi
# Validation, and a pool can't set it.
fails_with "poolDefaults.ssh.path must be a relative path" --set controller.poolDefaults.ssh.path=/root/.ssh
fails_with "poolDefaults.ssh.path must be a relative path" --set controller.poolDefaults.ssh.path=../.ssh
fails_with "poolDefaults.ssh.hosts must list 1 to 16 hosts or host/owner prefixes" --set-json 'controller.poolDefaults.ssh.hosts=[]'
fails_with "is not a host or host/owner prefix" --set-json 'controller.poolDefaults.ssh.hosts=["git@github.com"]'
fails_with "is not a host or host/owner prefix" --set-json 'controller.poolDefaults.ssh.hosts=["github.com/../x"]'
fails_with "is not a host or host/owner prefix" --set-json "controller.poolDefaults.ssh.hosts=[\"$(printf 'a%.0s' {1..63}).$(printf 'b%.0s' {1..63}).$(printf 'c%.0s' {1..63}).$(printf 'd%.0s' {1..63})\"]"
fails_with "poolDefaults.ssh.enabled must be true or false" --set-string controller.poolDefaults.ssh.enabled=yes
fails_with "poolDefaults.ssh.keys is not a setting" --set controller.poolDefaults.ssh.keys=x
fails_with "Pool standard sets ssh, which is pool-wide" --set controller.pool.ssh.enabled=false
fails_with "poolDefaults.ssh.path .claude overlaps" --set controller.poolDefaults.ssh.path=.claude
fails_with "poolDefaults.ssh.path .ssh overlaps .ssh/config" \
  --set-json 'controller.poolDefaults.sharedHome.mounts=[{"subPath":".ssh/config","mountPath":"/home/paseo/.ssh-config","access":"rw"}]'
# Verify the generated rewrite table with Git, including canonical SSH and push URLs.
gitconfig --set-json 'controller.poolDefaults.ssh.hosts=["github.com/example-org","gitlab.example.com/a/b"]' > "$work/gitconfig"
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
  gitconfig --set "controller.poolDefaults.ssh.hosts={$scope}" |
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

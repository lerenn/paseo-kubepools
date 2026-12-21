#!/usr/bin/env bash
# Runs the chart's rendered Go session bootstrap command as UID 10001 with no capabilities
# against claim roots in each supported and unsupported state.
set -euo pipefail
chart=charts/paseo-kubepools
values=config/installation-values.example.yaml
image=${BOOTSTRAP_IMAGE:-debian:bookworm-slim}
dir=$(mktemp -d)
trap 'docker run --rm -v "$dir:/w" "$image" rm -rf /w/claims; rm -rf "$dir"' EXIT
command=$(scripts/helm-installation "$values" standard template standard "$chart" -n standard \
  --show-only templates/session-bootstrap.yaml | yq -o=json -I=0 '.spec.template.spec.containers[0].command')
test "$command" = '["/paseo-session-bootstrap","1000"]'
CGO_ENABLED=0 go build -trimpath -o "$dir/bootstrap" ./cmd/session-bootstrap

# prepare <name> <shell run as root to build the claim root>
prepare() { docker run --rm -v "$dir:/w" "$image" sh -ec "mkdir -p /w/claims/$1 && cd /w/claims/$1 && $2"; }
bootstrap() {
  docker run --rm --user 10001:1000 --cap-drop ALL --security-opt no-new-privileges \
    -v "$dir/claims/$1:/claim" -v "$dir/bootstrap:/paseo-session-bootstrap:ro" --entrypoint /paseo-session-bootstrap "$image" 1000
}
inspect() { docker run --rm -v "$dir:/w" "$image" sh -c "cd /w/claims/$1 && $2"; }

# Longhorn: a 0777 root, reset on every share start.
prepare longhorn 'chmod 0777 .'
bootstrap longhorn
test "$(inspect longhorn "stat -c '%u %g %a' data")" = "10001 1000 2700"
bootstrap longhorn   # idempotent
inspect longhorn 'chmod 0777 . && chown 0:0 .'
bootstrap longhorn

# A drained v0.7.0/v0.8.0 root: moved into data/ with nothing deleted.
prepare legacy 'mkdir -p workspaces/sbx-aaa/claude/projects slots bindings && echo history > workspaces/sbx-aaa/claude/projects/s.jsonl && chown -R 10001:1000 . && chmod 2700 .'
bootstrap legacy
test "$(inspect legacy 'cat data/workspaces/sbx-aaa/claude/projects/s.jsonl')" = history
test "$(inspect legacy 'ls -A | tr "\n" " "')" = "data "

# A legacy root still in use must be drained first, and is left untouched.
prepare busy 'mkdir -p workspaces slots/sbx-bbb bindings && chown -R 10001:1000 . && chmod 2700 .'
if bootstrap busy 2> "$dir/err"; then echo "busy root migrated" >&2; exit 1; fi
grep -q 'drain the backend before migrating sessions' "$dir/err"
test "$(inspect busy 'ls -A | tr "\n" " "')" = "bindings slots workspaces "

# Both layouts present: never nest or merge automatically.
prepare both 'mkdir -p workspaces data/workspaces && chown -R 10001:1000 . && chmod 2700 . data'
if bootstrap both 2> "$dir/err"; then echo "nested workspaces/" >&2; exit 1; fi
grep -q 'merge them by hand' "$dir/err"

# A root-owned 0755 root (fresh volume on most block storage): clear guidance, no changes.
prepare rooted 'chown 0:0 . && chmod 0755 .'
if bootstrap rooted 2> "$dir/err"; then echo "rooted root accepted" >&2; exit 1; fi
grep -q 'cannot create data directory; prepare it' "$dir/err"
test -z "$(inspect rooted 'ls -A')"

# data/ created by kubelet as root: refuse with the owner message.
prepare kubelet 'chmod 0777 . && mkdir data && chmod 0755 data'
if bootstrap kubelet 2> "$dir/err"; then echo "root-owned data/ accepted" >&2; exit 1; fi
grep -q 'must be a directory owned by UID 10001' "$dir/err"
# The drain check treats an unreadable legacy directory as an error, not as empty.
prepare unreadable 'mkdir -p slots/sbx-ccc && chown -R 10001:1000 . && chmod 2700 . && chown 0:0 slots && chmod 0700 slots'
if bootstrap unreadable 2> "$dir/err"; then echo "unreadable slots/ treated as drained" >&2; exit 1; fi
grep -q "cannot read the claim root's slots directory" "$dir/err"
echo "Go session bootstrap passed every claim-root case."

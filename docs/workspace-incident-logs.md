# Workspace incident logs

Start with the Paseo workspace ID and an incident start time in UTC. The plugin
writes single-line `sandbox.lifecycle` version 1 records through Paseo's existing
plugin log. `launchId` identifies one hook attempt and changes on retry.
`reservationId` identifies a prepared checkout. An `assigned` checkout event
joins that reservation's earlier activity to the workspace. A `wrapped` launch
means the hook returned a wrapper. A `ready` provisioning event means the
controller reported a ready pod. A stop marked `requested` is a successful stop
request, and deletion must be confirmed independently.

The Gateway and controllers use the same schema with a `component` field.
`workspaceKey` is the SHA-256 digest of the UTF-8 Paseo workspace ID.
The Gateway computes it from the authenticated request path. The controller
records it and the originating `launchId` on new and warm-assigned pods, then
copies the pod identity to the replacement handoff journal. Existing pods can
supply their Kubernetes UID during rollout. A fresh launch attempt can have a
new launch ID while reusing the same pod.

An `execId` identifies one Gateway stream and its controller execution. Gateway
completion describes the HTTP relay. The controller classifies the command as
`complete`, `nonzero`, `disconnected`, `transport`, `protocol`, or `rejected`.
A deletion request is distinct from observed termination and completed session
cleanup. A replacement is retired once the old pod and its workspace binding
have been released. The next launch joins via the workspace key. Readiness is
logged on observed transitions. A successor controller can observe an existing
state again, with the same pod UID.

## Query the cluster

Run from the host Kubernetes context. Set the namespace, incident start
time, and workspace ID. Include a reservation ID, launch ID, pod UID, or exec ID
from the results to expand the search. An empty value disables that match.

```bash
ns=REPLACE_WITH_NAMESPACE
since=2026-12-07T10:00:00Z
workspace=wks_REPLACE_ME
workspace_key=$(printf '%s' "$workspace" | sha256sum | cut -d ' ' -f 1)
reservation=
launch=
pod_uid=
execution=

kubectl -n "$ns" get pods -o name |
while IFS= read -r pod; do
  case "$pod" in
    pod/paseo-standard-pool-controller-*|pod/paseo-docker-pool-controller-*) container=controller ;;
    pod/paseo-kubepools-gateway-*) container=gateway ;;
    pod/paseo-[0-9]*) container=paseo ;;
    *) continue ;;
  esac
  kubectl -n "$ns" logs "$pod" -c "$container" --since-time="$since"
done | jq -Rc --arg w "$workspace" --arg k "$workspace_key" --arg r "$reservation" --arg l "$launch" --arg p "$pod_uid" --arg e "$execution" '
  fromjson? |
  if .event == "sandbox.lifecycle" then .
  else (.message | strings | fromjson?) | .component = "plugin"
  end |
  select(.event == "sandbox.lifecycle" and .version == 1) |
  select(($w != "" and (.workspaceId == $w or .workspaceKey == $k)) or
         ($r != "" and .reservationId == $r) or ($l != "" and .launchId == $l) or
         ($p != "" and .podUid == $p) or ($e != "" and .execId == $e))
' | jq -sc 'sort_by(.time)[]'
```

For restarted containers, run the query with `--previous` and the same filter.
An already deleted pod cannot be queried through this endpoint. For a live
daemon, `paseo plugin logs kubernetes-sandbox --json` shows recent plugin output.

Find current pod IDs from **KubePools → Pods**. Given a reservation ID,
use the controller's pod label to look up that reservation without printing the
pod environment or spec.

```bash
kubectl -n "$ns" get pods -l "paseo.dev/reservation=$reservation" -o json |
  jq -c '.items[] | {pod: .metadata.name, podUid: .metadata.uid,
                     phase: .status.phase, deletedAt: .metadata.deletionTimestamp}'
```

Host labels on translated vCluster pods may differ. Use the same selector in the
guest context if the host selector is empty.

## What survives

- Paseo's plugin log tail is in memory. The Core implementation inspected caps
  it at 500 entries or 256 KiB per plugin and forwards entries to the daemon
  logger at info level. A daemon restart resets that tail.
- The cluster's kubelet reported a 10 MiB rotation size and five files per container on
  the node checked. `kubectl logs` serves the latest file for a container.
  `--previous` can recover the immediately previous container instance if the
  pod and its logs remain on the node. Older rotated files require an authorized
  node-side read and can disappear as rotation or pod cleanup proceeds.
- Loki is configured with S3-backed storage. The cluster's Alloy file source points at
  `/var/log/pods`, but its running DaemonSet has no host log mount. The Loki
  query returned no matching daemon, Gateway, or controller streams in the
  checked 24-hour window. Treat central recovery and any retention window as
  unverified. The seven-day old-sample limit is an ingestion rule.
- The daemon's persisted setup and reservation records preserve current state
  while their volume and records remain. They are operational state, so later
  retries and cleanup can overwrite or delete them. Keep incident queries on
  the allowlisted log fields. Setup records can contain command diagnostics.

Deployment acceptance still needs to demonstrate the new events in a real launch and
verify the supported collection path. Retention and collection settings were
left as found.

## Setup and warm eligibility

The warm checkout can prepare verified Git files and linked
submodules only. Workspace setup still runs through Paseo after the checkout is adopted. When
Git ident or line-ending conversions prevent exact verification, the daemon emits a
`sandbox.lifecycle` reservation event with outcome `ineligible` and reason `checkout-conversion`.
Paseo can still create the workspace through the cold path. If setup changes the mount plan before
launch, the controller compares it with the standby's mounts and starts cold when they differ.
Those launches report an `incompatible` warm outcome and do not count as autosizing demand.

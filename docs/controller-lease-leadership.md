# Rolling controller and Gateway upgrades

## First upgrade from v0.8.19

The first upgrade from v0.8.19 requires a one-time maintenance restart. The
v0.8.19 binaries do not participate in Lease handoff or retain active streams
for their successors. Pause launches and drain active commands, preserve the
session and route claims, and update the controllers and Gateway with
`rollingUpdate.enabled: true` and `rollingUpdate.bootstrap: true` under each
component's values. Bootstrap uses `Recreate` while enabling Lease leadership
in the new processes. Normal fresh installations start in rolling mode with
compatible storage. Helm initializes a pre-provisioned controller session claim
on first install. For normal GitOps installs, prepare its `data/` directory
before syncing because Argo CD renders new installs and upgrades the same way.

For GitOps migration, pause sync and launches, drain and scale down the legacy
controller and Gateway, and confirm their prior Pods have retired in both the
guest and host where relevant. Apply the approved admission guards and sync the
maintenance bootstrap values. Wait for the new Lease holders to become Ready.
Before clearing bootstrap, verify the live Deployments and Pods are all
Lease-capable and the successor configuration keeps the same mounted claims.
Live Helm performs these checks when it can look up the cluster objects.
GitOps offline rendering requires the operator to enforce the same checks.

Preserve the PVC names, existing route mappings, session storage layout and
GIDs during the bootstrap. Apply the admission policies for both the host and
guest Pod shapes before updating an admission-protected backend. Upgrade the
Paseo plugin to pick up the bounded retries for the rollout responses. After
bootstrap, check that each Deployment has one Ready Pod and that the Lease
named after the Deployment lists that Pod's UID as `spec.holderIdentity`.
Clear `rollingUpdate.bootstrap` to enable `RollingUpdate` for later compatible
upgrades. A move to RWO placement can itself update the Pod template. The
bootstrap holder already supports handoff at that point.

## Controller and Gateway handoff

Each Deployment has one desired replica with `maxSurge: 1` and
`maxUnavailable: 0`. Its active Pod renews a namespaced Lease every two seconds
with a fifteen-second lifetime. A candidate from a newer ReplicaSet of the
same Deployment requests handoff after initializing. The incumbent confirms
that the candidate container is running and has the advertised restart count.
It then marks itself unready, refuses new work, and waits for admitted requests
and reconciliation to finish before releasing the Lease. The candidate must
acquire the Lease and load current state before it becomes Ready. An expired
Lease remains held while the original Pod is still present and potentially
running.

The controller publishes a drain Lease before relinquishing leadership when
it has active execs. It keeps those HTTP/2 streams attached to the old Pod.
The successor reads the records before it serves traffic and protects the
recorded workspaces from changes and session retirement until their streams
close. A drain record stays active while the old Pod can still be serving its
streams, even if API connectivity temporarily prevents record updates. For a
stale workspace Pod, the session finalizer still requires the kubelet's writer
termination evidence before the controller moves session data. A successful
DELETE request only starts termination.

The Gateway uses its own Lease. The incumbent waits for admitted route
operations to finish before releasing it. Each route is published with a
unique temporary file and atomic rename, and the successor reads and validates
the route state before it serves traffic. Established HTTP/2 streams stay on
the old Gateway through SIGTERM. The old controller and Gateway close their
listeners on SIGTERM and drain existing connections for up to 59 minutes by
default, within the one-hour Pod termination grace period. Set `drainGraceMs`
under each component to tune that deadline.

Traffic arriving before the new Service endpoint propagates can receive a 503
marked `x-paseo-rollout-retry: 1` before the workspace operation is dispatched.
The plugin reconnects and retries those responses within its existing launch
deadline. The exec launcher retries those marked refusals on fresh, verified
TLS connections for up to 30 seconds. A connection reset after exec dispatch
can have an unknown outcome and the launcher surfaces the connection failure.

## Workspace pod replacement

A fully enabled backend stamps workspace pods with the controller image and chart
release revision. Stale assigned pods, including claimed warm pods, keep their
existing commands until idle. An explicit `poolChange: immediate` can still
request immediate replacement for a pool-only change on the current controller.

Each backend serializes its workspace writer handoffs. It records the active
handoff on the controller-owned session PVC before requesting pod deletion. The
queue advances after the session-writer finalizer moves the transcripts back to
the workspace and Kubernetes retires the old Pod UID. Launches for stale idle
assignments report a pending replacement while the queue is busy. The next
launch keeps the existing workspace identity and session data.

## Maintenance rollback to v0.8.19

Keep launches paused throughout rollback. An ordinary Helm rollback across
this version boundary is unsafe while a controller or Gateway can still
write. The v0.8.19 binaries start serving without consulting the Lease.

1. Hold new launches and execs and pause warm-pool publishing. Let existing
   streams and admitted mutations finish. Scale the Gateway and all affected
   backend Deployments to zero and verify every current and draining process
   has stopped. In vCluster, also verify the matching host Pods are gone or
   the node is fenced. A missing guest Pod object alone is insufficient.
2. Retain the session and Gateway route PVCs and the existing workspace
   bindings. Preserve the Service identities, claim names and GIDs. Keep
   terminating session writers fenced until normal retirement or verified
   operator recovery.
3. While the Deployments are stopped, stage and verify the paired host and
   guest Deny policies for the exact v0.8.19 controller, bootstrap and workspace
   forms. Verify already-admitted workspace Pods can still receive retirement
   metadata updates. Keep the guards enforced throughout the change.
4. Remove the stopped backend and Gateway Deployment objects with foreground
   deletion. Preserve their Services, claims, credentials and admission guards.
   Recreating the Deployments from the target chart clears defaulted Pod fields
   such as the Gateway's Lease-specific service account.
5. Apply the pinned v0.8.19 chart and images with the existing storage and route
   settings. Start the backends before the Gateway. Verify the claims, route
   mappings and session transcripts with a test workspace, then resume launches.
   Use the maintenance bootstrap procedure again when re-enabling Lease leadership.

## Storage and admission requirements

Normal installs and upgrades use rolling mode. The Gateway provisions a
retained RWX route claim by default when configured with an RWX-capable storage
class. Existing filesystem claims must support RWX or colocated RWO. Use
`controller.sessionStorage.accessMode` and `gateway.stateAccessMode` to
declare existing claims when rendering offline, or declare the mode in
`persistentVolumeClaims`. Live Helm also checks the actual claim and rejects
claim changes while Pods still use the old one. Keep controller and workspace
Pods on the same node when using RWO. RWOP is supported only during the explicit
maintenance bootstrap or when running the pinned legacy release. Normal rolling
upgrades skip the pre-upgrade session bootstrap Job. Complete storage layout
migration separately while workloads are stopped. [Gateway claim migration](setup-advanced.md#move-an-existing-route-claim-during-maintenance)

Force deletion requires verified process termination or infrastructure fencing
before Kubernetes removes the holder Pod object. Keep the election Lease
while the workload is live. [Controller and Gateway force-delete fencing](https://github.com/lerenn/paseo-kubepools/issues/76)

The kind test uses real Kubernetes Deployments, Services, Leases, admission and
hostPath-backed claims. It exercises an RWX controller and a colocated RWO
Gateway, a held route mutation across Gateway handoff, a new workspace on the
successor controller, a long exec through both old Pods, and the session
transcript after workspace replacement. RWOP stream preservation and multi-node
CSI scheduling and mounts have separate coverage requirements.
[RWOP rollout](https://github.com/lerenn/paseo-kubepools/issues/77), [Multi-node CSI rollout](https://github.com/lerenn/paseo-kubepools/issues/78)

Verify the paired host and guest Deny policies with the exact
old and new controller Pod templates and images. Confirm admission of the new
Pod, continued operation of the already-admitted draining Pod and denial of
unauthorized Pod shapes. The guest Pod needs the rollout environment variables
and projected service account credentials. The translated Pod must retain
its policy-approved identity, credentials and mounts. Check the Leases and
Service endpoints on the cluster where each Deployment runs before resuming
launches. [vCluster admission gate](https://github.com/lerenn/paseo-kubepools/issues/79)

# Upgrading to KubePools

**Unreleased.** Use this guide only with a chart and binaries that include the rename. A pool defines how to provision workspaces. A warm workspace is a ready, unassigned instance in that pool. Its physical Pod name and session slot can differ from the assignment key. A Paseo workspace ID is a separate, opaque ID.

## Select the chart

| Release | OCI path under `oci://ghcr.io/lerenn/paseo-kubepools/charts/` | GitHub asset |
| --- | --- | --- |
| [v0.9.32](https://github.com/lerenn/paseo-kubepools/releases/tag/v0.9.32) | `paseo-sandbox-controller` | [paseo-sandbox-controller-0.9.32.tgz](https://github.com/lerenn/paseo-kubepools/releases/download/v0.9.32/paseo-sandbox-controller-0.9.32.tgz) |
| First release containing this change and later | `paseo-kubepools` | `paseo-kubepools-<version>.tgz` |

For older tags, use their own assets, for example [v0.9.8](https://github.com/lerenn/paseo-kubernetes-sandboxes/releases/download/v0.9.8/paseo-sandbox-controller-0.9.8.tgz). The image and chart have separate digests. The source chart under `charts/paseo-kubepools` shares the current repository version until publication. Packaging it locally does not publish that version.

For a new installation follow [setup](setup.md). For an existing release, export the complete values, record the old chart, image, claim and Service identities, and back up the route and session stores. Keep **the same Helm release name and namespace**. Use reviewed values with the helper from the target tag. For example, with release and namespace both named `standard`, preview the maintenance stage before applying it.

```sh
helm pull oci://ghcr.io/lerenn/paseo-kubepools/charts/paseo-kubepools --version "$VERSION"
chart="./paseo-kubepools-$VERSION.tgz"
scripts/helm-installation values.yaml standard template standard "$chart" --is-upgrade -n standard
# Only after completing the applicable shutdown checks below
scripts/helm-installation values.yaml standard upgrade standard "$chart" --reset-values -n standard
```

## Settings and saved identifiers

| Canonical input | Accepted previous input |
| --- | --- |
| Shared `poolDefaults`, `controllers.<id>.pool` | `sandbox`, `controllers.<id>.profile` |
| Direct `controller.poolDefaults`, `controller.pool`, `pools` | `controller.sandbox`, `controller.profile`, `profiles` |
| Principal allowlists and Gateway routes `pools`, route `pool` | `profiles`, `profile` |
| Pool setting `poolChange` | `profileChange` |
| Plugin `requirePool`, execution and workspace `pool`, setup `pools` | `requireSandboxProfile`, `profile`, `profiles` |
| Launcher `--pool` | `--profile` |

Prefer the canonical spelling. During migration, both spellings may be present if the values match. Lists must have the same entries in the same order. Conflicting values stop validation.

**Preserve field order for direct controller JSON.** The controller computes execution and settings revisions from ordered pool definitions. Copy each original definition from `profiles` into `pools` with the same field order at every level. Rename `profileChange` in place or put `poolChange` immediately beside it during the transition. A dual input that would change either revision is refused. When removing the old keys, retain the original order in the canonical definition. For a direct switch from legacy-only to canonical-only, the reader has no previous definition to compare. Reordering even `image` and `worktree` can cause a matching workspace to be replaced on next launch.

Helm renders maps in a consistent order, so reordered matching YAML aliases are accepted. Compare the rendered pool JSON with the installed configuration before rollout, especially when moving from hand-written JSON to Helm. Upgrade the reader before writing new keys. Retain the old values and matching binaries for rollback. Existing Kubernetes security profiles keep their original names.

The installed plugin ID `kubernetes-sandbox`, npm package `paseo-sandboxes`, metadata key `kubernetes-sandbox.execution`, screen and RPC IDs, reservation files, Git admin directories, credential paths, signed enrollment format and telemetry fields remain stable. The existing website DNS name, historical URLs, HTTP paths, headers, response keys, event reasons and Pod annotation names are compatibility contracts. They do not determine the sidebar label.

## Change controller identity safely

1. **Freeze submissions and reconciliation.** Inspect the actual installation again just before switching. Include pending launches, direct clients, parked and warm assignments, Jobs, replacements, session bindings, route records and retained claims. Verify both inventories and backups. If anything is unknown, stop. For a populated installation stop the Gateway and all relevant writers. Let existing work finish or park eligible workspaces explicitly. Never delete or recreate a workspace to change its name.
2. **Preserve unrelated state.** In shared values, pin the existing Gateway with root `serviceName` (direct `gateway.serviceName`). Keep its client identity, namespace, TLS trust and state claim unchanged. The old default was `<release>-sandbox-gateway`. Pin an existing backend temporarily with `controllers.<id>.serviceName` or direct `controller.serviceName`. This also preserves its UID, owner, Lease, DNS and digest input. A distinct `deploymentName` affects ReplicaSet checks, events and selectors. Stop the previous Deployment first, including when GitOps pruning is disabled. Never run writers under two Leases.
3. **Stage the new identity.** Verify zero old replicas, Pod writers, active holders, drain records and outstanding operations. Set the backend's `suspended: true`, remove temporary name overrides and review the render. The default uses up to 47 prefix characters plus `-pool-controller`. Reject collisions before applying. Keep the prior Service for verification and rollback until transfer completes. With Helm, stage the destination Service separately if the upgrade would prune the source. Preserve existing mounts selections under the new ConfigMap name. Check Service UID, DNS, selector, ServiceAccount, RoleBinding, Lease, issuer, Secret and serving SAN against the exact route. Verify TLS using the Gateway trust chain before reopening. Update admission first, keeping the guards for both prefixes through rollback. The managed-by value for new Pods is `paseo-pool-controller`. The two admission policy and binding names depend only on namespace and release name.
4. **For a verified empty backend** with no durable obligations or previous owner receipt, a clean installation can replace the stopped backend. Recheck emptiness at the switch. Inspect every `parking-<name>` record in the controller session store, outside the mounted session directories. Records in `parking`, `restoring` or `running` state and records referencing only Jobs can still bind the previous Service UID. Parked status is derived. A text search for “parked” or an empty Pod list cannot prove emptiness. If any association is unresolved, stop without removing or rewriting records. Preserve all unrelated releases, identities, worktrees, shared storage, claims and Gateway routes. Do not remove persistent data. A recreated Service always has a new UID, even on rollback.
5. **For retained workspaces** follow the offline transfer below. Set `requireOwner: true` on the destination. Do not start it against missing state. Stop on unsupported enrollment, a live or unverified writer, an in-flight transition, a missing route or a changed claim. No automatic ownership adoption is attempted.
6. **Start one controller** by clearing `suspended`. Verify its single Lease holder, new Service owner references and TLS connectivity. Switch the Gateway backend URL last. Check the original workspace IDs, parked history and session contents before enabling submissions. Explicitly requeue only workspaces meant to resume. Withdraw obsolete controller resources only after verifying their individual UIDs and dependents.

For subsequent upgrades, keep the same Services, claims, routes and Leases. Both components default to `rollingUpdate.enabled: true` and `rollingUpdate.bootstrap: false` with `maxSurge: 1` and `maxUnavailable: 0`.

## Offline transfer for retained state

Build `go build -o migrate-pool ./cmd/migrate-pool`. Keep both volumes offline and exclusively held throughout. Use the two storage identities from the chart for the multiple steps below. The Gateway user (UID 1000) alone reads and replaces its private mode 0600 route files. The controller user (UID 10001) alone accesses the mode 2700 session data directory. A shared GID does not grant this access. Never change ownership or loosen permissions. Stop before applying if the layout or user differs. The tool reads a reviewed JSON inventory on stdin. It has no cluster access. Operators must verify the live identities, TLS, stop evidence and absence of competing writers separately. Never include tokens, keys or credentials. Use the same binary and frozen inputs throughout.

- Set `Namespace`, `Backend`, `SessionClaim`, the pinned `PodRevision`, and `Selections` from the saved optional mount selections (an empty object when unused).
- Set `From` and `To` to objects containing the observed Service `Name`, `UID`, `Origin` (HTTPS service.namespace.svc, optionally port 443), `LegacyLabels` (true only for a source that wrote the historical managed-by label, always false on the destination) and ordered `Pools` definitions from each rendered controller config. Preserve field order. Pin the same runtime revision for this operation. Only the exact HTTPS Service host and generated Git ConfigMap reference can change. Review both execution and settings revision pairs.
- `Claims` maps each retained claim name to the original `UID` and `Volume`. `Inventory` is an array of observed PVCs projected to `Metadata` (Name, UID, ownerReferences, deletionTimestamp), `Spec.VolumeName` and `Status.Phase`. Verify a distinct UID and bound volume for every distinct PVC. Repeated mounts of a claim share one pin. Compare the mounted backing volumes independently. Never patch historical owner annotations or old Pod owner references.
- Supply explicit empty arrays for `ActiveWriters`, `ActiveLeases`, `Pods` and `Jobs` after verification. Include every retained direct route as a `Direct` array of `Principal` and logical `Workspace` pairs. Gateway records come from a fresh export of the correct mounted route store, including when empty. Unsupported or incomplete state must remain stopped on the original release.

Keep the inventory and exports private. Use an existing secure offline channel to deliver each export byte-for-byte to a **new controller-owned file with mode 0600** outside both stores. Verify the copy against the original. The export contains principal and routing data for the selected backend. Only a digest of other backends is included. The controller cannot check the freshness of an offline copy. Re-export from the stopped Gateway volume immediately before each attempt and keep exclusive access to both stores through final verification. Reuse the verified `before.json` for the controller dry run and apply only within that uninterrupted attempt. After any interruption, obtain a fresh export and verify a new copy before recovery. The Gateway command cannot inspect the session interlock. Always confirm the controller step first, including on recovery.

```sh
# Gateway user, private directory, new output file
umask 077
./migrate-pool -routes "$ROUTES" < inventory.json > before.json

# Controller user, after receiving the verified copy
./migrate-pool -sessions "$DATA" -gid "$GID" -route-export before.json < inventory.json
# Review the counts, both revision pairs, Digest and RouteDigest before applying.
./migrate-pool -sessions "$DATA" -gid "$GID" -route-export before.json -apply "$DIGEST" < inventory.json
```

If `AwaitingRoutes` is true on apply, **keep all writers stopped**. The session interlock is durable and ownership has not moved yet. Use `RouteDigest` only after that interlock is confirmed. If `AwaitingRoutes` is false on a successful apply, proceed directly to verification.

```sh
# Gateway user, using the same reviewed inventory
umask 077
./migrate-pool -routes "$ROUTES" -apply "$ROUTE_DIGEST" < inventory.json > after.json

# Controller user, after receiving the new verified readback
./migrate-pool -sessions "$DATA" -gid "$GID" -route-export after.json -apply "$DIGEST" < inventory.json
```

The Gateway verifies ownership, permissions and the complete route inventory, changes only the reviewed backend origins, syncs and reads back the result. The controller checks both rendered storage layouts, parked Pod shapes, claim pins, complete journals and session inodes. It appends an ownership record, stores the destination UID and original per-route keys, then checks the result against the approved digest before unlocking. Even when no routes changed, confirm `AwaitingRoutes` is false, independently re-export the actual Gateway files and compare with the last export used by the controller (the initial export if no routes changed). Confirm the destination receipt, original claim and data before starting any writer.

The transfer keeps physical directories intact. Retained `sbx-` keys display as `workspace-` with the same 32 lowercase hex digits. New instances use `workspace-`. A warm Pod receives one independent assignment on controller update. Its original physical name still locates its slot and dependent resources.

**Interruption.** Keep both writers and the Gateway stopped. Never remove `pool-transition` manually. First export fresh Gateway state without applying anything. Run the controller step with that verified copy and the original approved digest. Only if it reports `AwaitingRoutes` and confirms the interlock may the Gateway user repeat the route write with the original route digest. Deliver fresh readback and repeat the controller step to finish. If the owner rename already succeeded, retry only verifies the committed target, re-syncs and clears a matching marker. It refuses to repair divergent state. Reconcile any mismatch against the reviewed backups before proceeding.

**Verification limits.** Offline tests ran the Gateway CLI at UID 1000, confirmed that the session CLI refused that UID and exercised controller recovery with synthetic storage. They did not run the session CLI successfully as UID 10001 or verify real file delivery between the two users. Validate the actual mounts and secure delivery between both identities before a retained-state cutover. A successful empty installation does not exercise this procedure.

**Rollback.** After a completed transfer, stop all writers again. Use the same dual-prefix controller binary with the previous Service identity. Build a reverse inventory from the actual current and restored UIDs, DNS, TLS and rendered settings. Set `LegacyLabels: false` on **both** endpoints if the current controller wrote the receipt. A straight swap that would make `To.LegacyLabels` true is rejected. `legacyWorkspaceNames: true` controls new name prefixes only. It cannot change the managed-by label or make a historical binary enforce the receipt. Repeat the dry run and staged transfer with new approvals. Verify route readback and parked requeue eligibility before reopening. A blind Helm rollback cannot undo state transfers. Never restore stale snapshots over new work.

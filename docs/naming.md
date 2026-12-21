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

Choose one spelling per field. Mixing both is rejected even if the two values agree. Upgrade the reader before writing new keys. Retain the old values and matching binaries for rollback. Existing Kubernetes security profiles keep their original names.

The installed plugin ID `kubernetes-sandbox`, npm package `paseo-sandboxes`, metadata key `kubernetes-sandbox.execution`, screen and RPC IDs, reservation files, Git admin directories, credential paths, signed enrollment format and telemetry fields remain stable. The existing website DNS name, historical URLs, HTTP paths, headers, response keys, event reasons and Pod annotation names are compatibility contracts. They do not determine the sidebar label.

## Change controller identity safely

1. **Freeze submissions and reconciliation.** Inspect the actual installation again just before switching. Include pending launches, direct clients, parked and warm assignments, Jobs, replacements, session bindings, route records and retained claims. Verify both inventories and backups. If anything is unknown, stop. For a populated installation stop the Gateway and all relevant writers. Let existing work finish or park eligible workspaces explicitly. Never delete or recreate a workspace to change its name.
2. **Preserve unrelated state.** In shared values, pin the existing Gateway with root `serviceName` (direct `gateway.serviceName`). Keep its client identity, namespace, TLS trust and state claim unchanged. The old default was `<release>-sandbox-gateway`. Pin an existing backend temporarily with `controllers.<id>.serviceName` or direct `controller.serviceName`. This also preserves its UID, owner, Lease, DNS and digest input. A distinct `deploymentName` affects ReplicaSet checks, events and selectors. Stop the previous Deployment first, including when GitOps pruning is disabled. Never run writers under two Leases.
3. **Stage the new identity.** Verify zero old replicas, Pod writers, active holders, drain records and outstanding operations. Set the backend's `suspended: true`, remove temporary name overrides and review the render. The default uses up to 47 prefix characters plus `-pool-controller`. Reject collisions before applying. Keep the prior Service for verification and rollback until transfer completes. With Helm, stage the destination Service separately if the upgrade would prune the source. Preserve existing mounts selections under the new ConfigMap name. Check Service UID, DNS, selector, ServiceAccount, RoleBinding, Lease, issuer, Secret and serving SAN against the exact route. Verify TLS using the Gateway trust chain before reopening. Update admission first, keeping the guards for both prefixes through rollback. The managed-by value for new Pods is `paseo-pool-controller`. The two admission policy and binding names depend only on namespace and release name.
4. **For a verified empty backend** with no durable obligations or previous owner receipt, a clean installation can replace the stopped backend. Recheck emptiness at the switch. Preserve all unrelated releases, identities, worktrees, shared storage, claims and Gateway routes. Do not remove persistent data. A recreated Service always has a new UID, even on rollback.
5. **For retained workspaces** follow the offline transfer below. Set `requireOwner: true` on the destination. Do not start it against missing state. Stop on unsupported enrollment, a live or unverified writer, an in-flight transition, a missing route or a changed claim. No automatic ownership adoption is attempted.
6. **Start one controller** by clearing `suspended`. Verify its single Lease holder, new Service owner references and TLS connectivity. Switch the Gateway backend URL last. Check the original workspace IDs, parked history and session contents before enabling submissions. Explicitly requeue only workspaces meant to resume. Withdraw obsolete controller resources only after verifying their individual UIDs and dependents.

## Offline transfer for retained state

Build `go build -o migrate-pool ./cmd/migrate-pool`. Run with exclusive access to both offline volumes as the controller storage user. The tool reads a reviewed JSON inventory on stdin. It has no cluster access. Operators must verify the live identities, TLS, stop evidence and absence of competing writers separately. Never include tokens, keys or credentials. Use the same binary and frozen inputs throughout.

- Set `Namespace`, `Backend`, `SessionClaim`, the pinned `PodRevision`, and `Selections` from the saved optional mount selections (an empty object when unused).
- Set `From` and `To` to objects containing the observed Service `Name`, `UID`, `Origin` (HTTPS service.namespace.svc, optionally port 443), `LegacyLabels` (true for the original managed-by label) and ordered `Pools` definitions from each rendered controller config. Preserve field order. Pin the same runtime revision for this operation. Only the exact HTTPS Service host and generated Git ConfigMap reference can change. Review both execution and settings revision pairs.
- `Claims` maps each retained claim name to the original `UID` and `Volume`. `Inventory` is an array of observed PVCs projected to `Metadata` (Name, UID, ownerReferences, deletionTimestamp), `Spec.VolumeName` and `Status.Phase`. Compare the mounted backing volumes independently. Never patch historical owner annotations or old Pod owner references.
- Supply explicit empty arrays for `ActiveWriters`, `ActiveLeases`, `Pods` and `Jobs` after verification. Include every retained direct route as a `Direct` array of `Principal` and logical `Workspace` pairs. Gateway routes come from the mounted route store. Unsupported or incomplete state must remain stopped on the original release.

```sh
./migrate-pool -sessions "$DATA" -routes "$ROUTES" -gid "$GID" < inventory.json
# After checking both revision pairs, counts and digest, with writers still stopped
./migrate-pool -sessions "$DATA" -routes "$ROUTES" -gid "$GID" -apply "$DIGEST" < inventory.json
```

The transfer checks parked Pod shapes, claim pins and session inodes, appends the changed ownership record, updates route origins and stores a destination UID receipt with the original per-route digests. It never rewrites physical directories. Retained `sbx-` keys display as `workspace-` with the same 32 lowercase hex digits. New instances use `workspace-`. A warm Pod receives one independent assignment on controller update. Its original physical name still locates its slot and dependent resources.

**Rollback.** Keep both writers and the Gateway stopped. An interrupted transfer leaves a startup interlock. Reconcile the saved inventory and backups before retrying the same plan. After a completed transfer, reverse the endpoints using the actual destination UID, repeat all checks and verify the restored routes and receipts. Keep a dual-prefix reader while any new-format identities exist. For a planned rollback to a single-prefix release, use `legacyWorkspaceNames: true` before admitting work and verify the entire inventory is readable by that release. A blind Helm rollback cannot undo state transfers. Never restore stale snapshots over new work.

# Upgrading to KubePools

**Unreleased source changes.** This guide covers the canonical-only controller, Gateway, chart and plugin. For the last release that supports both spellings, follow the [v0.9.33 guide](https://github.com/lerenn/paseo-kubepools/blob/v0.9.33/docs/naming.md). Complete any pending transfer with the binaries and plan that started it before switching versions.

A new installation uses empty session and route stores. An existing installation can roll forward in place only if its assignments, configuration and stored keys are already canonical. If a volume still contains `sbx-` keys or a writer uses the former labels or names, keep the installation on its matching release. This release cannot rename those objects, import their histories or transfer ownership across namespaces.

A pool defines how to provision workspaces. A warm workspace is a ready, unassigned instance in that pool. Its physical Pod name and session slot can differ from the assignment key. A Paseo workspace ID is a separate, opaque ID.

## Select the chart

| Release | OCI path under `oci://ghcr.io/lerenn/paseo-kubepools/charts/` | GitHub asset |
| --- | --- | --- |
| [v0.9.32](https://github.com/lerenn/paseo-kubepools/releases/tag/v0.9.32) | `paseo-sandbox-controller` | [paseo-sandbox-controller-0.9.32.tgz](https://github.com/lerenn/paseo-kubepools/releases/download/v0.9.32/paseo-sandbox-controller-0.9.32.tgz) |
| v0.9.33 onward | `paseo-kubepools` | `paseo-kubepools-<version>.tgz` |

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

| Required input | Removed input |
| --- | --- |
| Shared `poolDefaults`, `controllers.<id>.pool` | `sandbox`, `controllers.<id>.profile` |
| Direct `controller.poolDefaults`, `controller.pool`, `pools` | `controller.sandbox`, `controller.profile`, `profiles` |
| Principal allowlists and Gateway routes `pools`, route `pool` | `profiles`, `profile` |
| Pool setting `poolChange` | `profileChange` |
| Plugin `requirePool`, execution and workspace `pool`, setup `pools` | `requireSandboxProfile`, `profile`, `profiles` |
| Launcher `--pool` | `--profile` |

Remove the previous spellings even when both values agree. Omit `legacyWorkspaceNames` and `retainLegacyServingTLS` entirely, including values set to false. Supply the intended serving Secret with `controller.tlsSecretName` when managing TLS externally. Review saved launcher commands and regenerate those using `--profile`.

**Before upgrading the plugin**, pause assignment changes and use a version that can still read both formats. Back up the settings and workspace metadata. Convert each saved execution choice through the supported Paseo workspace metadata API with existing authorization and exclusive access. Change only `profile` to `pool` inside `kubernetes-sandbox.execution`. Keep the logical workspace ID, connection, exact pool ID, privilege, local overrides and unrelated metadata. Check each record and its effective execution target before and after the write. Stop on unknown assignments, conflicts, interrupted responses or pending operations. Keep already canonical entries unchanged.

**Preserve field order for direct controller JSON.** Copy each definition from `profiles` to `pools` with the same field order at every level. Rename `profileChange` to `poolChange` in place. Compare rendered pool JSON and both settings and execution revisions before rollout. Even swapping `image` and `worktree` can trigger replacement on next launch. Kubernetes security profiles keep their original names.

### Reinstall the plugin as kubepools

Paseo uses the installed plugin ID and settings ID to locate host settings. Updating the old installation in place keeps its old ID. When upgrading from `kubernetes-sandbox`, reinstall once with the default ID `kubepools`. Keep the old plugin disabled until you have verified the new installation. Never run both at once.

1. Pause launches and settings changes. Back up the entire old settings directory outside `plugin-settings`. Record whether the plugin is required. If required, use `paseo plugin unrequire kubernetes-sandbox` during the maintenance window. Run `paseo plugin disable kubernetes-sandbox`.
2. On the daemon host, copy the saved settings before installing. The following commands stop if the destination directory already exists. In that case, review the existing configuration before proceeding.

   ```sh
   (
     set -eu
     settings="${PASEO_HOME:-$HOME/.paseo}/plugin-settings"
     old="$settings/kubernetes-sandbox/sandbox.json"
     new="$settings/kubepools/config.json"
     test -f "$old"
     mkdir -m 700 "$settings/kubepools"
     install -m 600 "$old" "$new"
     cmp "$old" "$new"
   )
   ```

3. After the copy succeeds, [install the new plugin](setup.md#paseo-user-setup) using a revision with the new ID. Check `paseo plugin ls kubepools --json`, the Gateway connection, pool requirements and existing workspace routes. Restore required status with `paseo plugin require kubepools` if applicable. Update RPC clients to target `kubepools` and use `settings.config.*` for settings calls.
4. Only after verification, remove the disabled installation with `paseo plugin remove kubernetes-sandbox`. **Removal deletes its settings directory, including backups inside it.** To roll back before removal, disable the new plugin before re-enabling the old one and restore its previous required status.

The npm package `paseo-sandboxes`, metadata key `kubernetes-sandbox.execution`, screen ID, reservation files, Git admin directories, credential paths, signed enrollment format and telemetry fields remain stable. Historical URLs, HTTP paths, headers, response keys, event reasons and Pod annotation names are compatibility contracts. They do not determine the sidebar label.

## Choose the storage and rollout path

For routine upgrades keep the same Services, claims, routes and Leases. Both components default to `rollingUpdate.enabled: true` and `rollingUpdate.bootstrap: false` with `maxSurge: 1` and `maxUnavailable: 0`. Verify a single Ready leader and endpoint for each Service. Roll back with the previous matching chart, image and settings while the same canonical storage and identities remain compatible.

For an identity change or a separate fresh installation, use a maintenance window.

1. **Freeze submissions and reconciliation.** Inspect the actual installation again just before switching. Include pending launches, direct clients, parked and warm assignments, Jobs, replacements, session bindings, route records and retained claims. Verify both inventories and backups. If anything is unknown, stop. For a populated installation stop the Gateway and all relevant writers. Let existing work finish or park eligible workspaces explicitly. Never delete or recreate a workspace to change its name.
2. **Preserve unrelated state.** Keep shared home, worktrees, credentials, registrations and unrelated storage intact. Record the Service UIDs, claims, backing volumes and reclaim policies. Verify the actual mount and subpath boundaries. Never reuse a previous writer's populated volumes for a fresh installation. A change of namespace needs independent empty session and route storage.
3. **Stage the new identity.** Verify zero old replicas, Pod writers, active holders, drain records and outstanding operations, including when GitOps pruning is disabled. Never run writers under two Leases. Keep the backend suspended while staging. Defaults are `<release>-pool-controller` and `<release>-kubepools-gateway`. Check for truncation collisions. Verify Service UID, DNS, selector, ServiceAccount, RoleBinding, Lease, issuer, Secret and serving SAN against the exact route. Verify TLS using the Gateway trust chain. Stage admission before accepting workloads. New Pods have managed-by `paseo-pool-controller`.
4. **For a verified empty backend** with no durable obligations or previous owner receipt, a clean installation can replace the stopped backend. Recheck emptiness at the switch. Inspect every `parking-<name>` record in the controller session store, outside the mounted session directories. Records in `parking`, `restoring` or `running` state and records referencing only Jobs can still bind the previous Service UID. Parked status is derived. A text search for “parked” or an empty Pod list cannot prove emptiness. If any association is unresolved, stop without removing or rewriting records. Preserve all unrelated releases, identities, worktrees, shared storage, claims and Gateway routes. Do not remove persistent data. A recreated Service always has a new UID, even on rollback.
5. **For retained canonical workspaces in the same namespace** use the offline transfer below only for a supported change of controller identity. Set `requireOwner: true` on the destination. Do not start it against missing state. Stop on unsupported enrollment, a live or unverified writer, an in-flight transition, a missing route or a changed claim. No automatic ownership adoption is attempted.
6. **Start one controller** by clearing `suspended`. Verify its single Lease holder, new Service owner references and TLS connectivity. Switch the Gateway backend URL last. Check the original workspace IDs, parked history and session contents before enabling submissions. Explicitly requeue only workspaces meant to resume. Withdraw obsolete controller resources only after verifying their individual UIDs and dependents.

## Offline transfer for retained canonical state

This procedure requires canonical workspace keys and the current managed-by label at both endpoints. It does not apply to a fresh installation. Use the same namespace and storage throughout. Keep the old Service available for identity verification until transfer completes. Stage the destination Service separately if an upgrade would prune the source. Preserve existing mount selections.

Build `go build -o migrate-pool ./cmd/migrate-pool`. Keep both volumes offline and exclusively held throughout. Use the two storage identities from the chart for the multiple steps below. The Gateway user (UID 1000) alone reads and replaces its private mode 0600 route files. The controller user (UID 10001) alone accesses the mode 2700 session data directory. A shared GID does not grant this access. Never change ownership or loosen permissions. Stop before applying if the layout or user differs. The tool reads a reviewed JSON inventory on stdin. It has no cluster access. Operators must verify the live identities, TLS, stop evidence and absence of competing writers separately. Never include tokens, keys or credentials. Use the same binary and frozen inputs throughout.

- Set `Namespace`, `Backend`, `SessionClaim`, the pinned `PodRevision`, and `Selections` from the saved optional mount selections (an empty object when unused).
- Set `From` and `To` to objects containing the observed Service `Name`, `UID`, `Origin` (HTTPS service.namespace.svc, optionally port 443) and ordered `Pools` definitions from each rendered controller config. Preserve field order. Pin the same runtime revision for this operation. Only the exact HTTPS Service host and generated Git ConfigMap reference can change. Review both execution and settings revision pairs.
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

The transfer keeps physical directories intact. Each Pod name and assignment must be `workspace-` followed by 32 lowercase hex digits. A warm Pod receives one independent assignment on controller update. Its original physical name still locates its slot and dependent resources.

**Interruption.** Keep both writers and the Gateway stopped. Never remove `pool-transition` manually. First export fresh Gateway state without applying anything. Run the controller step with that verified copy and the original approved digest. Only if it reports `AwaitingRoutes` and confirms the interlock may the Gateway user repeat the route write with the original route digest. Deliver fresh readback and repeat the controller step to finish. If the owner rename already succeeded, retry only verifies the committed target, re-syncs and clears a matching marker. It refuses to repair divergent state. Reconcile any mismatch against the reviewed backups before proceeding.

**Verification limits.** Offline tests ran the Gateway CLI at UID 1000, confirmed that the session CLI refused that UID and exercised controller recovery with synthetic storage. They did not run the session CLI successfully as UID 10001 or verify real file delivery between the two users. Validate the actual mounts and secure delivery between both identities before a retained-state cutover. A successful empty installation does not exercise this procedure.

**Rollback.** After a completed transfer, stop all writers again. Use the same receipt-aware controller binary with the previous canonical Service identity. Build a reverse inventory from the actual current and restored UIDs, DNS, TLS and rendered settings. Repeat the dry run and staged transfer with new approvals. Verify route readback and parked requeue eligibility before reopening. A blind Helm rollback cannot undo state transfers. Never restore stale snapshots over new work.

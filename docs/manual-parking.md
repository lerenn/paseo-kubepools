# Manual parking

Every KubePools workspace supports manual parking through the Gateway, including workspaces launched from warm capacity. There is no enrollment list or enable switch. Park and Requeue each require an explicit request. An idle workspace stays subject to its existing idle policy.

## Requirements

The Gateway and all controllers must use Lease leadership. The Gateway requires a persistent route store. Each controller requires durable session storage and Gateway-only access. The controller needs namespaced `get` on each named retained PVC, including worktree and session claims. Keep permissions scoped to those names. Unsupported storage or missing ownership evidence blocks Park.

The Gateway derives `X-Paseo-Parking-Target` from the authenticated principal, workspace and authorized saved route on workspace PUT. It ignores caller-supplied targets. Warm inventory carries no target. The controller checks the actual Pod and retained claim identities before binding launch evidence. A claimed warm Pod keeps its physical identity. Requeue uses the logical workspace slot and the same retained session, with the appropriate Git administration paths for that slot.

When the controller can capture launch evidence at Pod creation, it sets `paseo.dev/parking-launch` to a lowercase 64-character SHA-256 digest of the pre-stamp Pod and retained claim UID mapping. Admission checks the format if present. Updates must preserve both its presence and value, including absence on older Pods. Never add a stamp at claim time or copy one into the restore shape. A digest alone, a Job record or a Ready Pod cannot establish Park permission.

### Restartable cache workers

A configured restartable init container can participate in parking when it runs unprivileged with a non-root identity and a read-only root filesystem. It must mount only one empty generic ephemeral claim. The controller checks the rendered worker definition and mount against the Pod, rejects clone sources, selectors and prebound volumes, and requires kubelet termination evidence before retiring the writer. Existing session admission still prohibits generic ephemeral volumes by default. Check the target cluster’s admission policy before enabling this layout.

Grant the controller only namespaced `get` on each exact generated claim name (`<physical-pod>-<volume>`) through a separate Role and RoleBinding. A warm workspace also needs the logical destination claim name. Kubernetes RBAC cannot express a name prefix. Never omit or empty `resourceNames`, or grant list, watch, create, update or delete. Keep the grant in place until the controller verifies absence after parking and completes requeue. A forbidden response never counts as absence.

The controller verifies the sole Pod owner, UID, binding and separation from retained storage. A changed claim or volume invalidates the observation. The cache contents disappear on park. Requeue waits for the old Pod and ephemeral PVC to disappear, then uses a new cache with the original retained session.

Upgrading the controller preserves the existing launch format. Earlier controllers could stamp a workspace with a restartable init but omit its journal. In that case preserve the original pool, relay, Pod revision, assignment and claims and wait for an independently authorized, verified workspace PUT. A status read cannot create the receipt. Never fabricate evidence or restart a workspace to obtain it.

### Ordinary recreation and optional mounts

Stop and idle retirement preserve the launch record. Before creating a replacement or assigning a standby, the controller verifies the unbound session inode and the retained PVC UIDs and bound volumes. It checks again before binding the session. A pending claim may acquire its first binding once. The controller saves that volume on the existing receipt before provisioning, binding a recovered writer or completing a replacement handoff. If proof is missing or different, preserve the directory, binding, journal and any replacement handoff for reconciliation. Never initialize another session to recover a pinned workspace.

If an ordinary launch leaves a new Pod without a matching receipt for an already pinned session, preserve it for reconciliation. A healthy candidate can complete a verified workspace PUT after the original storage evidence is restored. A targetless PUT can finish the move but cannot replace the launch receipt. Until the verified PUT succeeds, the previous receipt cannot authorize use, deletion or cleanup of the new Pod. Failed candidates remain held.

An approved mount edit applies at the next ordinary creation. A running Pod keeps its original mounts through Stop and finalizer cleanup. For enabled options the controller records ordered approval digests in the existing launch request map. Client input cannot set this evidence. The original options must still be approved and reproduce the recorded Pod shape. A legacy record can use a dedicated claim and exact shape. When options share a claim and the original selection cannot be verified, the editor refuses the change before saving it.

Park, Requeue and offline transfer require the exact current selection and original shape. Interrupted Park cleanup checks that selection and the retained claim identities again before moving storage or releasing the finalizer. Restore the original selection before parking a running Pod after a mount edit, or use ordinary Stop and launch to adopt the new selection. Finish an in-flight operation and requeue parked workspaces before changing their required selection. Preserve the approved definitions and all previously mounted claims through the transition.

## Upgrade and rollback

1. Preserve route and session stores, Service identities, claim UIDs, pool settings, image pins and worktree paths. Check the named claim reads and admission rules before changing writers. Keep the old valid Gateway policy available to existing readers. New installation values must omit `controller.manualParking`, backend `manualParking` and principal `manualParking` entries. Remove `MANUAL_PARKING` and external parking backend configuration.
2. Upgrade controllers first. Pause new mutations, drain old writers and establish exclusive leadership. Exclude old controllers and transfer tools, including restarts, before allowing a new-format write. Older Gateway launches without the target header remain compatible, but cannot bind new parking evidence.
3. Upgrade the Gateway image against the retained valid policy first. The new reader validates old principal maps and discards them. Invalid entries stop startup. The old Gateway reads its configuration on startup, so exclude old replicas and restarts before removing the obsolete entries from shared configuration and updating its checksum. Verify new leadership, route continuity and both ordinary and privileged assignments.
4. Upgrade the plugin last. Check current status before any action. Keep older running workspaces intact. If launch proof is confirmed missing, wait for the next independently requested normal launch through upgraded peers. Never force a stop, delete a Pod, run a command or relaunch just to obtain evidence.

### Preserve the workspace release

A fresh installation can use the chart defaults. For a controller-only upgrade, record three exact strings per backend from the verified prior deployment. Use `controller.workspaceRelease` on a direct backend release or `controllers.<id>.workspaceRelease` in shared values.

| Field | Verified prior input |
| --- | --- |
| `appVersion` | Exact chart AppVersion, including any prefix |
| `image` | Resolved release image used to derive the workspace Pod revision |
| `relayImage` | Effective MCP relay image for this backend, including its original lowercase SHA-256 digest |

Check the supplied object **before** Helm combines the values. Require all three fields for every retained backend. Reject missing, unknown, null or partial inputs. Helm can turn a null object into omitted values. An old tag-only relay cannot be preserved by substituting a digest. Hold that upgrade.

Render the candidate and the recovery configuration first. Compare the Pod revision (SHA-256 of `appVersion:image`) and the exact ordered pool JSON against the prior deployment, including the relay, explicit zeros such as `warmPoolCount: 0`, and all overlays. Preserve the workload API, settings and execution revisions, Service UID, storage and canonical Pod shape. Check each admission policy against its own effective relay. Controller and bootstrap images follow the new deployment. Never patch a Pod annotation or substitute a revision to make a comparison pass.

An incompatible assignment stays in place. During a controller drain, a launch can return a retryable 503. After drain, an incompatible launch returns 409. Restore the exact verified inputs before using the workspace. A parked workspace stays parked while its restore inputs differ. Unassigned standby rotation is independent.

### Reader compatibility

Before any rollback, inventory routes, writers, retained sessions, running launch records, claimed warm workspaces, partial operations, Jobs and parked workspaces. A launch without Jobs or parking history can already leave a record that older controllers reject. Stop does not remove that obligation.

A Ready receipt binds a Requeue operation ID to its exact writer UID. Only an authorized mutation can persist that evidence. Older readers can silently drop it on a later write, and older transfer tools can reject the record. Keep compatible controller and transfer versions in place once these records exist. A rollback to old binaries requires proof that every retained record, route and launch remains readable and recoverable. A successful pre-write rollback cannot establish this after new writes. Preserve journals intact.

## API

Use authenticated API 2 JSON POSTs to `/v1/gateway/parking/status`, `/v1/gateway/parking/park` and `/v1/gateway/parking/requeue`. Query status with the exact logical `workspaceId` from launch. Supply the original JSON string, including any slashes or Unicode characters. Do not URL-encode, decode or normalize it. The limit is 200 UTF-16 code units with no NUL or unpaired surrogate. Operation IDs retain their separate restricted grammar. For each action, supply a new `operationId` and the current `expectedRevision`. Check the action flags first. If the result is uncertain, query status with the original operation ID. Never resubmit an ambiguous operation. The restoration acknowledgment reports `restoring`. Wait for status to report `running` before using the workspace. If leadership changes during restoration, keep the same operation ID and session while the result is unresolved. A later ordinary launch cannot prove an earlier Requeue reached Ready. An unproven historical operation returns `operation_unknown`. Preserve the workspace and investigate before taking further action.

## Management client

Upgrade the Gateway before using these controls. The plugin attaches `expectedProfile` and `expectedPrivileged` to every API 2 parking request, including operation lookups. The Gateway requires both fields together, checks the exact alias and privilege against the saved route and current grants and forwards only the original request to the controller. An older Gateway rejects the extra fields. The plugin never falls back to an unconditional write. Existing API 2 callers that omit both fields retain their existing behavior.

In **KubePools → Workspaces**, select **Parking status** on the assigned workspace. Only a current status can enable **Park workspace** or **Requeue workspace**. Park stops temporary jobs and discards local files on temporary storage. Requeue restores the workspace and leaves paused jobs paused. **Check operation** looks up the original operation ID. After a completed operation, read **Parking status** again before choosing another action.

A connected Paseo management client with `daemon.manage` can invoke the same RPCs. The following functions use an existing `@getpaseo/client/node` host client and the assigned workspace ID. Call each change separately, only on explicit request. Save the operation ID before submitting.

```js
const invoke = (method, input) => client.invokePluginRpc("kubepools", method, input)
const current = () => invoke("parking.status", { workspaceId })
const check = operationId => invoke("parking.status", { workspaceId, operationId })

async function park(operationId) {
  const status = await current()
  if (!status.canPark) throw new Error("Parking unavailable")
  return invoke("parking.park", { workspaceId, operationId, expectedRevision: status.revision })
}

async function requeue(operationId) {
  const status = await current()
  if (!status.canRequeue) throw new Error("Requeue unavailable")
  return invoke("parking.requeue", { workspaceId, operationId, expectedRevision: status.revision })
}
```

Generate a fresh UUID v4 with `crypto.randomUUID()` for each requested change. On a lost Gateway reply the plugin checks the original operation once. If the caller loses its reply or sees `unknown`, use `check(operationId)` with that same ID. Never retry a write on uncertainty. The screen keeps an unresolved operation tied to the original host, workspace and assignment across tab changes. Save the ID separately before closing the client. A definite busy refusal clears the pending operation. Operation history cannot authorize a new action. Wait for `parked` after Park and `running` after Requeue.

The daemon resolves the assigned connection, pool and privilege internally. The Gateway checks the workspace route and current pool grant, including privileged assignments. Calls cannot supply a connection, destination, credentials or privilege. The same route and privilege checks apply to agent tools.

### Agent tools

A parent in an interactive KubePools workspace can manage another workspace in the same project on the same daemon. The target must have exactly one unarchived direct child. Hidden agents count. Mutations require an idle child or a closed child with a saved provider session. Pending turns, permissions, background work and outstanding replies block changes.

1. Pause dispatch, including automated prompts and other operators. Verify exclusive ownership, a durable checkpoint (in Linear for Linear-managed work), no pending writes, approvals, jobs or other users and that temporary files can be discarded. Keep dispatch paused through the transition. If exclusivity cannot be assured, stop.
2. Call `kubepools_parking_status` with `workspaceId`. If `canPark` is true, skip interruption. If an idle provider is holding the execution stream, use the hard-close procedure below. Never close an already closed child.
3. Require a fresh `canPark` or `canRequeue`. Call `kubepools_park` or `kubepools_requeue` with that `workspaceId`, the current `revision` as `expectedRevision` and a fresh UUID v4 as `operationId`. Save this ID before submitting. The tool rechecks the owner and session before submission.
4. On an uncertain result, pass the original `operationId` and `workspaceId` to `kubepools_parking_status`. Never replay a write. After completion, omit the operation ID to verify the current state. Requeue does not restart jobs.
5. After confirmed `running`, verify the same child, session and parent. Send the next authorized prompt to that UUID using `send_agent_prompt` with `notifyOnFinish: true`. This opens its saved session. Verify the fresh subscription receipt and callback. Keep the durable checkpoint if resume fails.

#### Hard-close an idle provider

Paseo can show an idle child while its provider still holds an execution stream. A running workspace with `activity_unverified` alone does not establish this cause. Independently confirm the provider is the only activity and exclude forwards, commands, jobs and rollout or storage issues. If evidence is missing, stop.

1. Call `kubepools_parking_preflight` with the full `agentId`, `workspaceId` and true attestations for `checkpointVerified`, `dispatchPaused` and `providerOnly`. This read-only tool checks the child twice around a fresh status read. The caller must verify the attestations independently.
2. Paseo exposes `kill_agent` to the caller separately. There is no atomic idle check and close. Recheck that the exact child is idle and unchanged immediately before calling `kill_agent` once with its full UUID on the same host. Stop if dispatch can race the call. Never kill processes by name, archive the agent or interrupt another workspace.
3. Require `closed` with the original provider session, parent and workspace. Verify the stream has exited. Use a new current parking observation and revision. If close is uncertain, reconcile the original child before any other action. If parking stays blocked, retain the closed child and checkpoint. Resume it only after confirming the writer is running and no transition is outstanding. Closing can finish an existing callback, so always establish a fresh one on the next prompt.

### Reading availability

The sidebar and Workspaces panel use passive Pod inventory and current parking observations. Neither poll uses the ordinary workspace status GET, which can retire a Pod. Only a fresh **Parked** observation shows the pause icon. **Parking status** checks whether an action is available now. A receipt from **Check operation** describes that operation only.

| Display | Evidence |
| --- | --- |
| No visible Pods | The assigned controller returned an empty inventory for the authorized viewer. The workspace may still have retained state. |
| No active route | The Gateway verified the assignment preconditions and pool grant, then confirmed that the assigned workspace has no saved route. Parking is unavailable until launch. This says nothing about Pod state. |
| No active Pod | The controller resolved the assignment and verified an unbound retained session without a live Pod, conflicting writer, transition or unresolved Job. This can follow idle retirement or a normal stop. The session stays on the original pool. |
| Unavailable | The plugin could not verify current state. Refresh status and check the reported cause. |

The plugin RPC accepts `{ workspaceId, availability: true }` for current `parking.status`. It negotiates `X-Paseo-Parking-Availability: 1` on the current status POST with both assignment preconditions. The Gateway negotiates details independently with the controller. Only these reads may receive `no_route` (Gateway) and `no_active_instance` (controller). Both action flags remain false. History and mutations keep their API 2 contracts.

An older Gateway can still return `not_enrolled`. Finish the upgrade and check status again. A running workspace with `activity_unverified` can have active commands, port forwards, a draining leader or unverified launch evidence. Check again once activity and rollout finish. For `authority_unavailable`, ask an administrator to verify ownership and storage if the hold persists. None of these reasons identifies a missing launch record by itself.

Route editing for ordinary inactive workspaces still requires the separate save-time route and pool checks. A parking hold cannot authorize a change. Resolve pending operations on the original assignment. Keep retained sessions there until they can be transferred safely.

## Storage

The existing pool's `podSpec.volumes` and `container.volumeMounts` determine the lifetime of each mount. For example, this fragment keeps a project directory and resets its nested cache.

```yaml
podSpec:
  volumes:
    - name: shared
      persistentVolumeClaim:
        claimName: project-data
    - name: cache
      emptyDir:
        sizeLimit: 2Gi
container:
  volumeMounts:
    - {name: shared, mountPath: /data, subPath: project}
    - {name: cache, mountPath: /data/cache}
```

- Persistent claims retain their UID, bound volume and exact subpaths. The worktree, repository and session directories keep their existing storage. The controller needs namespaced get access to these claims.
- **Park discards temporary data.** Empty directories, generic ephemeral claims, writable container layers and running processes start fresh. For generic ephemeral claims the controller must verify read access and ownership before Park, then confirm disappearance before reuse. If that proof is unavailable, keep the workspace running. Do not grant wildcard access. Projected inputs are recreated from the pool.
- Unsupported storage, raw devices, dynamic subpaths, restartable init containers or a changed mount layout prevent parking. A changed claim or pool prevents return.

The controller records transitions outside the workspace mounts on the existing session volume. It waits for the writer to terminate, the Pod to disappear and the session directory to become unbound. An unsuccessful create keeps the original session data and blocks automatic recovery. Requeue never dispatches a paused command.

## Optional temporary Jobs

Omit the controller's top-level `workloadAPI` to leave the extra listener disabled. Administrators can enable a dedicated TLS port on the controller for fixed, Pod-owned tasks. Keep it separate from the Gateway listener. The example uses a synthetic digest. Pin the actual worker image and apply your workload admission policy.

```yaml
workloadAPI:
  port: 9443
  audience: tasks
  serviceAccount: member
  path: /v1/tasks
  stream: attach
  sizeHeader: X-Input-Size
  maxSize: 1048576
  maxBodyBytes: 2097152
  pools:
    standard:
      namePrefix: task-
      ownerLabel: example.org/parent
      ttlSecondsAfterFinished: 120
      nodeSelector: {kubernetes.io/os: linux}
      container:
        name: renderer
        image: example.org/render@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
        command: [/render]
        args: [wait, "${id}"]
        securityContext:
          privileged: false
          allowPrivilegeEscalation: false
        volumeMounts: [{name: scratch, mountPath: /scratch}]
      volumes: [{name: scratch, emptyDir: {}}]
      inputCommand: [/render, read, "${id}", "${size}"]
      streamCommand: [/render, attach]
```

Expose the port on the existing Service. Configure a Pod-bound projected token with the dedicated audience and mount it read-only in the requesting container. Use the existing controller certificate's trusted name and CA. The controller verifies the audience, namespace, service account, Pod name and UID using TokenReview. Configure client settings in the pool's literal environment. The controller filters conflicting start-frame environment entries for workspace commands.

The requesting Pod selects its pool. For `<path>/<id>`, PUT streams opaque input to the worker and returns the Job name after successful transfer. The positive decimal size header and actual body length have independent limits. GET reports a live Job. DELETE requests its removal. POST to `<path>/<id>/<stream>` connects raw input and output to the fixed worker command. Identifiers start with an alphanumeric character and may contain letters, digits, underscores and hyphens up to 63 characters. The controller substitutes whole argument tokens only. Clients cannot supply a manifest, image or command.

The optional listener requires TokenReview create, namespaced Job get/create/delete, Pod get/list and Pod exec. This change grants no permissions. The controller journals each name before submission and pins the returned UID. Park fences new starts, interrupts transfers and requests foreground deletion by UID. Job absence and an independent paginated Pod inventory must both confirm cleanup. Unconfirmed submission, conflicting ownership or incomplete cleanup blocks release. Explicit Requeue creates a fresh Pod without restarting those Jobs.

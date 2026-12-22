# Manual parking

Parking is off by default. It requires the existing Gateway, controller leadership, Gateway-only controller access and durable session storage. In the KubePools chart set `controller.manualParking.enabled: true`. This sets `MANUAL_PARKING=local` on the controller. Leave the external parking backend unset. In the Gateway config, map each participating workspace ID to an already granted pool alias under the principal's `manualParking` field. For example, `{"manualParking":{"demo":"standard"}}` enrolls one workspace.

For shared installation values, merge the following fields into the [example](../config/installation-values.example.yaml). Upgrade the controller first, then the Gateway. With direct Helm values, use `controller.manualParking` on the backend and `gateway.principals` on the Gateway.

```yaml
controllers:
  standard:
    manualParking:
      enabled: true
principals:
  paseo-daemon:
    manualParking:
      demo: standard
```

The enabled controller Role permits only `get` on the named retained PVCs configured for the pool, including session and worktree claims. Admission requires exactly one literal `MANUAL_PARKING=local`. Direct access is incompatible. The disabled chart grants no PVC access for parking. Leave parking disabled for storage layouts that require access to dynamically named claims.

Launch the workspace through the Gateway after enrollment. Only a fresh cold Pod created by this leader can be parked. Other launches retain their pool behavior. Active workspace commands, port forwards, replacement or drain hold parking. Switching leaders before Park removes eligibility for that running Pod. An accepted Park is durable across controller restarts.

Use authenticated API 2 JSON POSTs to `/v1/gateway/parking/status`, `/v1/gateway/parking/park` and `/v1/gateway/parking/requeue`. Query status with `workspaceId`. For each action, supply a new `operationId` and the current `expectedRevision`. Check the action flags first. If the result is uncertain, query status with the original operation ID. Never resubmit an ambiguous operation. The restoration acknowledgment reports `restoring`. Wait for status to report `running` before using the workspace.

## Management client

Upgrade the Gateway before using these controls. The plugin attaches `expectedProfile` and `expectedPrivileged` to every API 2 parking request, including operation lookups. The Gateway requires both fields together, checks the exact alias and privilege against the enrolled workspace and forwards only the original request to the controller. An older Gateway rejects the extra fields. The plugin never falls back to an unconditional write. Existing API 2 callers that omit both fields retain their existing behavior.

In **KubePools → Workspaces**, select **Parking status** on the assigned workspace. Only a current status can enable **Park workspace** or **Requeue workspace**. Park stops temporary jobs and discards local files on temporary storage. Requeue restores the workspace and leaves paused jobs paused. **Check operation** looks up the original operation ID. After a completed operation, read **Parking status** again before choosing another action.

A connected Paseo management client with `daemon.manage` can invoke the same RPCs. The following functions use an existing `@getpaseo/client/node` host client and the assigned workspace ID. Call each change separately, only on explicit request. Save the operation ID before submitting.

```js
const invoke = (method, input) => client.invokePluginRpc("kubernetes-sandbox", method, input)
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

The daemon resolves the assigned connection, pool and privilege internally. The Gateway checks the exact workspace and pool enrollment, including privileged assignments. Calls cannot supply a connection, destination, credentials or privilege. No agent tool is added.

### Reading availability

The sidebar and Workspaces panel use passive Pod inventory and current parking observations. Neither poll uses the ordinary workspace status GET, which can retire a Pod. Only a fresh **Parked** observation shows the pause icon. **Parking status** checks whether an action is available now. A receipt from **Check operation** describes that operation only.

| Display | Evidence |
| --- | --- |
| No visible Pods | The assigned controller returned an empty inventory for the authorized viewer. The workspace may still have retained state. |
| Parking off | The Gateway verified the requested grant and confirmed that this workspace lacks enrollment for the caller. |
| No active route | The Gateway verified enrollment and the pool grant, then confirmed that the assigned workspace has no saved route. Parking is unavailable until launch. This says nothing about Pod state. |
| No active Pod | The controller resolved the enrolled assignment and verified an unbound retained session without a live Pod, conflicting writer, transition or unresolved Job. This can follow idle retirement or a normal stop. The session stays on the original pool. |
| Unavailable | The plugin could not verify current state. Refresh status and check the reported cause. |

Roll out the controller, Gateway and plugin in that order. Existing clients keep their API 2 responses throughout. The plugin RPC accepts `{ workspaceId, availability: true }` for current `parking.status`. It negotiates `X-Paseo-Parking-Availability: 1` on the current status POST with both assignment preconditions. The Gateway independently opts in on the controller request. Only these reads may receive the additional held reasons `not_enrolled` and `no_route` (Gateway) and `no_active_instance` (controller). Both action flags remain false. History and mutations keep their existing contracts. Older peers can return generic holds, which establish neither enrollment nor runtime state. No extra grants are required.

Route editing for ordinary inactive workspaces still requires the separate save-time route and pool checks. A parking hold alone cannot authorize a change. Resolve pending operations on the original assignment. Keep retained enrolled sessions there until they can be transferred safely.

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
- **Park discards temporary data.** Empty directories, generic ephemeral claims, writable container layers and running processes start fresh. An ephemeral claim must disappear before reuse. Projected inputs are recreated from the pool.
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

Expose the port on the existing Service. Configure a Pod-bound projected token with the dedicated audience and mount it read-only in the requesting container. Use the existing controller certificate's trusted name and CA. The controller verifies the audience, namespace, service account, Pod name and UID using TokenReview. Configure client settings in the pool's literal environment. The controller filters conflicting start-frame environment entries when local parking or the pool's workload API is enabled.

The requesting Pod selects its pool. For `<path>/<id>`, PUT streams opaque input to the worker and returns the Job name after successful transfer. The positive decimal size header and actual body length have independent limits. GET reports a live Job. DELETE requests its removal. POST to `<path>/<id>/<stream>` connects raw input and output to the fixed worker command. Identifiers start with an alphanumeric character and may contain letters, digits, underscores and hyphens up to 63 characters. The controller substitutes whole argument tokens only. Clients cannot supply a manifest, image or command.

The optional listener requires TokenReview create, namespaced Job get/create/delete, Pod get/list and Pod exec. This change grants no permissions. The controller journals each name before submission and pins the returned UID. Park fences new starts, interrupts transfers and requests foreground deletion by UID. Job absence and an independent paginated Pod inventory must both confirm cleanup. Unconfirmed submission, conflicting ownership or incomplete cleanup blocks release. Explicit Requeue creates a fresh Pod without restarting those Jobs.

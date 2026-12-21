# Manual parking

Parking is off by default. It requires the existing Gateway, controller leadership, Gateway-only controller access and durable session storage. Set `MANUAL_PARKING=local` on the controller and leave the external parking backend unset. In the Gateway config, map each participating workspace ID to an already granted profile alias under the principal's `manualParking` field. For example, `{"manualParking":{"demo":"standard"}}` enrolls one workspace.

Launch the workspace through the Gateway after enrollment. Only a fresh cold Pod created by this leader can be parked. Other launches retain their pool behavior. Active workspace commands, port forwards, replacement or drain hold parking. Switching leaders before Park removes eligibility for that running Pod. An accepted Park is durable across controller restarts.

Use authenticated API 2 JSON POSTs to `/v1/gateway/parking/status`, `/v1/gateway/parking/park` and `/v1/gateway/parking/requeue`. Query status with `workspaceId`. For each action, supply a new `operationId` and the current `expectedRevision`. Check the action flags first. If the result is uncertain, query status with the original operation ID. Never resubmit an ambiguous operation. The restoration acknowledgment reports `restoring`. Wait for status to report `running` before using the workspace.

## Storage

The existing profile's `podSpec.volumes` and `container.volumeMounts` determine the lifetime of each mount. For example, this fragment keeps a project directory and resets its nested cache.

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
- **Park discards temporary data.** Empty directories, generic ephemeral claims, writable container layers and running processes start fresh. An ephemeral claim must disappear before reuse. Projected inputs are recreated from the profile.
- Unsupported storage, raw devices, dynamic subpaths, restartable init containers or a changed mount layout prevent parking. A changed claim or profile prevents return.

The controller records transitions outside the sandbox mounts on the existing session volume. It waits for the writer to terminate, the Pod to disappear and the session directory to become unbound. An unsuccessful create keeps the original session data and blocks automatic recovery. Requeue never dispatches a paused command.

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
  profiles:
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

Expose the port on the existing Service. Configure a Pod-bound projected token with the dedicated audience and mount it read-only in the requesting container. Use the existing controller certificate's trusted name and CA. The controller verifies the audience, namespace, service account, Pod name and UID using TokenReview. Configure client settings in the profile's literal environment. The controller filters conflicting start-frame environment entries when local parking or the profile's workload API is enabled.

The requesting Pod selects its profile. For `<path>/<id>`, PUT streams opaque input to the worker and returns the Job name after successful transfer. The positive decimal size header and actual body length have independent limits. GET reports a live Job. DELETE requests its removal. POST to `<path>/<id>/<stream>` connects raw input and output to the fixed worker command. Identifiers start with an alphanumeric character and may contain letters, digits, underscores and hyphens up to 63 characters. The controller substitutes whole argument tokens only. Clients cannot supply a manifest, image or command.

The optional listener requires TokenReview create, namespaced Job get/create/delete, Pod get/list and Pod exec. This change grants no permissions. The controller journals each name before submission and pins the returned UID. Park fences new starts, interrupts transfers and requests foreground deletion by UID. Job absence and an independent paginated Pod inventory must both confirm cleanup. Unconfirmed submission, conflicting ownership or incomplete cleanup blocks release. Explicit Requeue creates a fresh Pod without restarting those Jobs.

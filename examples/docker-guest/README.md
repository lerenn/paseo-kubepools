# Opt-in Docker guest admission

For Helm-managed installations, use [chart-generated admission](../../docs/setup.md#optional-docker-pool-for-trusted-workspaces).

This Kubernetes 1.34+ example is applied separately from Helm. Use an empty,
dedicated guest namespace called `paseo-docker-guest`, with a Docker-only backend
Helm release named `paseo-docker`. The policy binds to that exact namespace.
Keep Standard and other workloads in their existing namespaces with their
existing Pod Security enforcement. The example admits only the Helm controller
Pod and the managed Docker workspace shape in the dedicated namespace.

1. Set the controller chart's `image` and the Docker pool's main and sidecar
   images to approved digest references. Replace the three example image
   references in [admission.yaml](admission.yaml) with the same digests. The
   controller digest also pins the `mcp-relay` sidecar, which runs the
   controller image.
2. Every workspace pod carries the [MCP relay](../../docs/setup-advanced.md#paseo-mcp-tools-in-workspaces).
   Set the CEL variables `mcpRelayCA` to the CA Secret name and
   `mcpRelayUpstream` to the exact upstream URL from `controller.poolDefaults.mcpRelay`. The
   policy denies workspace pods without the relay or with any other relay shape.
3. Confirm the guest uses per-controller service account credentials. The
   example expects the ReplicaSet controller to authenticate as
   `system:serviceaccount:kube-system:replicaset-controller`. Compare this with
   the guest's audit record for the backend's controller Pod create. Restrict
   writes to the backend Deployment, release configuration, and admission
   resources to trusted operators. The Dockerd socket is available to code in
   the main container, so grant Docker only to trusted workspaces.
4. Configure the `docker` pool like the sample below. If you change names,
   paths, digests, storage limit or Docker options, update the policy and
   re-run admission tests. Keep worktree and Git scope explicit.
5. Apply the policy and its binding as a cluster administrator. Check that the
   policy reports type-checking results without warnings. Keep Pod Security
   enforcement in place while confirming that the binding denies wrong
   identities and shapes. When the binding is verified, the administrator
   can set the dedicated namespace's Pod Security enforcement to
   `privileged`. Use `baseline` for its Pod Security audit and warning labels.
   Before removing the binding, restore the namespace's baseline enforcement.
6. Run the [launch preflight](../../docs/setup.md#launch-preflight). For a
   virtual cluster, have the host operator check translated Pod admission and
   storage separately.

```yaml
controller:
  image: registry.example.invalid/paseo-workspace@sha256:<approved-digest>
  poolDefaults:                           # shared by every workspace of this backend
    mcpRelay:
      upstreamURL: https://mcp.internal.example/mcp/agents
      caSecretName: paseo-mcp-ca
    worktree:
      claimName: docker-worktrees
      basePath: /shared/worktrees
      subPath: worktrees
    repository:                           # optional for standalone checkouts
      claimName: docker-repositories
      basePath: /shared/repositories
      subPath: repositories
    container:
      securityContext: {runAsNonRoot: true, runAsUser: 1000, runAsGroup: 1000}
    podSpec:
      serviceAccountName: default
  pool:
    id: docker
    docker:
      enabled: true
      image: registry.example.invalid/docker-dind@sha256:<approved-digest>
      socketGroup: 1000
      sizeLimit: 10Gi
```

The API server regression test installs the example and test RBAC in a
disposable cluster. It sends dry-run Pod requests for the controller,
standalone and linked Docker worktrees, and ordinary pods. It also checks
denials for an alternate identity, unpinned image, wrong claim, wrong mount,
additional sidecar, a missing or altered MCP relay, and a Docker Pod in the
Standard namespace.

For a pool using [selective shared home](../../docs/setup.md#optional-shared-daemon-home),
set the CEL variable `sharedHomeClaim` to the approved claim and replace the
empty `sharedHomeMounts` map with the approved mount paths mapped to exact
`[subPath, access]` pairs. Update the worktree path expression to match the
pool's depth and storage root. The test covers the opt-in policy with exact
mounts and rejects a changed claim, access mode, whole-home target, missing
subPath and an extra mount in the Docker sidecar.

```sh
node examples/docker-guest/test.mjs /path/to/disposable-cluster.kubeconfig
```

Run the same checks with generated values and provider presets.

```sh
node examples/docker-guest/test.mjs /path/to/disposable-cluster.kubeconfig --chart
```

# Set up KubePools

Use this guide with [v0.9.33](https://github.com/lerenn/paseo-kubepools/releases/tag/v0.9.33) or later. For v0.9.33, set `RELEASE_TAG=v0.9.33`. For existing installations, first read [Upgrading to KubePools](naming.md).

## Administrator setup

### Prepare shared storage and a pool

- Use Kubernetes 1.34+, Helm, Mike Farah yq v4, and cert-manager. Pre-create the Gateway and Standard namespaces from your values file.
- In the Standard namespace, provision PVCs backed by the daemon's worktree and Git storage. Use ReadWriteMany across nodes. Match the daemon's absolute paths and make the files writable by the workspace image's UID and GID. Use an image with a POSIX shell, `env`, Git, and your agent tools.
- In each backend namespace, provision a separate retained RWX session PVC with directory fsync support, whose root is writable by UID 10001. Helm creates its `data/` directory on first install. For GitOps, prepare the directory before the first normal sync. Claude and Codex keep resumable sessions there. See [workspace session persistence](setup-advanced.md#workspace-session-persistence).
- Expose the daemon's agent MCP endpoint (`/mcp/agents`) on a private HTTPS route, and create a Secret with its CA in `ca.crt` in each backend namespace. Every workspace reaches Paseo's tools through it. See [Paseo MCP tools in workspaces](setup-advanced.md#paseo-mcp-tools-in-workspaces).
- In the Gateway namespace, provide a TLS Secret for the daemon-facing hostname. The chart creates a retained ReadWriteMany route claim using the storage class selected in `stateStorage.storageClassName`. You can supply an existing compatible claim. Expose the Gateway over private HTTPS that preserves bidirectional HTTP/2 and allows long-lived streams. [Gateway route storage](setup-advanced.md#gateway-route-storage)

### Configure controllers and Gateway

1. Copy [the shared example](../config/installation-values.example.yaml) to `values.yaml`. For Standard only, remove `controllers.docker` and the two Docker grants under root `principals`.
2. Under `controllers.standard`, set the namespace, workspace image, `sessionStorage.claimName`, and `pool.worktree` and `pool.repository` mappings. Use `subPath` if the daemon's base path maps to a PVC subdirectory. Linked Git worktrees need the repository mapping for the common Git directory.
3. At the root, set `poolDefaults.mcpRelay.upstreamURL` and `poolDefaults.mcpRelay.caSecretName` with the other [pool-wide settings](setup-advanced.md#pool-wide-settings-and-pools), then the Gateway namespace, TLS Secret, route storage class and private ClusterIssuer. With `internalTLS.bootstrap: true`, the Gateway creates the issuer. Restrict issuance to trusted operators and namespaces. In a shared cluster, use a managed issuer with a policy that reserves the Gateway's DNS identity and set `internalTLS.bootstrap: false`.
4. Match the root `clientIdentity` to the controller principal's `gatewayIdentity`. Under root `principals`, grant the public alias `standard` and map the `standard` backend to a principal that has the controller's `pool.id`. Keep release names and principal IDs stable.
5. Generate one token per daemon. Run as the daemon OS user with `TOKEN_FILE` set to a new absolute path. Put the printed digest in root `principals.<name>.tokenSha256` and keep the raw token in the daemon's file.

   ```sh
   (umask 077; set -C; openssl rand -hex 32 > "$TOKEN_FILE") &&
     tr -d '\n' < "$TOKEN_FILE" | sha256sum
   ```

<a name="install-gateway-and-backends"></a>

### Install controllers

From the release checkout, use the [Helm helper](../scripts/helm-installation) to install the Gateway first so the issuer exists before the backend requests its certificate. Use the controller key as the backend release name for generated routing.

```sh
# Set RELEASE_TAG to a tag whose assets include paseo-kubepools-<version>.tgz.
version=${RELEASE_TAG#v}
helm pull oci://ghcr.io/lerenn/paseo-kubepools/charts/paseo-kubepools --version "$version"
chart="./paseo-kubepools-$version.tgz"
scripts/helm-installation values.yaml gateway upgrade --install gateway "$chart" --wait
scripts/helm-installation values.yaml standard upgrade --install standard "$chart" --wait
```

Keep the Gateway, every backend and the Paseo plugin on the same release. From v0.8.7 they negotiate a workspace API level on every request:

- Each request names the level it is written in.
- The responder serves that level and echoes it, or refuses before acting, with an error that names both sides. The Gateway reports a controller mismatch to Paseo as HTTP 502 and refuses a plugin it can't serve with HTTP 409, and logs both.
- Every response also lists the levels the responder supports.
- The Gateway and the plugin start at their oldest level and switch to the highest level they share with the other side once they have seen its list. After a refusal they resend once at that level, which is safe because a refused request was never acted on.
- Every release keeps the previous level for one more release, so you can upgrade the components one at a time.
- Health checks don't take part, so probes keep working across levels.

Components from v0.8.0 to v0.8.2 send no level and are treated as level 2. Controllers from v0.7.x also send none but speak an older protocol. A v0.8 Gateway cannot detect them, so upgrade v0.7.x backends before or together with the Gateway, with launches paused.

If a controller cannot claim a warm pod, for example because the Kubernetes API fails during the claim, it starts a cold pod for the workspace instead.

Run the [launch preflight](setup-advanced.md#launch-preflight) before enabling workspace launches. For an optional Docker backend, use a dedicated release and namespace for trusted workloads. Verify the Deny binding before relaxing Pod Security, and pass preflight before granting Docker access. [Follow the Docker install order](setup-advanced.md#optional-docker-pool-for-trusted-workspaces).

## Paseo user setup

Paseo stores the host configuration in `~/.paseo/plugin-settings/kubepools/config.json` (relative to `$PASEO_HOME` when set). If the installed plugin ID is `kubernetes-sandbox`, [migrate the settings and reinstall once](naming.md#reinstall-the-plugin-as-kubepools) before continuing.

1. On the daemon host running Paseo 0.18.0+ and Node.js 22+, run `paseo plugin install git:lerenn/paseo-kubepools:plugin --ref "$RELEASE_TAG"`.
2. Open **KubePools → Gateway → Set up Gateway**. Enter the private HTTPS URL and the absolute token file path on the daemon. If the Gateway uses a private CA, enter its CA file path. Select **Check connection**, then **Save Gateway**.
3. Create a test workspace and choose **Standard** under **Execution**. Start an agent or terminal, verify the checkout is accessible, and confirm the pod status under **KubePools → Workspaces**.

Set **Default for new workspaces** in the Pools tab to preselect an authorized pool on this host. Workspace drafts can override the default before creation.

## Advanced setup

- [Helm, GitOps and TLS options](setup-advanced.md#helm-and-gitops-configuration)
- [Optional pool mounts](setup-advanced.md#optional-pool-mounts)
- [Workspace session persistence](setup-advanced.md#workspace-session-persistence)
- [Existing workspaces](setup-advanced.md#existing-workspaces)
- <a name="warm-pods"></a>[Warm pods and prepared checkouts](setup-advanced.md#warm-pods)
- <a name="optional-shared-daemon-home"></a>[Shared daemon home and migration](setup-advanced.md#optional-shared-daemon-home)
- <a name="migrate-an-existing-daemon-home"></a>[Migrate an existing daemon home](setup-advanced.md#migrate-an-existing-daemon-home)
- <a name="optional-docker-pool-for-trusted-workspaces"></a>[Docker install and admission](setup-advanced.md#optional-docker-pool-for-trusted-workspaces)
- <a name="namespace-and-claim-provisioning"></a>[Namespace and claim provisioning](setup-advanced.md#namespace-and-claim-provisioning)
- <a name="launch-preflight"></a>[Launch preflight](setup-advanced.md#launch-preflight)
- <a name="migrate-existing-helm-values"></a>[Migrate existing Helm values](setup-advanced.md#migrate-existing-helm-values)
- <a name="paseo-mcp-tools-in-workspaces"></a>[Paseo MCP relay](setup-advanced.md#paseo-mcp-tools-in-workspaces)
- <a name="lifecycle"></a>[Workspace lifecycle](setup-advanced.md#lifecycle)
- <a name="upgrade-from-direct-connections"></a>[Upgrade from direct connections](setup-advanced.md#upgrade-from-direct-connections)

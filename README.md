# KubePools

From [v0.9.33](https://github.com/lerenn/paseo-kubepools/releases/tag/v0.9.33) onward, the Helm chart is `paseo-kubepools`. Read the [upgrade and rollback guide](docs/naming.md) before changing an existing installation. For [v0.9.32](https://github.com/lerenn/paseo-kubepools/releases/tag/v0.9.32), use [the instructions at that tag](https://github.com/lerenn/paseo-kubepools/blob/v0.9.32/docs/setup.md) and its original chart.

Run opted-in Paseo agents, terminals and commands in a Kubernetes pod. The Paseo daemon keeps the workspace and its file views. The pod mounts the same worktree at the same absolute path.

An administrator installs the Gateway and backend controllers with Helm. The Paseo plugin uses one scoped credential over private HTTPS. The Gateway routes Standard and explicitly selected Docker pools to their controllers over mutual TLS.

## Install and use

- Administrators need Kubernetes 1.34 or later, Helm 3 or later, shared persistent storage and an endpoint reachable from the Paseo daemon. The endpoint must carry HTTP/2.
- Paseo users need Paseo 0.18.0 or later and Node.js on the daemon host. Check and save the Gateway URL, token file and CA file if required in **KubePools**. Choose an authorized pool in **New workspace → Execution**, and manage assigned workspaces from **KubePools → Workspaces**.

[Set up the Gateway, controllers and plugin](docs/setup.md).

[Release notes and upgrade requirements](CHANGELOG.md).

A caller other than the New workspace screen can pick the Execution through workspace metadata: [contract](docs/workspace-metadata.md).

On first use, the controller assigns a matching warm workspace if one is ready. Otherwise it starts a new Pod. The Paseo workspace ID stays the same across Pod replacements. Agents and terminals in that workspace share the active Pod. Archiving the workspace, disabling its opt-in or using **Stop workspace** requests pod deletion. The pool's idle timeout also reclaims unused pods. Worktree data persists on the shared volume. To change pools, confirm stopping an existing workspace first. Running processes and ephemeral state are lost when the pod is deleted.

See [Manual parking](docs/manual-parking.md) for workspace safety checks, storage lifetimes and optional temporary Jobs.

## Forward pod ports

In **KubePools → Workspaces → Forward ports**, enter a comma-separated list such as `3000, 8080:18080`. Paseo assigns a free daemon-host port for 3000 and binds 18080 for 8080. The workspace row displays the assigned addresses. Connect from the daemon host using the listed `127.0.0.1` addresses.

You can also ask an agent running in the workspace to forward a TCP port. It can call `forward_port` with the workspace port and return the assigned daemon-host address. If that port is already forwarded, the tool returns the existing address. You can manage agent-created forwards in the same **Forward ports** menu.

The listener keeps its address across pod replacement. Existing TCP connections end with the old pod, and new connections use the replacement when it becomes ready. Clear the port list and apply it to remove the forwards. Stopping the workspace, archiving the workspace, or unloading the plugin also releases them.

Port forwarding requires a Gateway, controller, and Helm role that support it. The controller uses Kubernetes pod port forwarding, so it can reach services listening on pod loopback.

## Development and releases

Run `make test` from the repository root. CI also compiles the plugin with the Paseo compiler, builds the controller image, and renders and packages the chart. The Go module also supports `go test ./...` from the root. The controller and Gateway entry points are `cmd/controller` and `cmd/gateway`.

Keep the plugin, controller and chart versions aligned. Merging a version bump to `main` publishes the controller image and OCI Helm chart, then creates the GitHub release. Use the **Release** workflow on `main` to retry interrupted publication. The site is served from `website/` and can be previewed with `python3 -m http.server 8091 --directory website`.

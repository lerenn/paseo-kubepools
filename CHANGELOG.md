# Changelog

## Unreleased

## v0.9.39

- Permit manual parking with verified isolated cache sidecars, validating ephemeral claim identity before retirement and waiting for sidecar termination.

## v0.9.38

- Add a read-only hard-close preflight for parent agents and allow parking and requeueing saved, closed child sessions. Recheck ownership and pending work before submission.

## v0.9.37

- Add parking status, park and requeue tools for a parent agent managing an idle child workspace.

- Store host settings in `~/.paseo/plugin-settings/kubepools/config.json`. Existing installations need a [one-time settings copy and reinstall](docs/naming.md#reinstall-the-plugin-as-kubepools). Workspace execution metadata stays unchanged.

## v0.9.31

- Show sandbox assignments for background workspaces, including Bots, so users can disable or change them.

## v0.9.28

- Share concurrent repository checks and bound sandbox launch waits during controller recovery.

## v0.9.27

- Record interrupted agent recovery after the resume prompt is accepted.
- Let controllers verify stopped session writers with an authenticated host verifier.

## v0.9.26

- Refine the sandbox Workspaces list with compact rows, clearer status and actions, and readable generated titles and paths.

## v0.9.25

- Let sandbox agents forward workspace ports before opening local apps in the Paseo browser.

## v0.9.24

- Forward workspace pod ports to daemon loopback and retain assigned ports across pod replacement.

## v0.9.23

- Mirror daemon Codex MCP OAuth credentials into Codex-enabled sandbox profiles.
## v0.9.22

- Keep session retirement working when Kubernetes pod lists exceed a single response page.

## v0.9.21

- Run independent launch-time submodule checks with up to four workers.

## v0.9.20

- Retain warm standby pods briefly during delayed inventory refreshes while rejecting stale claims.

## v0.9.19

- Remove the Sandboxed chat launcher and its background launch handlers.
- Wrap worktree paths, badges, and actions in the Workspaces list to eliminate horizontal scrolling.

## v0.9.18

- Add a Sandboxed chat action that saves the first message and starts Codex after workspace readiness.

## v0.9.17

- Prevent a pending launch from recreating a sandbox after its workspace is archived.

## v0.9.16

- Rename the sidebar entry to Kubernetes Sandboxes and move the sandbox requirement into Profiles.

## v0.9.15

- Preserve stdin bytes across Kubernetes exec WebSocket frames, including long JSON-RPC requests sent to Codex through non-PTY pipes.

## v0.9.14

- Reduce warm checkout adoption time by verifying independent submodules with bounded concurrency.
- Record adoption phase timings in the Sandbox plugin logs.

## v0.9.13

- Show warm-pool targets, readiness, demand and warm-up times in Profiles.
- Show elapsed startup time for preparing slots and starting pods. Upgrade the Gateway and controller chart to expose pod creation timestamps.

## v0.9.12

- Give each mount backing type its own high-contrast badge colors.

## v0.9.11

- Align Workspaces and Pods with the Profiles panel and place profile controls in the header.
- Show pod phases and mount backing as badges, and simplify the Ready workspace sidebar badge.

## v0.9.10

- Support daemon-approved warm submodule endpoints and aliases, and more Git-valid linked checkout layouts.
- Report unsupported Git checkout conversions and show warm slots in Pods while their checkouts prepare.
- Keep compatible warm pods available while replacements prepare, with a bounded surge.
- Reuse unchanged verified submodules when the warm checkout catches up to a newer base.
- Keep acknowledged warm pods available while claim verification finishes.
- Show pod status badges and Kubernetes phases inline.
- Correlate plugin, Gateway, and controller lifecycle events across launches, warm claims, exec streams, replacements, and cleanup.

## v0.9.9

- Show cold sandbox launch progress and preserve the original message for Paseo's native launch retry.
- Record correlated plugin lifecycle events for sandbox incident investigation.

## v0.9.8

- Preserve the daemon’s path-scoped HTTPS credential lookup when verifying warm submodule origins in isolation.

## v0.9.7

- Materialize verified warm submodule worktrees in bounded batches to handle file creation on shared storage.

## v0.9.6

- Use Paseo’s adaptive dropdown to select a profile and keep its full name visible.
- Group the workspace default and Refresh controls in the Profiles header.

## v0.9.5

- Warm eligible Git repositories with verified recursive submodule mounts, including freshly initialized modules.
- Fall back to cold checkout when a module URL, gitlink, or mount plan fails verification.

## v0.9.4

- Prepare verified submodule checkouts and their mounts before warming workspaces.
- Require Ready pods with matching mount plans before warm assignment.

## v0.9.3

- Give the sandbox Profile selector the full row width.
- Limit Workspaces to sandbox workspaces and show correlated workspace names and setup status on Pods.

## v0.9.2

- Group profile controls and improve the profile overview and resource tables.
- Add a Pods tab with pod lifecycle and warm-pool status for authorized profiles. Deploy the Gateway and controllers before updating the plugin.

## v0.9.1

- Organize the Go controller and Gateway as separate services in one root Go module and remove the retired Node.js controller.
- Refine the legacy forward-migration rehearsal to wait for backend routing and confirm that migrated Gateway routes converge after handoff.

## v0.9.0

- The Kubernetes runtime ships Go binaries for the Gateway, controller, MCP relay, session bootstrap, and fenced-writer recovery. The Paseo plugin still uses the daemon’s Node.js runtime.
- The runtime uses Sandbox API level 2 and the existing Gateway route and workspace session storage layouts. Keep Service identities and sandbox UID and GID stable. Retain the session claims and move Gateway state only through the documented storage migration.
- The Helm chart invokes the Go binaries directly. Review any externally managed admission policy for the new image digest, container commands, probes, and projected credentials. In particular, stage the target session-claim policy and binding before a Helm pre-upgrade hook that runs `/paseo-session-bootstrap`. Validate both the host and guest policies for vCluster deployments.
- Upgrading from a Lease-unaware release such as v0.8.19 requires a one-time maintenance bootstrap. Retire the old writers before starting the new runtime or moving Gateway state from a `ReadWriteOncePod` claim to a shared claim. Preserve the old claim for reversal. Verify the new Lease holders before clearing the bootstrap flag and testing rolling handoff.

[Setup](docs/setup.md) · [Bootstrap and rollback](docs/controller-lease-leadership.md) · [Go compatibility checks](docs/go-port.md)

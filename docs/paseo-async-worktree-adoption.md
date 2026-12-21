# Proposal: asynchronous worktree adoption for Paseo worktree managers

Status: proposal for upstream Paseo, not filed. It complements [worktree reservations](paseo-worktree-reservations.md). The plugin-side design that works within Paseo 0.18 is in [parallel warm claim](parallel-warm-claim.md).

## Problem

A worktree manager may hand Paseo a checkout that still needs a short update, for example a prepared checkout moving to the base commit Paseo just fetched. The manager could do that work at the same time as other preparation tied to the workspace, such as claiming a pre-started workspace. In Paseo 0.18 that isn't possible:

- `WorktreeManagerRegistration.create` must return only once the checkout is final. Paseo then verifies it, writes `paseo/worktree.json`, registers the workspace and immediately reads the project config and runs setup.
- The manager does not know the workspace ID, so it cannot start workspace-scoped work, such as a workspace claim keyed by workspace, while it is still updating the checkout.

The result is that the checkout update and workspace preparation run one after the other.

## Option 1 (preferred): a `ready` promise on the create result

```ts
interface PluginWorktreeCreateResult {
  type: "created";
  path: string;
  // New. When present, Paseo registers the workspace right away but treats it as
  // "preparing" until the promise settles.
  ready?: Promise<void>;
}
```

### Semantics

1. Paseo validates the returned path and adopts it as today: it checks the Git root, the common dir and the branch, and writes `paseo/worktree.json`. It then registers the workspace and emits `workspace.create.after` with the workspace ID **before** `ready` settles.
2. Until `ready` resolves, the workspace is in a new `preparing` state:
   - Paseo does not read the project config (`paseo.json`, `.paseo/`);
   - it does not run setup, open terminals, start or resume agents, or run workspace scripts;
   - the UI shows the workspace as preparing, with file views and Git status disabled or marked stale;
   - requests that would launch something wait, with a timeout (for example 60 s), and then fail with a clear error.
3. When `ready` resolves, Paseo re-verifies the checkout (branch and, for `branch-off`, that the branch is based on the requested base) and continues the normal flow: config read, setup, first agent.
4. When `ready` rejects, workspace creation fails. Paseo rolls back as it does for a failed adoption today, through the manager's `remove` with `reason: "rollback"`, and reports the rejection message.
5. **Restart.** A workspace persisted as `preparing` whose manager is gone after a daemon restart asks the manager again through a new optional `resume(path): Promise<void>`. If the manager can't resume it, creation fails as in step 4.

### Why option 1

The window in which Paseo or the user could see or act on a half-prepared checkout disappears entirely. Plugins no longer need a launch gate in their request hooks. The manager can use `workspace.create.after` to start workspace-scoped work in parallel.

## Option 2 (fallback, smaller): the workspace ID in `create`

```ts
type PluginWorktreeCreateInput = PluginWorktreeCreateRequest & {
  readonly untrusted: boolean;
  readonly headSha?: string;
  // New. The ID Paseo will register the workspace under (wks_…), already known at creation.
  readonly workspaceId?: string;
};
```

The manager keeps returning only once the checkout is final, but can start workspace-scoped work (the workspace claim, session activation) at the start of `create` and run it alongside its own update. Paseo's flow does not change. This covers the slow part, which is the workspace claim. It does not remove the need for the checkout to be final before `create` returns.

## Compatibility

Both options are additive: a manager that omits `ready` or ignores `workspaceId` behaves exactly as today. Plugins detect support through the plugin API version.

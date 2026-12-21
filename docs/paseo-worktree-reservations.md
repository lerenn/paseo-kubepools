# Proposal: native worktree reservations for Paseo worktree managers

Status: proposal for upstream Paseo. Once Paseo ships this API, the KubePools plugin can stop parking Git metadata.

## Problem

A warm workspace pod has to mount a workspace's checkout at its final absolute path before any workspace exists. On Kubernetes, the worktree `subPath` and the admission policy are fixed when the pod is created. That means the checkout's path and directory inode must not change between pod creation and the moment Paseo adopts the worktree.

Paseo 0.18 has two limits here:

1. `runPluginWorktreeManagerCheckout` snapshots `git worktree list` before it calls `WorktreeManagerRegistration.create`. `adoptPluginWorktree` then rejects any returned path that was already in the snapshot ("returned an already-existing worktree"). This guard is correct for user worktrees, but it also rejects a checkout that the manager itself created and reserved earlier.
2. The New workspace draft exposes the project and base ref, but not the final worktree path. Paseo derives that path (`<worktreesRoot>/<project hash>/<slug>`) only during creation. A `git worktree move` into it keeps the inode but removes the original path that a pod already mounts.

The plugin currently works around limit 1 by moving the reserved checkout's Git admin directory out of `<common>/worktrees/<id>` until the claim. It works around limit 2 by returning its own final path from `create`, which `validateWorktreePath` accepts. This works on 0.18, but it relies on the order in which Paseo takes its snapshot and runs Git.

## Proposed API

```ts
interface WorktreeManagerRegistration {
  // Existing.
  create(request: PluginWorktreeCreateInput, context): Promise<PluginWorktreeCreateResult | void>;

  // New: worktrees this manager created and holds in reserve. Paseo excludes exactly these
  // paths from its pre-create snapshot, and only for this manager's create call.
  reservations?(context): Promise<readonly PluginWorktreeReservation[]>;
}

interface PluginWorktreeReservation {
  readonly id: string;           // stable, manager-scoped
  readonly path: string;         // canonical absolute path of a registered linked worktree
  readonly repoRoot: string;     // must share the repository's common Git dir
  readonly baseRef: string;      // qualified ref it was prepared from
  readonly commit: string;       // detached HEAD it was prepared at
}

type PluginWorktreeCreateResult =
  | { type: "created"; path: string }
  | { type: "adopted"; reservationId: string };  // new
```

### Semantics

- Paseo calls `reservations()` right before it takes the snapshot. It drops those paths from `existingWorktreePaths` only after verifying that each one is a registered linked worktree of the same common Git dir, with a detached HEAD at `commit`, and located under `worktreesRoot`.
- Returning `{ type: "adopted", reservationId }` is accepted only for an id from that same call. Paseo checks that the worktree's HEAD is now on `request.branch`, created from `commit`, and that `request.baseRef` still resolves to `commit`. It then writes `paseo/worktree.json` and continues with native setup, exactly as for `created`.
- A failed adoption rolls back by calling the manager's `remove` with `reason: "rollback"`. It never runs `git worktree remove` on its own, so the manager decides whether the checkout is clean enough to delete.
- New workspace drafts can request a reservation id from the manager through a plugin RPC, as today. No draft API change is needed, because the reserved path is the final path.

### Optional: draft-time final path

Alternatively, `useNewWorkspace()` could expose `plannedWorktreePath` once the project and branch slug are known, and Paseo could pass `reservedPath` back into `create`. The reservation API above is simpler and does not depend on the branch slug, so it is the recommended option.

## Effect on this plugin

With `reservations()` and `adopted`, `plugin/server/prepared-worktree.ts` no longer parks the admin directory: reserved checkouts stay normal registered worktrees, and the crash recovery and orphan sweeping for parked metadata go away. The controller, pod shape and admission policies stay the same.

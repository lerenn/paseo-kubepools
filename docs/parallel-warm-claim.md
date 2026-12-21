# Design: claim the warm pod in parallel with the base update

Status: part 1 (background fetch) shipped in v0.8.9. Part 2 ships in v0.8.10, using the Paseo 0.18 approach below. The upstream API that would remove its remaining window is proposed in [asynchronous worktree adoption](paseo-async-worktree-adoption.md).

## Today (v0.8.5)

1. The worktree manager's `create` adopts a reserved checkout P in place. If the base moved, it runs `git checkout --detach <new>`, then `git switch -c <branch>`, and only then returns P.
2. Paseo adopts P, registers the workspace and runs native setup.
3. The first launch (setup command, terminal or agent) calls `PUT /v1/sandboxes/<ws>` with root P. The controller claims the warm pod reserved for P by adding its assignment label, and the pod keeps its UID.

So the in-place checkout (about 0.2–0.6 s for a day of commits on local disk, more on network storage) runs before the claim, one after the other.

## Part 1: background fetch (v0.8.7)

The goal is a claim-time checkout that is usually a no-op, because the reservation already sits on the latest base.

- **What is fetched.** For each target that has a ready reservation and whose base is a remote-tracking ref `refs/remotes/<remote>/<branch>`, the plugin runs every 3 minutes ± 60 s of jitter:
  `git -C <repo> fetch --no-tags --no-write-fetch-head --no-recurse-submodules --prune=false <remote> +refs/heads/<branch>:refs/remotes/<remote>/<branch>`
  The refspec is explicit, so only that one remote-tracking ref can change. Local branches and tags are never fetched.
- **Environment.** The fetch uses the daemon user's own Git config and credential helpers. It sets `GIT_TERMINAL_PROMPT=0`, `core.hooksPath=/dev/null` and `core.fsmonitor=false`, with a 60 s timeout. No new secrets are added.
- **No worktree is touched.** A fetch only writes objects and that one ref in the common Git dir. It never writes `FETCH_HEAD` and never checks anything out. The reservation is then moved by the existing locked, parked refresh, which only operates on reservation checkouts verified untouched.
- **Failures.** Network or authentication errors are logged once per state change. The retry interval backs off exponentially up to 30 minutes and resets on success. A failure never retires a reservation and never blocks a claim, because the claim still updates in place if needed. If a ref lock is held, for example by a concurrent user fetch, the fetch is skipped and retried later.
- **Concurrency.** Fetches are serialized per repository, run outside the reservation lock, and are followed by `refresh` on that repository's ready reservations.
- **Tests.** The tests use a local bare remote:
  - the fetch moves only the targeted ref (local branches, tags and other remote refs are untouched, and no `FETCH_HEAD` is written);
  - the refresh follows the new base;
  - an unreachable remote backs off and leaves the reservation ready;
  - a base on a local branch is never fetched.

## Part 2: true parallel claim

**Goal.** The pod is claimed as soon as the workspace exists, while the in-place checkout runs at the same time. No command or agent runs in the pod, or locally, until the checkout is on the new commit, and a workspace never runs against the wrong commit.

### Where the gate goes

Every process the plugin starts for a workspace passes through `agent.open.before`, `terminal.create.before` or `command.run.before`, and those already run `launch()`. The plugin already holds the in-place update in memory (a promise per checkout path). So the gate lives inside the plugin:

1. When `create` claims a reservation whose base moved, it creates the branch on the old (pristine) commit: `git switch -c <branch>` at the reserved commit. This returns immediately. It then records `pending: { target }` in the reservation record and starts the update in the background, under the reservation lock: `git reset --keep <target>` on the branch. That is safe, because the tree is verified untouched.
2. `workspace.create.after` fires without waiting and carries the workspace ID and cwd. It calls `ensureInstance` immediately, which sends `PUT /v1/sandboxes/<ws>` with root P. The warm pod is claimed (label patch, same UID) and its session slot activated while the checkout runs.
3. Each launch hook first awaits the pending update for its workspace root, then returns its wrap. Paseo gives hooks 30 s; the gate waits at most 20 s, then fails the launch with "The workspace is still updating to its base. Retry in a moment." The update itself keeps running.
4. **Failure.** If `reset --keep` fails, the plugin retries twice. If it still fails, the record is marked `failed`, and every launch in that workspace fails with an explicit error: recreate the workspace, or update its branch manually. The branch is never left silently on the old commit. The claimed pod stays assigned; the workspace's own stop or archive releases it, so no pod is ever handed back to the pool after a workspace has seen it.
5. **Restart.** On load, a record with `pending` resumes the update and recreates the gate before any hook can run. The plugin registers its hooks only after `load()`, so there is no ungated window after a daemon restart.

**Controller, guards and binding: no change needed.** The claim is still the first `PUT` for a workspace whose root matches the reservation, and it is still a single label patch under the existing guard. The binding happens after that claim, as in v0.8.x. Exec is gated before the wrap exists, so no exec request reaches the controller early. A controller-side "reserve by reservation ID" handoff is only needed if the claim must happen before Paseo knows the workspace, and step 2 avoids that.

### Can anything run against the old tree?

**No agent, terminal or command, pool-backed or local.** Paseo starts every one of them through a plugin request hook: `agent.open.before` (agents, including history and resume), `terminal.create.before` (terminals and workspace scripts), and `command.run.before` (setup, teardown and other worktree commands). The hook awaits the update before it returns, whatever the workspace's route, Local included. A launch that arrives before the update finishes either waits or fails. It is never started, so no process ever has the old tree as its working directory. In particular, Paseo's native setup only runs after the gate, against the new tree.

**What can still see or touch the old tree is the daemon itself, outside the hooks:**
- **Reads:** the file explorer, Git status and diff views, and branch and ahead/behind badges. These show the old tree for at most the update time, then refresh.
- **Reads that decide behaviour:** Paseo reads `paseo.json` (setup and teardown commands, scripts) from the worktree. If `paseo.json` or `.paseo/` differs between the old and the new commit, `create` does not go parallel: it updates synchronously first, as in v0.8.5.
- **Writes:** the file editor saving a file, or a commit from the UI, during the window. `git reset --keep` refuses to overwrite such a change. The update is then marked failed, and the next launch reports it, so the user's write is never lost or silently rebased.
- **Other plugins** that read or write the worktree from their own hooks.

So the brief old-tree view is limited to what the user sees in Paseo's UI, plus the narrow write race described above. Execution against the old tree cannot happen.

**The pod during the update.** The background `reset --keep` is daemon-side Git writing in the claimed checkout's admin directory, which the pod can also write. From v0.8.10, `runSafeGit` refuses to run while that metadata contains a symlink, and the check could race a pod adding one afterwards. That race needs code running in the pod, and none runs before the update finishes: a warm pod runs nothing from the repository, and every launch in the claimed workspace, setup included, waits at the gate above.

A transient failure, such as a lock held by Paseo's own Git, is retried for about 4 seconds, which is within the gate's 10-second wait. If it still fails, the launch reports the real error. The next launch retries by itself if the checkout is still exactly as claimed. Only an actual change in the checkout (an edit, a commit, a moved branch) needs the manual `git reset --keep`.

### Paseo 0.18 workaround, and its risks

Everything above works on 0.18, except that the branch is briefly on the old commit while Paseo already considers the workspace created. The risks:

- **Paseo's own reads in that window.** The workspace's file views, Git status and diff against the base show the old tree for up to the checkout time, after which they refresh. Paseo's setup reads `paseo.json` and `.paseo/` from the checkout. To keep the old config from deciding which scripts run, `create` falls back to today's synchronous update when `git diff --quiet <old> <new> -- paseo.json .paseo` reports a change.
- **Commands that bypass the hooks.** Paseo's own Git operations (status, commit UI) and any non-plugin launch path are not gated. A user commit made in the UI during the window would land on the old base; `reset --keep` refuses rather than lose it, and the update is marked failed with an explicit error.
- **Index lock contention.** Paseo's own `git status` can hold `index.lock` briefly. `reset --keep` retries.

These risks are small, but they are real. The upstream API below removes them.

### Upstream Paseo proposal (core)

Either of these two changes makes the flow clean:

1. **Asynchronous adoption.** `PluginWorktreeCreateResult` gains `ready?: Promise<void>`. Paseo adopts and registers the workspace, and emits `workspace.create.after` with the workspace ID right away. It shows the workspace as "preparing" and waits on `ready` before it reads the project config, runs setup, opens terminals or agents, or shows file views. If `ready` rejects, Paseo marks workspace creation failed and cleans up as it does today. The plugin then never exposes the old commit, and the hook gate becomes a backstop.
2. **Workspace ID in `create`.** `PluginWorktreeCreateInput` gains `workspaceId`, which Paseo already generates before creation (`wks_*`). The manager can then claim the pod itself, in parallel with the checkout, before returning the path at the new commit. Paseo's flow is unchanged, and the parallel window covers the pod claim and session activation, which are the slow part.

Option 1 is preferred. Option 2 is smaller and covers the main cost, because the pod claim and slot activation take seconds while the checkout takes under a second.

Combined with [worktree reservations](paseo-worktree-reservations.md), this needs no parking and no hook gate.

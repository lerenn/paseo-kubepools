# Proposal: launch hooks that can wait for long workspace preparation

Status: proposal for Paseo core. Not filed upstream.

## Problem

A plugin sometimes has to prepare a new workspace before anything may run in it, and that can take minutes. The KubePools plugin runs a configured daemon-side setup, such as `asdev worktree adopt` creating worktrees for 46 submodules, before a workspace may run anything in the workspace. The first agent of a new workspace usually starts seconds after the workspace is created, while that setup is still running.

Paseo 0.18 gives the plugin no way to make that first launch wait:

- every launch hook (`agent.open.before`, `terminal.create.before`, `command.run.before`) is a plugin request with a fixed 30 s timeout (`REQUEST_TIMEOUT_MS` in `server/plugins/runtime.js`). There is no async, deferred or extendable variant, and no way to ask Paseo to retry;
- the plugin can delay inside the launch wrap, because the wrap is the process Paseo starts, but providers time out a slow harness start themselves. Codex's app-server start gives up after 3 attempts of 30 s;
- worktree-manager requests get 120 s, which is still too short, and cover only checkouts the plugin creates.

So the plugin waits in the hook, then waits in the wrap as long as the provider tolerates. A Codex agent started too early fails with "workspace setup still running", and the user has to send the message again.

## Proposal

Let a launch hook defer the launch instead of answering within 30 s:

```ts
server.addHook("agent.open.before", async ({ request }, { defer }) => {
  if (setupPending(request.workspaceId)) {
    // Paseo shows the reason in the agent's tab and starts the agent when the promise resolves,
    // or shows the error when it rejects. No provider timeout runs meanwhile.
    return defer({ reason: "Workspace setup in progress", until: setupPromise(request.workspaceId), timeoutMs: 30 * 60_000 });
  }
  …
});
```

- `defer` is available to `agent.open.before`, `terminal.create.before` and `command.run.before`.
- While deferred, Paseo shows the reason, with the elapsed time, where the agent or terminal would appear, and queues the user's first message.
- When `until` resolves, Paseo re-runs the hook chain for that launch (the plugin may return a wrap then), and starts the provider. Its own startup timeouts begin only now.
- When `until` rejects or `timeoutMs` passes, the launch fails with the rejection's message.
- Cancelling the agent or archiving the workspace cancels the deferral.
- A daemon restart drops deferrals. The next launch asks the plugin again.

A smaller alternative: let a plugin mark a workspace "preparing" with a message, through the plugin SDK. While preparing, Paseo holds launches for that workspace (agents, terminals, scripts) and shows the message, then starts them when the plugin marks it ready.

## Compatibility

Both are opt-in. Hooks that don't defer behave as today.

# Proposal: tell plugins why an agent's process ended

Status: draft, not filed upstream.

## Problem

A plugin that wraps an agent's harness, such as this one, which runs it in a Kubernetes pod, knows when that environment dies. Paseo only sees the harness exit. In Paseo 0.18 the plugin gets `agent.turn.after` with `outcome: {kind: "failed", error}`. That error is generic: an OOM kill, an eviction, a network drop and a provider error all look the same. So the plugin has to ask its own backend whether the environment died and correlate by time. Reopening the agent with `reload()` also has to fit within the 30-second `agent.open.before` budget, so a cold start that needs longer fails the reopen, and the plugin retries on its own timer.

## Proposed

1. **Exit cause on failed turns.** Add `process?: { exitCode: number | null; signal: string | null }` to `PluginTurnOutcome` when the harness process ended during the turn. The plugin then knows immediately that the environment went away, without polling its backend.
2. **Transient launch failures.** Let an `agent.open.before` hook return `{ retryAfterMs }` (or throw a typed `TransientLaunchError`). Paseo then retries the open itself, up to a bound, and shows "Starting workspace…" instead of failing the open after 30 seconds.
3. **"Continue" as a first-class action.** `agent.resume({ notice })`: reopen the session and append a system notice that the agent sees on its next turn, without starting a turn when the user hasn't asked. This replaces the plugin's `send()` of a user-visible message, and removes the race between the plugin's "has the user sent anything" check and its send.

## Today's workaround (this plugin, v0.8.15)

The plugin works within 0.18's limits:
- On a failed turn in a pool-backed workspace, it asks the controller for the workspace's last pod failure, retrying briefly while the pod status catches up.
- It records the dead pod's UID on the agent's metadata, so the continue happens once per crash, even across daemon restarts.
- It calls `reload()`, retrying for up to about a minute.
- If no turn started in the meantime and none is active, it sends one short continue message.

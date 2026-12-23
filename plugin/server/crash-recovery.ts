import type { InstanceFailure } from "./controller.js";

// "OOMKilled in main (limit 6Gi)", as the controller describes it.
export function describeFailure(failure: InstanceFailure): string {
  // Not a failure: the operator changed the pool, and the pod was replaced to apply it.
  if (failure.reason === "PoolChanged") return "pool changed";
  if (failure.reason === "SandboxUpdated") return "controller release updated";
  const where = failure.container ? ` in ${failure.container}` : "";
  if (failure.likelyOOM) return `Killed${where} (exit code 137, likely out of memory; limit ${failure.limit})`;
  const detail = failure.limit ? ` (limit ${failure.limit})`
    : failure.exitCode !== undefined && failure.reason !== "OOMKilled" ? ` (exit code ${failure.exitCode})` : "";
  return `${failure.reason}${where}${detail}${failure.message ? `: ${failure.message}` : ""}`;
}

export const continueMessage = (failure: InstanceFailure) =>
  (failure.reason === "PoolChanged" ? "The workspace was restarted because its pool changed."
    : failure.reason === "SandboxUpdated" ? "The workspace was restarted after a controller update."
    : `The workspace pod restarted (${describeFailure(failure)}).`) +
  " Running processes and Docker containers were lost. Continue where you left off.";

export const gatewayResumeMessage = "Resume work. The workspace gateway connection dropped during your previous turn. " +
  "Check the current workspace state before continuing, since some steps may already have completed. " +
  "Verify that any services your task depends on are healthy, and restart them only if needed.";

const codexKilled = /^(?:\[System Error\] )?Codex app-server exited with code 137(?: and signal (?:null|SIGKILL))?[ \t]*$/m;
export const killedResumeMessage = "Resume work. Codex exited with code 137. Check what already completed before retrying any interrupted operation. " +
  "Memory pressure is possible. Check available memory and reduce concurrency if needed.";

const gatewayRecoveryKey = "kubernetesSandbox.gatewayRecovery";
const gatewayRecoveryCooldownMs = 120_000;
const workspaceDisconnect = /^Lost the connection to the workspace\.[ \t]*$/m;
const gatewayDisconnect = /^(?:sandbox-exec|KubePools): (?:connection to the Gateway failed(?: \(ERR_HTTP2_STREAM_ERROR\))?|could not reach the Gateway(?: \(E(?:CONNRESET|PIPE|TIMEDOUT)\))?|the Gateway closed the stream early)\s*$/m;

// Stored on the agent: the dead pod it was already continued after, so a crash is handled once,
// across daemon restarts.
export const continuedKey = "kubernetesSandbox.continuedAfter";

// The part of Paseo's agent handle this needs.
export interface AgentControl {
  readonly activeTurn: unknown;
  readonly archivedAt?: unknown;
  refresh(): Promise<unknown>;
  reload(): Promise<unknown>;
  send(text: string): Promise<void>;
  setMetadata(patch: Record<string, string>): Promise<void>;
}

export interface FailedAgent {
  id: string;
  workspaceId: string | null;
  background: boolean;
  metadata: Record<string, unknown>;
}

// Reopen an agent after a workspace pod failure or gateway disconnect and resume its turn once.
export function createCrashRecovery(options: {
  // The most recent Pod failure, if any. Local workspaces have no Pod.
  lastFailure(workspaceId: string): Promise<InstanceFailure | undefined>;
  memoryDiagnostics?: (workspaceId: string) => Promise<string | undefined>;
  workspaceReady?: (workspaceId: string) => Promise<boolean | "blocked">;
  log?: (message: string) => void;
  now?: () => number;
  // A pod that just died may not show it yet; reopening may outlast one launch hook's budget.
  confirmDelaysMs?: number[];
  reloadDelaysMs?: number[];
  // A crash further than this from the turn's failure did not end that turn.
  nearMs?: number;
}) {
  const log = options.log ?? ((message: string) => console.error(message));
  const now = options.now ?? Date.now;
  const confirmDelays = options.confirmDelaysMs ?? [0, 3_000, 10_000];
  const reloadDelays = options.reloadDelaysMs ?? [0, 5_000, 15_000, 30_000, 60_000];
  const nearMs = options.nearMs ?? 2 * 60_000;
  const wait = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));
  // Turns started per agent: a turn started after the crash means the user (or something else) moved on.
  const turns = new Map<string, number>();
  // Recent restarts and kept crashes per workspace, for the workspace badges. Filled from what the
  // daemon already sees (launches, refused launches, failed turns); never polled from controllers.
  const restarts = new Map<string, { failure: InstanceFailure; at: number; kept: boolean }>();
  const shownMs = 10 * 60_000;
  const note = (workspaceId: string, failure: InstanceFailure, kept: boolean) => {
    const at = Date.parse(failure.at ?? "");
    restarts.set(workspaceId, { failure, at: Number.isFinite(at) ? at : now(), kept });
  };
  const reconnecting = new Map<string, string>();
  const running = new Set<string>();

  // The workspace's pod failure that ended a turn which failed at `failedAt`: the pod stopped around
  // then. An idle agent whose later turn fails for another reason is not told about an older crash.
  async function confirmed(workspaceId: string, failedAt: number) {
    for (const delay of confirmDelays) {
      if (delay) await wait(delay);
      const failure = await options.lastFailure(workspaceId).catch(() => undefined);
      const stopped = Date.parse(failure?.finishedAt ?? failure?.at ?? "");
      if (failure && (!Number.isFinite(stopped) || Math.abs(failedAt - stopped) <= nearMs)) return failure;
    }
    return undefined;
  }

  async function recover(agent: FailedAgent, control: AgentControl, turnId: string | null, message: string) {
    // The baseline is taken when the turn failed: a message sent while the crash is confirmed counts.
    const blocked = /no rollout found for thread id|Workspace recovery blocked\./i;
    if (blocked.test(message)) {
      log(`KubePools: recovery blocked for agent ${agent.id}. Verify the session writer and persisted Codex rollout.`);
      return;
    }
    const failedAt = now();
    const turnsAtCrash = turns.get(agent.id) ?? 0;
    const movedOn = () => (turns.get(agent.id) ?? 0) !== turnsAtCrash;
    const disconnected = workspaceDisconnect.test(message) || gatewayDisconnect.test(message);
    if (disconnected) reconnecting.set(agent.id, agent.workspaceId!);
    const failure = await confirmed(agent.workspaceId!, failedAt);
    if (movedOn()) return;
    const killed = codexKilled.test(message);
    if (!failure && !disconnected && !killed) return;
    if (!failure && killed) {
      // Only a configured KubePools workspace can supply this diagnostic.
      const summary = await options.memoryDiagnostics?.(agent.workspaceId!).catch(() => undefined);
      if (summary === undefined || !options.workspaceReady || movedOn()) return;
      log(`KubePools: Codex exit 137 in workspace ${agent.workspaceId}, agent ${agent.id}. ${summary}. OOM unconfirmed.`);
    }
    // A pod kept by the crash-loop guard is shown; launches will report why they fail.
    if (failure?.replaced === false) {
      note(agent.workspaceId!, failure, true);
      return;
    }
    const crash = failure && (failure.podUid ?? failure.at ?? describeFailure(failure));
    if (failure) {
      if (agent.metadata[continuedKey] === crash) return;
      log(`KubePools: the workspace of workspace ${agent.workspaceId} ` +
        `${failure.reason === "PoolChanged" ? "was replaced (pool changed)"
          : failure.reason === "SandboxUpdated" ? "was replaced (controller updated)" : `failed (${describeFailure(failure)})`}; reopening agent ${agent.id}.`);
    } else {
      const previous = agent.metadata[gatewayRecoveryKey];
      if (typeof previous === "string") {
        const separator = previous.indexOf(":");
        const attemptedAt = Number(previous.slice(0, separator));
        if (turnId && previous.slice(separator + 1) === turnId) return;
        if (failedAt - attemptedAt < gatewayRecoveryCooldownMs) {
          if (killed) log(`KubePools: exit 137 during recovery cooldown for workspace ${agent.workspaceId}. Possible memory pressure. Automatic retry suppressed.`);
          return;
        }
      }
      // Persist before trying so duplicate notifications and rapid failures of the resume turn
      // cannot start an automatic recovery loop, even across a daemon restart.
      await control.setMetadata({ [gatewayRecoveryKey]: `${failedAt}:${turnId ?? ""}` });
      if (killed) reconnecting.set(agent.id, agent.workspaceId!);
      else log(`KubePools: gateway stream lost for workspace ${agent.workspaceId}; reopening agent ${agent.id}.`);
    }
    let reopened = false;
    const delays = failure ? reloadDelays : options.reloadDelaysMs ?? [0, 4_000, 8_000, 16_000, 32_000, 64_000];
    for (const delay of delays) {
      if (delay) await wait(delay);
      // reload() interrupts a running turn: never one the user started meanwhile. A turn still shown
      // as active may only be the failed one not yet settled, so wait for the next attempt.
      if (movedOn()) break;
      if (!failure && options.workspaceReady) {
        const ready = await options.workspaceReady(agent.workspaceId!).catch(() => false);
        if (movedOn()) break;
        if (ready === "blocked") {
          log(`KubePools: recovery blocked for workspace ${agent.workspaceId}. Previous session writer termination is unconfirmed.`);
          return;
        }
        if (!ready) continue;
      }
      const refreshed = await control.refresh().catch(() => null);
      if (movedOn() || control.archivedAt) break;
      if (refreshed === null) continue;
      if (control.activeTurn) continue;
      try {
        if (await control.reload() === null) continue;
        reopened = true;
        break;
      } catch (error) {
        if (error instanceof Error && blocked.test(error.message)) {
          log(`KubePools: recovery blocked for agent ${agent.id}. Verify the session writer and persisted Codex rollout.`);
          return;
        }
        log(`KubePools: could not reopen agent ${agent.id} yet: ${error instanceof Error ? error.message : String(error)}`);
      }
    }
    if (!reopened) {
      if (!movedOn() && !control.archivedAt) {
        log(`KubePools: agent ${agent.id} did not reopen within the recovery retry budget.`);
      }
      return;
    }
    const refreshed = await control.refresh().catch(() => null);
    // Only an agent whose turn the crash ended, and only while nobody has moved it on since.
    if (refreshed === null || control.archivedAt || control.activeTurn || movedOn()) {
      log(`KubePools: agent ${agent.id} is unavailable or has moved on; skipping the recovery prompt.`);
      return;
    }
    if (!failure && (killed || now() - failedAt >= gatewayRecoveryCooldownMs)) {
      await control.setMetadata({ [gatewayRecoveryKey]: `${now()}:${turnId ?? ""}` });
      if (movedOn() || control.archivedAt || control.activeTurn) return;
    }
    await control.send(failure ? continueMessage(failure) : killed ? killedResumeMessage : gatewayResumeMessage);
    if (crash) await control.setMetadata({ [continuedKey]: crash });
    log(`KubePools: asked agent ${agent.id} to continue after the interruption.`);
  }

  return {
    isReconnecting(workspaceId: string) {
      return [...reconnecting.values()].includes(workspaceId);
    },
    turnStarted(agentId: string) { reconnecting.delete(agentId); turns.set(agentId, (turns.get(agentId) ?? 0) + 1); },
    turnFailed(agent: FailedAgent, control: AgentControl, turnId: string | null = null, message = ""): Promise<void> {
      if (agent.background || !agent.workspaceId || running.has(agent.id)) return Promise.resolve();
      running.add(agent.id);
      return recover(agent, control, turnId, message).catch((error) => {
        log(`KubePools: could not continue agent ${agent.id} after the interruption: ` +
          `${error instanceof Error ? error.message : String(error)}`);
      }).finally(() => { reconnecting.delete(agent.id); running.delete(agent.id); });
    },
    // A launch replaced a dead pod.
    restarted(workspaceId: string, failure: InstanceFailure) {
      restarts.set(workspaceId, { failure, at: now(), kept: false });
      log(`KubePools: workspace restarted for workspace ${workspaceId}: ${describeFailure(failure)}.`);
    },
    // A launch was refused: the replacement crashed too and the controller kept it.
    crashKept(workspaceId: string, failure: InstanceFailure) {
      if (restarts.get(workspaceId)?.kept !== true) {
        log(`KubePools: the workspace of workspace ${workspaceId} crashed again and was kept: ${describeFailure(failure)}.`);
      }
      note(workspaceId, failure, true);
    },
    // Every workspace's restart (shown for 10 minutes) or kept crash (shown until a launch succeeds),
    // in one call for all badges.
    recentRestarts() {
      const result: Record<string, { reason: string; short: string; at: string; kept: boolean }> = {};
      for (const [workspaceId, { failure, at, kept }] of restarts) {
        if (!kept && now() - at > shownMs) {
          restarts.delete(workspaceId);
          continue;
        }
        const short = failure.reason === "PoolChanged" ? "pool changed"
          : failure.reason === "SandboxUpdated" ? "controller updated" : failure.likelyOOM ? "likely OOM" : failure.reason;
        result[workspaceId] = { reason: describeFailure(failure), short, at: new Date(at).toISOString(), kept };
      }
      return result;
    },
    // A launch succeeded: a kept crash is over.
    launched(workspaceId: string) {
      if (restarts.get(workspaceId)?.kept) restarts.delete(workspaceId);
    },
    // The workspace was stopped or the workspace archived: nothing to show any more.
    forget(workspaceId: string) { restarts.delete(workspaceId); },
  };
}

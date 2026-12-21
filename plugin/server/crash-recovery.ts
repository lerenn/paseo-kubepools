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

const gatewayRecoveryKey = "kubernetesSandbox.gatewayRecovery";
const gatewayRecoveryCooldownMs = 120_000;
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
  // The workspace's workspace failure, if its pod died recently; undefined for unworkspaces in pools.
  lastFailure(workspaceId: string): Promise<InstanceFailure | undefined>;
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
    const failedAt = now();
    const turnsAtCrash = turns.get(agent.id) ?? 0;
    const movedOn = () => (turns.get(agent.id) ?? 0) !== turnsAtCrash;
    const failure = await confirmed(agent.workspaceId!, failedAt);
    if (movedOn()) return;
    if (!failure && !gatewayDisconnect.test(message)) return;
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
        if ((turnId && previous.slice(separator + 1) === turnId) ||
            failedAt - attemptedAt < gatewayRecoveryCooldownMs) return;
      }
      // Persist before trying so duplicate notifications and rapid failures of the resume turn
      // cannot start an automatic recovery loop, even across a daemon restart.
      await control.setMetadata({ [gatewayRecoveryKey]: `${failedAt}:${turnId ?? ""}` });
      log(`KubePools: gateway stream lost for workspace ${agent.workspaceId}; reopening agent ${agent.id}.`);
    }
    let reopened = false;
    for (const delay of reloadDelays) {
      if (delay) await wait(delay);
      // reload() interrupts a running turn: never one the user started meanwhile. A turn still shown
      // as active may only be the failed one not yet settled, so wait for the next attempt.
      if (movedOn()) break;
      const refreshed = await control.refresh().catch(() => null);
      if (movedOn() || control.archivedAt) break;
      if (refreshed === null) continue;
      if (control.activeTurn) continue;
      try {
        if (await control.reload() === null) continue;
        reopened = true;
        break;
      } catch (error) {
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
    await control.send(failure ? continueMessage(failure) : gatewayResumeMessage);
    if (crash) await control.setMetadata({ [continuedKey]: crash });
    log(`KubePools: asked agent ${agent.id} to continue after the interruption.`);
  }

  return {
    turnStarted(agentId: string) { turns.set(agentId, (turns.get(agentId) ?? 0) + 1); },
    turnFailed(agent: FailedAgent, control: AgentControl, turnId: string | null = null, message = ""): Promise<void> {
      if (agent.background || !agent.workspaceId || running.has(agent.id)) return Promise.resolve();
      running.add(agent.id);
      return recover(agent, control, turnId, message).catch((error) => {
        log(`KubePools: could not continue agent ${agent.id} after the interruption: ` +
          `${error instanceof Error ? error.message : String(error)}`);
      }).finally(() => running.delete(agent.id));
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

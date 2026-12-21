import { randomUUID } from "node:crypto";
import type { PaseoAgentHandle } from "@getpaseo/client";

export const resumeWorkMessage = "Resume work. A pool controller update interrupted your previous turn. " +
  "Check the current workspace state before continuing, since some steps may already have completed. " +
  "Verify that any services your task depends on are healthy, and restart them only if needed.";

type Agent = Pick<PaseoAgentHandle, "archivedAt" | "workspaceId" | "send" | "status"> & {
  activeTurn: { turnId: string } | null;
  refresh(): Promise<unknown>;
  reload(options: { requestId: string }): Promise<unknown>;
};
type Drain = { since: number; clearedAt?: number };
type Session = {
  workspaceId: string;
  generation: number;
  idleAttempt?: Drain;
  reopenAfterDrain?: Drain;
  observedTurn?: string;
  interrupted?: Drain;
};

// Allow for the interval between a controller giving up leadership and the first status poll.
const observationLagMs = 15_000;

export function createControllerHandoff(options: {
  draining(workspaceId: string): Promise<boolean>;
  agent(id: string): Agent;
  deadlineMs(): Promise<number | undefined>;
  now?: () => number;
  log?: (error: unknown) => void;
}) {
  const now = options.now ?? Date.now;
  const agents = new Map<string, Session>();
  const pending = new Set<string>();
  const reopening = new Set<string>();
  const drains = new Map<string, Drain>();
  let deadlineMs: number | undefined;
  let stopped = false;

  async function reconcile(id: string, entry: Session, drain: Drain) {
    const agent = options.agent(id);
    const generation = entry.generation;
    const current = () => !stopped && agents.get(id) === entry && entry.generation === generation;
    if (!await agent.refresh() || agent.archivedAt || agent.workspaceId !== entry.workspaceId || !current()) return;
    if (drain.clearedAt === undefined && agent.activeTurn) {
      entry.observedTurn = agent.activeTurn.turnId;
      return;
    }
    const resume = entry.interrupted === drain;
    if (agent.activeTurn || (resume && drain.clearedAt === undefined)) return;
    const retryIdle = entry.reopenAfterDrain === drain && drain.clearedAt !== undefined;
    if (!resume && !retryIdle && (entry.idleAttempt === drain || drain.clearedAt !== undefined || agent.status !== "idle")) return;

    entry.idleAttempt = drain;
    // The controller owns the deadline. The plugin reloads only when the agent is idle.
    if (!resume) entry.reopenAfterDrain = drain;
    reopening.add(id);
    try {
      if (!await agent.reload({ requestId: randomUUID() })) return;
    } finally {
      reopening.delete(id);
    }
    if (!current()) return;
    entry.reopenAfterDrain = undefined;
    if (!resume) return;
    if (!await agent.refresh() || !current() || agent.archivedAt || agent.activeTurn) return;
    // Consume this before sending so a response lost after dispatch cannot duplicate the prompt.
    entry.interrupted = undefined;
    await agent.send(resumeWorkMessage);
  }

  return {
    reopening: (id: string) => reopening.has(id),
    track(id: string, workspaceId: string) {
      if (agents.get(id)?.workspaceId !== workspaceId) agents.set(id, { workspaceId, generation: 0 });
    },
    turnStarted(id: string) {
      const entry = agents.get(id);
      if (entry) {
        entry.generation++;
        entry.interrupted = undefined;
        entry.reopenAfterDrain = undefined;
        entry.observedTurn = undefined;
      }
    },
    turnFailed(id: string, turnId: string | null, message: string) {
      const entry = agents.get(id);
      const drain = entry && drains.get(entry.workspaceId);
      if (!entry || !drain || deadlineMs === undefined || !turnId || entry.observedTurn !== turnId ||
          now() - drain.since < deadlineMs - observationLagMs ||
          (drain.clearedAt !== undefined && now() - drain.clearedAt > observationLagMs) ||
          !/sandbox-exec|KubePools:|closed the stream|lost the connection to the (?:sandbox|workspace)|app-server.*(exited|closed)/i.test(message)) return false;
      entry.interrupted = drain;
      return true;
    },
    forget(workspaceId: string) {
      drains.delete(workspaceId);
      for (const [id, entry] of agents) if (entry.workspaceId === workspaceId) agents.delete(id);
    },
    async poll() {
      if (stopped) return;
      deadlineMs = await options.deadlineMs();
      if (deadlineMs === undefined) {
        drains.clear();
        return;
      }
      const workspaces = new Map<string, string[]>();
      for (const [id, { workspaceId }] of agents) {
        const ids = workspaces.get(workspaceId) ?? [];
        ids.push(id);
        workspaces.set(workspaceId, ids);
      }
      await Promise.all([...workspaces].map(async ([workspaceId, ids]) => {
        try {
          const draining = await options.draining(workspaceId);
          if (stopped) return;
          let drain = drains.get(workspaceId);
          if (draining && (!drain || drain.clearedAt !== undefined)) {
            drain = { since: now() };
            drains.set(workspaceId, drain);
          }
          if (!drain) return;
          if (!draining) drain.clearedAt ??= now();
          for (const id of ids) {
            const entry = agents.get(id);
            if (entry?.workspaceId !== workspaceId || pending.has(id)) continue;
            if (drain.clearedAt !== undefined && entry.interrupted !== drain && entry.reopenAfterDrain !== drain) continue;
            pending.add(id);
            void reconcile(id, entry, drain).catch(options.log ?? console.error).finally(() => pending.delete(id));
          }
        } catch (error) {
          options.log?.(error);
        }
      }));
    },
    stop() {
      stopped = true;
      agents.clear();
      drains.clear();
    },
  };
}

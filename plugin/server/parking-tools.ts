import { z } from "zod";
import { defineAgentTool, type AgentToolContext } from "@getpaseo/plugin/server";
import {
  parkingQuery, parkWorkspace, type ParkingAction, type ParkingChange, type ParkingQuery, type ParkingStatus,
} from "../shared/parking.js";

// A client-supplied workspace ID or project label alone never grants access.
// Require a single attached child on this daemon, including hidden agents.
async function assertChild({ agent, paseo, signal }: AgentToolContext, id: string, change: boolean, interrupt = false) {
  signal.throwIfAborted();
  const denied = "Parking requires a separate workspace owned by one direct child on this host.";
  if (!agent.id || !agent.workspaceId || agent.workspaceId === id) throw new Error(denied);
  const [host, source, target] = await Promise.all([
    paseo.hosts.list(), paseo.workspaces.ref(agent.workspaceId).refresh(), paseo.workspaces.ref(id).refresh(),
  ]);
  if (!host.self.serverId || !source?.projectId || source.id !== agent.workspaceId || source.archivingAt ||
      target?.id !== id || target.projectId !== source.projectId || target.archivingAt) throw new Error(denied);

  let found: { agentId: string; status: string; durable: boolean; pin: string } | undefined;
  let cursor: string | undefined;
  do {
    const { entries, pageInfo } = await paseo.agents.list({
      scope: "active", includeBackground: true, filter: { includeInternal: true }, page: { limit: 100, cursor }, signal,
    });
    for (const { agent: owner } of entries) {
      if (owner.workspaceId !== id) continue;
      if (found || !owner.id || owner.archivedAt || owner.labels["paseo.parent-agent-id"] !== agent.id ||
          owner.labels["paseo.parent-server-id"] !== host.self.serverId) throw new Error(denied);
      const durable = !!owner.persistence?.sessionId && owner.persistence.provider === owner.provider &&
        !owner.lastError && owner.attentionReason !== "error";
      if (change) {
        // Paseo 0.21 adds queue and subscription counters to the 0.18 snapshot.
        const snapshot: typeof owner & { nextTurnPending?: boolean; waitingOn?: number } = owner;
        const resumable = owner.status === "closed" && durable;
        if (interrupt && (snapshot.waitingOn !== 0 || owner.backgroundWork?.count !== 0)) {
          throw new Error("Cannot verify outstanding work on this host. Do not interrupt.");
        }
        if ((owner.status !== "idle" && !resumable) || owner.activeTurn || owner.backgroundWork?.count ||
            snapshot.nextTurnPending || snapshot.waitingOn || owner.pendingPermissions.length || owner.providerUnavailable) {
          throw new Error("The child agent must be idle or durably closed with no pending work.");
        }
      }
      found = { agentId: owner.id, status: owner.status, durable,
        pin: JSON.stringify([host.self.serverId, target.projectId, owner.id, owner.updatedAt, owner.status, owner.provider, owner.persistence?.sessionId]) };
    }
    cursor = pageInfo.nextCursor ?? undefined;
    if (pageInfo.hasMore && !cursor) throw new Error(denied);
  } while (cursor);
  if (!found) throw new Error(denied);
  signal.throwIfAborted();
  return found;
}

type Request = (context: AgentToolContext, ...args:
  ["status", ParkingQuery, true?] | [ParkingAction, ParkingChange, () => Promise<void>]) => Promise<ParkingStatus>;

export function parkingTools(request: Request) {
  function result(status: ParkingStatus) {
    return { text: JSON.stringify(status), structuredContent: status };
  }
  const status = defineAgentTool({
    name: "kubepools_parking_status",
    description: "Read a direct child's current parking status. Supply operationId only to check a prior operation. A receipt never authorizes a change.",
    input: parkingQuery,
    async execute({ workspaceId, operationId }, context) {
      await assertChild(context, workspaceId, false);
      return result(await request(context, "status", { workspaceId, operationId }, operationId ? undefined : true));
    },
  });
  const preflight = defineAgentTool({
    name: "kubepools_parking_preflight",
    description: "Read-only check before a caller-side Paseo kill_agent for an authorized park blocked by a verified idle provider. " +
      "Hold exclusive dispatch, verify a durable checkpoint and independently exclude jobs, pending writes, forwards and other activity. " +
      "Never infer the cause from activity_unverified. This check is not a lock.",
    input: parkingQuery.pick({ workspaceId: true }).extend({
      agentId: z.uuid(), checkpointVerified: z.literal(true), dispatchPaused: z.literal(true), providerOnly: z.literal(true),
    }),
    async execute({ workspaceId, agentId }, context) {
      const child = await assertChild(context, workspaceId, true, true);
      if (child.agentId !== agentId || !child.durable || child.status !== "idle") {
        throw new Error("Expected the exact idle child with a saved provider session.");
      }
      const current = await request(context, "status", { workspaceId }, true);
      if (current.state !== "running" || current.holdReason !== "activity_unverified" || current.canPark ||
          (await assertChild(context, workspaceId, true, true)).pin !== child.pin) {
        throw new Error("Do not interrupt. Refresh ownership and parking status.");
      }
      const advice = { agentId, workspaceId, observed: "idle",
        next: "Keep dispatch paused. If still exclusive and unchanged, call kill_agent once for that UUID on this host. " +
          "Verify closed and saved, then refresh parking status. Never retry an uncertain close." };
      return { text: JSON.stringify(advice), structuredContent: advice };
    },
  });
  const change = (action: ParkingAction) => defineAgentTool({
    name: "kubepools_" + action,
    description: (action === "park"
      ? "Park an idle or durably closed direct child's workspace. Stops temporary jobs and discards ephemeral files. Preserve work first."
      : "Requeue an idle or durably closed direct child's parked workspace. Wait for running before prompting the same child to resume. Paused jobs stay paused.") +
      " Require current eligibility, expectedRevision from kubepools_parking_status and a fresh UUID v4 operationId. On uncertainty check that ID, never repeat the write.",
    input: parkWorkspace.input,
    async execute(input, context) {
      const child = await assertChild(context, input.workspaceId, true);
      const current = await request(context, "status", { workspaceId: input.workspaceId }, true);
      if (current.revision !== input.expectedRevision || !(action === "park" ? current.canPark : current.canRequeue)) {
        throw new Error("Workspace is not eligible at that revision. Refresh parking status.");
      }
      return result(await request(context, action, input, async () => {
        if ((await assertChild(context, input.workspaceId, true)).pin !== child.pin) {
          throw new Error("The child session changed. Refresh parking status.");
        }
      }));
    },
  });
  return [status, change("park"), change("requeue"), preflight];
}

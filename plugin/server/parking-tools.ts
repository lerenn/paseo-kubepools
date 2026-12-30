import { defineAgentTool, type AgentToolContext } from "@getpaseo/plugin/server";
import {
  parkingQuery, parkWorkspace, type ParkingAction, type ParkingChange, type ParkingQuery, type ParkingStatus,
} from "../shared/parking.js";

// A client-supplied workspace ID or project label alone never grants access.
// Require a single attached child on this daemon, including hidden agents.
async function assertChild({ agent, paseo, signal }: AgentToolContext, id: string, change: boolean) {
  signal.throwIfAborted();
  const denied = "Parking requires a separate workspace owned by one direct child on this host.";
  if (!agent.id || !agent.workspaceId || agent.workspaceId === id) throw new Error(denied);
  const [host, source, target] = await Promise.all([
    paseo.hosts.list(), paseo.workspaces.ref(agent.workspaceId).refresh(), paseo.workspaces.ref(id).refresh(),
  ]);
  if (!host.self.serverId || !source?.projectId || source.id !== agent.workspaceId || source.archivingAt ||
      target?.id !== id || target.projectId !== source.projectId || target.archivingAt) throw new Error(denied);

  let found = false;
  let cursor: string | undefined;
  do {
    const { entries, pageInfo } = await paseo.agents.list({
      scope: "active", includeBackground: true, filter: { includeInternal: true }, page: { limit: 100, cursor }, signal,
    });
    for (const { agent: owner } of entries) {
      if (owner.workspaceId !== id) continue;
      if (found || owner.archivedAt || owner.labels["paseo.parent-agent-id"] !== agent.id ||
          owner.labels["paseo.parent-server-id"] !== host.self.serverId) throw new Error(denied);
      if (change && (owner.status !== "idle" || owner.activeTurn || owner.backgroundWork?.count ||
          owner.pendingPermissions.length)) throw new Error("The child agent must be idle with no pending work.");
      found = true;
    }
    cursor = pageInfo.nextCursor ?? undefined;
    if (pageInfo.hasMore && !cursor) throw new Error(denied);
  } while (cursor);
  if (!found) throw new Error(denied);
  signal.throwIfAborted();
}

type Request = (context: AgentToolContext, ...args:
  ["status", ParkingQuery, true?] | [ParkingAction, ParkingChange]) => Promise<ParkingStatus>;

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
  const change = (action: ParkingAction) => defineAgentTool({
    name: "kubepools_" + action,
    description: (action === "park"
      ? "Park an idle direct child's workspace. Stops temporary jobs and discards ephemeral files. Preserve work first."
      : "Requeue an idle direct child's parked workspace. Paused jobs stay paused.") +
      " Require current eligibility, expectedRevision from kubepools_parking_status and a fresh UUID v4 operationId. On uncertainty check that ID, never repeat the write.",
    input: parkWorkspace.input,
    async execute(input, context) {
      await assertChild(context, input.workspaceId, true);
      const current = await request(context, "status", { workspaceId: input.workspaceId }, true);
      if (current.revision !== input.expectedRevision || !(action === "park" ? current.canPark : current.canRequeue)) {
        throw new Error("Workspace is not eligible at that revision. Refresh parking status.");
      }
      await assertChild(context, input.workspaceId, true);
      return result(await request(context, action, input));
    },
  });
  return [status, change("park"), change("requeue")];
}

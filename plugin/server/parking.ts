import { parkingTools } from "./parking-tools.js";
import type { PluginHandlerContext, PluginServerContext, PluginSettings } from "@getpaseo/plugin/server";
import { withWorkspaceExecution } from "../shared/execution.js";
import {
  parkingLookup, parkWorkspace, requeueWorkspace, checkReceipt, type ParkingAction, type ParkingChange,
  type ParkingQuery, type ParkingStatus,
} from "../shared/parking.js";
import { isConfigured, workspaceRoute, type settingsSchema } from "../shared/settings.js";
import { parkingRequest, pools } from "./controller.js";

type Routing = {
  attachProjects?: (paseo: PluginHandlerContext["paseo"]) => void;
  settings: PluginSettings<typeof settingsSchema>;
  reserve: () => () => void;
  unavailable: (id: string) => boolean;
  busy: (id: string) => boolean;
};

type Pending = ParkingChange & { action: ParkingAction; route: string };

// The daemon owns the connection and assignment. The Gateway checks the
// resulting preconditions against the saved route and current grants on every call.
export function registerParking(server: PluginServerContext, routing: Routing) {
  const changing = new Map<string, string>();
  const stopping = new Set<string>();
  const pending = new Map<string, Pending>();
  const parked = new Set<string>();
  const submitted = new Set<string>();
  // Invalidate outstanding observations even if a change finishes before the read returns.
  const changes = new Map<string, number>();
  const changed = (id: string) => changes.set(id, (changes.get(id) ?? 0) + 1);

  async function resolve(id: string, { paseo }: PluginHandlerContext) {
    const current = await routing.settings.read();
    const workspace = await paseo.workspaces.ref(id).refresh();
    if (current.status !== "ready" || !workspace || workspace.id !== id || workspace.archivingAt || routing.unavailable(id)) {
      throw new Error("Workspace routing is unavailable.");
    }
    const route = workspaceRoute(withWorkspaceExecution(current.values, [workspace]), id);
    if (!route || !isConfigured(route.connection) || !route.workspace.pool || typeof route.workspace.privileged !== "boolean") {
      throw new Error("An assigned Gateway pool and privilege are required.");
    }
    const { pool, privileged } = route.workspace;
    return {
      pin: JSON.stringify([current.revision, route.connection.id, pool, privileged]),
      connection: { ...route.connection, expected: { pool, privileged } },
    };
  }

  function observe(s: ParkingStatus, op?: Pending) {
    if (op) {
      checkReceipt(op, s);
      if (s.state === "unknown" || pending.get(s.workspaceId) !== op) return s;
      if (s.state === "held" || s.state === "running" || s.state === "parked") pending.delete(s.workspaceId);
    }
    if (s.state === "running") parked.delete(s.workspaceId);
    if (s.state === "parked") parked.add(s.workspaceId);
    return s;
  }

  function refused(input: ParkingChange): ParkingStatus {
    return { workspaceId: input.workspaceId, operationId: input.operationId, state: "held", revision: "unavailable",
      canPark: false, canRequeue: false, holdReason: "not_eligible" };
  }

  async function request(context: PluginHandlerContext, ...args: ["status", ParkingQuery, true?] | [ParkingAction, ParkingChange, (() => Promise<void>)?]) {
    routing.attachProjects?.(context.paseo);
    const [action, input, option] = args;
    const id = input.workspaceId;
    const version = changes.get(id);
    const previous = pending.get(id);
    // Reserve the ID during discovery. Only a distinct, unsent request can
    // be refused here without losing the original operation on the client.
    const activeId = changing.get(id) ?? previous?.operationId;
    if (action !== "status" && (activeId !== undefined || stopping.has(id)) &&
        input.operationId !== activeId && !submitted.has(input.operationId)) return refused(input);
    if (previous && (action !== "status" || input.operationId !== previous.operationId)) {
      throw new Error("Check the original parking operation " + previous.operationId + " first.");
    }
    if (changing.has(id) || stopping.has(id)) throw new Error("A workspace change is already in progress.");
    if (action !== "status" && submitted.has(input.operationId)) throw new Error("Use a fresh operation ID.");
    const release = routing.reserve();
    if (action !== "status") {
      changed(id);
      changing.set(id, input.operationId);
    }
    try {
      const { connection, pin } = await resolve(id, context);
      const { pool, privileged } = connection.expected;
      if (previous && previous.route !== pin) throw new Error("The original parking route is unavailable.");
      const allowed = await pools(connection, 5_000).catch(() => {
        throw new Error("Could not verify the assigned Gateway pool.");
      });
      const grants = allowed.filter(p => p.id === pool);
      if (grants.length !== 1 || grants[0].privileged !== privileged) {
        throw new Error("The assigned pool or its privilege is no longer authorized.");
      }
      if ((await resolve(id, context)).pin !== pin) throw new Error("Workspace routing changed. Refresh parking status.");
      const lookup = (query: ParkingQuery) => parkingRequest({ ...connection, availability: action === "status" ? option : undefined }, "status", query).catch(() => {
        throw new Error("Parking status is unavailable. Keep the original operation ID for reconciliation.");
      });
      if (action === "status") {
        const result = await lookup(input);
        if (!input.operationId && ((await resolve(id, context)).pin !== pin || version !== changes.get(id) ||
            changing.has(id) || stopping.has(id) || pending.has(id))) {
          throw new Error("Workspace changed. Refresh parking status.");
        }
        // Unrelated history cannot change the current workspace controls.
        if ((input.operationId && !previous) || changing.has(id)) return result;
        return observe(result, previous);
      }

      if (option) await option();
      const op = { ...input, action, route: pin };
      const result = await parkingRequest(connection, action, input, () => {
        if (routing.unavailable(id) || routing.busy(id) || submitted.has(input.operationId)) throw new Error("Workspace is busy.");
        submitted.add(input.operationId);
        pending.set(id, op);
      }).catch(() => undefined);
      if (pending.get(id) !== op) {
        // No request left the daemon. The caller can safely discard this ID.
        return refused(input);
      }
      if (result && result.state !== "unknown") return observe(result, op);
      // A lost response can hide a committed change. Never repeat the write.
      if ((await resolve(id, context)).pin !== pin) throw new Error("Routing changed. Check the original operation ID.");
      return observe(await lookup({ workspaceId: id, operationId: input.operationId }), op);
    } catch (error) {
      // Only a new operation which never crossed the before-send boundary
      // can be refused locally. Never clear a prior unresolved operation.
      if (action !== "status" && !submitted.has(input.operationId) && !pending.has(id)) {
        return { ...refused(input), holdReason: "gateway_unavailable" };
      }
      throw error;
    } finally {
      // Retire this workspace's earlier passive reads and refusal cooldowns
      // on every explicit current lookup, including a failed verification.
      // Historical receipts have no authority over the current observation.
      if (action === "status" && !input.operationId) changed(id);
      if (action !== "status") changing.delete(id);
      release();
    }
  }

  server.handle(parkingLookup, ({ availability, ...input }, context) => request(context, "status", input, availability));
  server.handle(parkWorkspace, (input, context) => request(context, "park", input));
  server.handle(requeueWorkspace, (input, context) => request(context, "requeue", input));

  const protectedWorkspace = (id: string) => changing.has(id) || pending.has(id) || parked.has(id);
  return {
    protectedWorkspace,
    tools: parkingTools(request),
    observationVersion(id: string) {
      if (changing.has(id) || stopping.has(id) || pending.has(id) || routing.unavailable(id)) return;
      return changes.get(id) ?? 0;
    },
    recovery(id: string) {
      const op = pending.get(id);
      if (op || parked.has(id)) return { parked: parked.has(id), pending: op && { ...op } };
    },
    beginStop(id: string) {
      if (protectedWorkspace(id) || stopping.has(id)) throw new Error("Check parking status before stopping this workspace.");
      changed(id);
      stopping.add(id);
      return () => stopping.delete(id);
    },
  };
}

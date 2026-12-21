import type { PluginHandlerContext, PluginServerContext, PluginSettings } from "@getpaseo/plugin/server";
import { withWorkspaceExecution } from "../shared/execution.js";
import {
  parkingLookup, parkSandbox, requeueSandbox, type ParkingAction, type ParkingChange, type ParkingQuery,
} from "../shared/parking.js";
import { isConfigured, workspaceRoute, type settingsSchema } from "../shared/settings.js";
import { parkingRequest, profiles } from "./controller.js";

type Routing = {
  settings: PluginSettings<typeof settingsSchema>;
  reserve: () => () => void;
  unavailable: (id: string) => boolean;
  busy: (id: string) => boolean;
};

// Management RPCs only. The Gateway independently checks the exact enrollment,
// saved route and current grant. No caller-supplied route or privilege is used.
export function registerParking(server: PluginServerContext, routing: Routing) {
  const changing = new Set<string>();

  async function resolve(id: string, { paseo }: PluginHandlerContext) {
    const current = await routing.settings.read();
    const workspace = await paseo.workspaces.ref(id).refresh();
    if (current.status !== "ready" || !workspace || workspace.id !== id || workspace.archivingAt || routing.unavailable(id)) {
      throw new Error("Workspace routing is unavailable.");
    }
    const route = workspaceRoute(withWorkspaceExecution(current.values, [workspace]), id);
    if (!route || !isConfigured(route.connection) || !route.workspace.profile || typeof route.workspace.privileged !== "boolean") {
      throw new Error("An assigned Gateway profile and privilege are required.");
    }
    return { ...route, revision: current.revision };
  }

  async function request(context: PluginHandlerContext, ...args: ["status", ParkingQuery] | [ParkingAction, ParkingChange]) {
    const [action, input] = args;
    const id = input.workspaceId;
    if (action !== "status" && changing.has(id)) throw new Error("A parking request is already in progress.");
    const release = routing.reserve();
    if (action !== "status") changing.add(id);
    try {
      const route = await resolve(id, context);
      const { connection, workspace } = route;
      const allowed = await profiles(connection, 5_000).catch(() => {
        throw new Error("Could not verify the assigned Gateway profile.");
      });
      if (!allowed.some(p => p.id === workspace.profile && p.privileged === workspace.privileged)) {
        throw new Error("The assigned profile or its privilege is no longer authorized.");
      }
      const current = await resolve(id, context);
      if (current.revision !== route.revision || current.workspace.connectionId !== workspace.connectionId ||
          current.workspace.profile !== workspace.profile || current.workspace.privileged !== workspace.privileged) {
        throw new Error("Workspace routing changed. Refresh parking status.");
      }
      const lookup = (query: ParkingQuery) => parkingRequest(connection, "status", query).catch(() => {
        throw new Error("Parking status is unavailable. Keep the original operation ID for reconciliation.");
      });
      if (action === "status") return await lookup(input);

      let submitted = false;
      const result = await parkingRequest(connection, action, input, () => {
        if (routing.unavailable(id) || routing.busy(id)) throw new Error("Workspace is busy.");
        submitted = true;
      }).catch(() => {
        if (!submitted) throw new Error("Parking request was not sent. Check workspace activity and Gateway settings.");
      });
      if (result && result.state !== "unknown") return result;
      // A lost response can hide a committed change. Never repeat the write.
      if (routing.unavailable(id)) throw new Error("Routing changed. Check the original operation ID.");
      return await lookup({ workspaceId: id, operationId: input.operationId });
    } finally {
      if (action !== "status") changing.delete(id);
      release();
    }
  }

  server.handle(parkingLookup, (input, context) => request(context, "status", input));
  server.handle(parkSandbox, (input, context) => request(context, "park", input));
  server.handle(requeueSandbox, (input, context) => request(context, "requeue", input));
}

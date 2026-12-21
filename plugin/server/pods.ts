import { z } from "zod";
import { podInventory, executionPool, type WarmPreparation, type WorkspaceSetup } from "../shared/contracts.js";
import { withWorkspaceExecution } from "../shared/execution.js";
import { isConfigured, type Configuration, type NamedConnection } from "../shared/settings.js";
import { call, ControllerError } from "./controller.js";

type WorkspaceEntry = {
  id: string;
  name: string;
  title?: string | null;
  metadata?: Readonly<Record<string, unknown>> | null;
};

async function inventory(connection: NamedConnection, workspaceIds: string[], request: typeof call) {
  if (workspaceIds.length) {
    try {
      return podInventory.parse(await request(connection, "POST", "/v1/pods", { workspaceIds }));
    } catch (error) {
      // Older Gateways serve the unlinked inventory over GET only.
      if (!(error instanceof ControllerError) || (error.status !== 404 && error.status !== 405)) throw error;
    }
  }
  return podInventory.parse(await request(connection, "GET", "/v1/pods"));
}

export async function listPods(
  config: Configuration,
  entries: readonly WorkspaceEntry[],
  setupSummary: (id: string) => Promise<WorkspaceSetup | undefined>,
  preparations: readonly WarmPreparation[] = [],
  request = call,
) {
  const effective = withWorkspaceExecution(config, entries);
  const routes = new Map(effective.workspaces.map((route) => [route.id, route]));
  const results = await Promise.all(config.connections.filter(isConfigured).map(async (connection) => {
    const workspaces = new Map(await Promise.all(entries.flatMap((entry) => {
      const route = routes.get(entry.id);
      if (route?.connectionId !== connection.id) return [];
      return [setupSummary(entry.id).then((setup) => [entry.id, {
        name: entry.title?.trim() || entry.name.trim() || entry.id,
        pool: route.pool,
        setup: setup?.state,
      }] as const)];
    })));
    const waiting = new Map(workspaces);
    const pending = preparations.filter((entry) => entry.connectionId === connection.id);
    const authorized = pending.length
      ? request(connection, "GET", "/v1/profiles").then((value) =>
        z.object({ profiles: z.array(executionPool) }).parse(value).profiles).catch(() => [])
      : [];
    let response: z.infer<typeof podInventory>;
    try {
      response = await inventory(connection, [...workspaces.keys()], request);
    } catch (error) {
      response = { pods: [], unavailable: [error instanceof ControllerError && error.status === 404
        ? "Pod inventory requires a Gateway update"
        : ""] };
    }
    const pods = response.pods.map(({ workspaceId, ...pod }) => {
      const workspace = workspaceId && !pod.warmPool ? workspaces.get(workspaceId) : undefined;
      if (workspace && workspaceId) waiting.delete(workspaceId);
      return {
        ...pod, connectionId: connection.id, connectionName: connection.name,
        workspace: workspace && { name: workspace.name, setup: workspace.setup },
      };
    });
    const unavailableBackends = new Set(response.unavailable);
    const availablePools = new Set((await authorized).filter((pool) =>
      (pool.warmPoolCount || pool.warmPoolSizing) && !unavailableBackends.has("") &&
      (!unavailableBackends.size || (pool.controller && !unavailableBackends.has(pool.controller))),
    ).map(({ id }) => id));
    const withPod = new Set(pods.map(({ reservationId }) => reservationId));
    return {
      pods,
      preparations: pending.filter((entry) => availablePools.has(entry.pool) && !withPod.has(entry.reservationId))
        .map((entry) => ({ ...entry, connectionName: connection.name })),
      waiting: [...waiting].flatMap(([id, workspace]) => {
        const { setup } = workspace;
        return setup === "pending" || setup === "failed" ? [{ ...workspace, id, setup }] : [];
      }),
      unavailable: response.unavailable.map((backend) => backend ? `${connection.name} · ${backend}` : connection.name),
    };
  }));
  return {
    observedAt: Date.now(),
    pods: results.flatMap(({ pods }) => pods).sort((a, b) =>
      a.namespace.localeCompare(b.namespace) || a.name.localeCompare(b.name) || a.controller.localeCompare(b.controller)),
    preparations: results.flatMap((result) => result.preparations),
    waiting: results.flatMap(({ waiting }) => waiting),
    unavailable: results.flatMap(({ unavailable }) => unavailable),
  };
}

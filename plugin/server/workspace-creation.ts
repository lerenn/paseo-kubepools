import type { PluginHookRequests } from "@getpaseo/plugin/server";
import { executionChoice, executionKey } from "../shared/execution.js";
import { isConfigured, type Configuration } from "../shared/settings.js";
import type { pools } from "./controller.js";

export async function workspaceCreationExecution(
  config: Configuration,
  metadata: Readonly<Record<string, unknown>> | undefined,
  discover: typeof pools,
) {
  const explicit = metadata?.[executionKey];
  const raw = explicit === undefined ? config.defaultExecution : explicit;
  if (raw === null && explicit === undefined) {
    if (config.requirePool) {
      throw new Error("This host requires a pool. Select one in Execution before creating the workspace.");
    }
    return;
  }

  const choice = executionChoice.safeParse(raw);
  if (!choice.success) {
    if (explicit === undefined) throw new Error("Select a valid Execution option for this host.");
    const hint = explicit && typeof explicit === "object" && Object.hasOwn(explicit, "profile")
      ? 'Remove "profile" and use only "pool" for the pool ID, even when both values match.'
      : 'Use "local" or supply exactly "connectionId" and "pool" as strings and "privileged" as a boolean.';
    throw new Error(`Invalid metadata "${executionKey}" for this workspace. ${hint} See docs/workspace-metadata.md.`);
  }
  const label = explicit === undefined ? "Default Execution" : "Selected Execution";
  if (choice.data === "local") {
    if (config.requirePool) {
      throw new Error(`${label} cannot use Local. This host requires a pool. Select one in Execution.`);
    }
    return choice.data;
  }

  const { connectionId, pool, privileged } = choice.data;
  const gateway = config.connections.find((connection) => connection.id === connectionId && isConfigured(connection));
  if (!gateway) {
    const ids = config.connections.filter(isConfigured).map(({ id }) => id);
    throw new Error(`${label} Gateway "${connectionId}" is unavailable on this host (configured: ${ids.join(", ") || "none"}). Choose an option in Execution.`);
  }
  const allowed = await discover(gateway, 5_000).catch(() => {
    throw new Error(`${label} pools could not be checked. Retry or choose an option in Execution.`);
  });
  if (!allowed.some((option) => option.id === pool && option.privileged === privileged)) {
    const valid = allowed.map((option) => `${option.id} (privileged: ${option.privileged})`).join(", ") || "none";
    throw new Error(`${label} pool is unavailable or its privilege changed: "${pool}" with privileged: ${privileged} on Gateway "${connectionId}" (valid: ${valid}). Choose an option in Execution.`);
  }
  return choice.data;
}

export async function prepareWorkspaceCreation(
  config: Configuration,
  request: PluginHookRequests["workspace.create.before"],
  discover: typeof pools,
) {
  const choice = await workspaceCreationExecution(config, request.metadata, discover);
  if (choice === undefined) return;
  // Paseo persists this route before starting the workspace's native setup.
  return { ...request, metadata: { ...request.metadata, [executionKey]: choice } };
}

import { executionChoice, type Configuration } from "./settings.js";

export { executionChoice };
export const executionKey = "kubernetes-sandbox.execution";

// Host settings retain precedence so existing controls can reassign or disable a created route.
export function withWorkspaceExecution(
  config: Configuration,
  entries: readonly { id: string; metadata?: Readonly<Record<string, unknown>> | null }[],
): Configuration {
  const assigned = new Set([...config.workspaces.map(({ id }) => id), ...config.localWorkspaces]);
  const workspaces = [...config.workspaces];
  for (const { id, metadata } of entries) {
    const choice = metadata?.[executionKey];
    if (assigned.has(id) || choice === undefined) continue;
    const route = executionChoice.parse(choice);
    if (route !== "local") workspaces.push({ id, ...route });
  }
  return { ...config, workspaces };
}

export function executionPools(
  pools: readonly { id: string; label: string; description?: string; privileged: boolean; clusterDisplayName?: string }[],
) {
  return pools.map(({ id, label, description, privileged, clusterDisplayName }) => {
    const cluster = clusterDisplayName
      ? `Runs on ${clusterDisplayName} Kubernetes cluster`
      : "Runs on a Kubernetes cluster";
    return {
      id,
      label: id === "docker" ? label.replace(/\s*\(privileged\)$/i, "") : label,
      privileged,
      // The pool's own description says what it offers; the cluster line says where it runs.
      description: description ? `${description} · ${cluster}` : cluster,
    };
  });
}

import launcher from "./launcher-source.generated.js";
import type { Connection } from "../shared/settings.js";

export type Wrap = [string, ...string[]];

// The plugin's socket a launcher asks to start the workspace again when Paseo respawns a harness
// without running the launch hook (server/ensure-socket.ts). Unset where it couldn't be opened.
let ensureSocket: { path: string; owner: string; capacityPath?: string } | undefined;
export function setEnsureSocket(path: string, owner: string, capacityPath?: string) { ensureSocket = { path, owner, capacityPath }; }
export function hasCapacitySocket() { return Boolean(ensureSocket?.capacityPath); }
export function hasEnsureSocket() { return ensureSocket !== undefined; }
// A disposed plugin instance clears the socket only if no newer instance set its own since.
export function clearEnsureSocket(owner: string) { if (ensureSocket?.owner === owner) ensureSocket = undefined; }

// The wrap Paseo prepends to the command. It ends with `--` because Paseo appends the command directly.
// The token is never in the wrap: the launcher reads it from the token file.
export function buildWrap(
  c: Connection,
  workspaceId: string,
  opts: { existingOnly?: boolean; connectionId?: string; cwd: string; envNames: string[]; pool: string; privileged?: boolean;
    // The workspace's daemon-side setup state, which the launcher waits for and then marks touched.
    setup?: { stateFile: string; timeoutSeconds: number }; waitForHandoff?: boolean; waitForCapacity?: boolean },
): Wrap {
  return [
    // Paseo evaluates the server bundle without a source directory. Keep the launcher in the wrap
    // so an existing agent can reuse it even after the plugin is reloaded.
    process.execPath,
    "--input-type=module",
    "-e",
    launcher,
    "--",
    "sandbox-exec",
    "--url",
    c.controllerUrl,
    ...(opts.connectionId ? ["--connection-id", opts.connectionId] : []),
    "--token-file",
    c.tokenFile,
    ...(c.caFile ? ["--ca-file", c.caFile] : []),
    "--workspace",
    workspaceId,
    "--pool",
    opts.pool,
    ...(opts.privileged === undefined ? [] : ["--privileged", String(opts.privileged)]),
    "--cwd",
    opts.cwd,
    ...(opts.setup ? ["--setup-state", opts.setup.stateFile, "--setup-timeout", String(opts.setup.timeoutSeconds)] : []),
    ...(!opts.existingOnly && ensureSocket ? ["--ensure-socket", ensureSocket.path] : []),
    ...(!opts.existingOnly && ensureSocket?.capacityPath ? ["--capacity-socket", ensureSocket.capacityPath] : []),
    ...(opts.waitForHandoff ? ["--wait-for-handoff", "true"] : []),
    ...(opts.waitForCapacity ? ["--wait-for-capacity", "true"] : []),
    ...opts.envNames.flatMap((n) => ["--env", n]),
    "--",
  ];
}

// Only plain variable names can be forwarded.
export const forwardableEnv = (env: Record<string, string>) => Object.keys(env).filter((k) => /^[A-Za-z_][A-Za-z0-9_]*$/.test(k));

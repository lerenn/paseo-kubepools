import { defineSettings } from "@getpaseo/plugin";
import { z } from "zod";

const absolutePath = z.union([z.literal(""), z.string().max(4096).startsWith("/", "The path must be absolute.")]);
export const poolId = z.string().max(63).regex(/^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/);

export function urlProblem(value: string): string | null {
  if (value === "") return null;
  let url: URL;
  try {
    url = new URL(value);
  } catch {
    return "Enter a full URL such as https://gateway.example.internal.";
  }
  if (url.protocol !== "https:") return "The connection URL must use https.";
  if (url.username || url.password) return "Use the token file for credentials.";
  if (url.pathname !== "/" || url.search || url.hash) return "Enter the endpoint's HTTPS origin.";
  return null;
}

const connection = z.object({
  controllerUrl: z.string().max(500).default(""),
  tokenFile: absolutePath.default(""),
  caFile: absolutePath.default(""),
});

function validateUrl(c: { controllerUrl: string }, ctx: z.RefinementCtx) {
  const problem = urlProblem(c.controllerUrl);
  if (problem) ctx.addIssue({ code: "custom", path: ["controllerUrl"], message: problem });
}

export const connectionSchema = connection.superRefine(validateUrl);
export const standardConnectionId = "standard";
export const namedConnectionSchema = connectionSchema.safeExtend({
  id: poolId,
  gateway: z.boolean().default(false),
  name: z.string().trim().min(1).max(80),
});
export const poolRequiredMessage =
  "Select an authorized pool in New workspace → Execution when creating a workspace in a pool.";

// Translate only the documented keys, before Zod can strip unknown input.
// These settings are scalars or ordered lists of strings. Keep false and [] explicit.
function alias(key: string, legacy: string) {
  return (input: unknown, ctx: z.RefinementCtx) => {
    if (!input || typeof input !== "object" || Array.isArray(input) || !Object.hasOwn(input, legacy)) return input;
    const { [legacy]: value, ...rest } = input as Record<string, unknown>;
    if (Object.hasOwn(rest, key)) {
      const current = rest[key];
      if (current === value || (Array.isArray(current) && Array.isArray(value) &&
          current.length === value.length && current.every((item, index) => item === value[index]))) return rest;
      ctx.addIssue({ code: "custom", path: [key], message: key + " and " + legacy + " must agree." });
      return z.NEVER;
    }
    return { ...rest, [key]: value };
  };
}
const routePool = alias("pool", "profile");

export const executionChoice = z.union([
  z.literal("local"),
  z.preprocess(routePool, z.object({ connectionId: poolId, pool: poolId, privileged: z.boolean() }).strict()),
]);

// Daemon-side worktree setup for a repository (server/worktree-setup.ts).
export const worktreeSetupEntry = z.preprocess(alias("pools", "profiles"), z.object({
  // "host/owner/repo" matched on the source checkout's origin, or the source checkout's absolute path.
  repository: z.string().trim().min(3).max(300),
  // "<connection>/<pool>" pairs; all pools when omitted.
  pools: z.array(z.string().regex(/^[a-z0-9]([-a-z0-9]*[a-z0-9])?\/[a-z0-9]([-a-z0-9]*[a-z0-9])?$/)).max(50).optional(),
  // An argv list: no shell parses it.
  command: z.array(z.string().min(1).max(4096)).min(1).max(64),
  timeoutSeconds: z.number().int().min(10).max(7200).default(600),
  // Setup runs only on a base in the history of one of these branches of origin (default: origin's
  // default branch), which workspaces can't push to if it is protected. "*" accepts any commit origin
  // serves, including ones a workspace with a push-capable key pushed.
  baseBranches: z.array(z.string().regex(/^(\*|[A-Za-z0-9._-]+(\/[A-Za-z0-9._-]+)*)$/).max(200)).min(1).max(20).optional(),
}));

export const settingsSchema = z.preprocess(alias("requirePool", "requireSandboxProfile"), z.object({
  defaultExecution: executionChoice.nullable().default(null),
  requirePool: z.boolean().default(false),
  controllerHandoffDeadlineSeconds: z.number().int().min(1).max(3600).optional(),
  localWorkspaces: z.array(z.string().min(1).max(200)).max(500).default([]),
  connections: z.array(namedConnectionSchema).max(20).default([]),
  // Daemon-side worktree setup per repository (server/worktree-setup.ts). It runs repository code on the
  // daemon, so it only ever comes from here, never from a backend or from committed files.
  worktreeSetup: z.array(worktreeSetupEntry).max(50).default([]),
  workspaces: z.array(z.preprocess(routePool, z.object({
    id: z.string().min(1).max(200),
    connectionId: poolId.default(standardConnectionId),
    pool: poolId.optional(),
    privileged: z.boolean().optional(),
  }))).max(500).default([]),
}).superRefine(({ connections, workspaces, localWorkspaces }, ctx) => {
  const ids = new Set(connections.map(({ id }) => id));
  const workspaceIds = [...workspaces.map(({ id }) => id), ...localWorkspaces];
  if (ids.size !== connections.length || new Set(workspaceIds).size !== workspaceIds.length) {
    ctx.addIssue({ code: "custom", message: "Connection and workspace IDs must be unique." });
  }
  if (workspaces.some(({ connectionId }) => !ids.has(connectionId))) {
    ctx.addIssue({ code: "custom", path: ["workspaces"], message: "Each workspace needs a saved Gateway connection." });
  }
}));
export type Configuration = z.output<typeof settingsSchema>;
export type Connection = z.output<typeof connectionSchema>;
export type NamedConnection = z.output<typeof namedConnectionSchema>;

export const isConfigured = (c: NamedConnection) => c.gateway && c.controllerUrl !== "" && c.tokenFile !== "";
export const needsGatewayMigration = (c: Configuration) => c.connections.some(({ gateway }) => !gateway);


export function workspaceRoute(c: Configuration, id: string) {
  const workspace = c.workspaces.find((w) => w.id === id);
  if (!workspace) return undefined;
  const connection = c.connections.find(({ id }) => id === workspace.connectionId);
  if (!connection) throw new Error("The workspace Gateway connection is missing.");
  return { workspace, connection };
}

export function migrateSettings(values: unknown, fromVersion: number) {
  if (fromVersion !== 1) return values;
  const legacy = connection.extend({ workspaces: z.array(z.preprocess(routePool, z.object({
    id: z.string().min(1).max(200),
    pool: poolId.optional(),
  }))).default([]) }).parse(values);
  const { workspaces, ...credentials } = legacy;
  return settingsSchema.parse({
    connections: [{ id: standardConnectionId, name: "Standard", ...credentials }],
    workspaces,
  });
}

export const poolSettings = defineSettings({
  id: "sandbox",
  scope: "host",
  version: 3,
  schema: settingsSchema,
  migrate: migrateSettings,
});

import { defineRpc } from "@getpaseo/plugin";
import { z } from "zod";
import { parkingChange, parkingWorkspaceId } from "./parking.js";
import { connectionSchema, poolId, settingsSchema } from "./settings.js";

export const checkStatus = z.enum(["ok", "fail", "unknown"]);
export const check = z.object({ id: z.string(), label: z.string(), status: checkStatus, detail: z.string() });

export const endpointType = z.literal("gateway");
export type EndpointType = z.infer<typeof endpointType>;

const quantities = z.object({
  cpu: z.string().optional(),
  memory: z.string().optional(),
  "ephemeral-storage": z.string().optional(),
});

export const executionPool = z.object({
  id: z.string(),
  label: z.string(),
  // SSH keys workspaces mount from the shared home (poolDefaults.ssh), when enabled.
  ssh: z.object({
    path: z.string().regex(/^[A-Za-z0-9._-]+(\/[A-Za-z0-9._-]+)*$/).refine((path) => !path.split("/").some((part) => part === "." || part === "..")),
    // Hosts, or host/owner prefixes (github.com/example-org), Git reaches over SSH.
    hosts: z.array(z.string().max(300).regex(/^[A-Za-z0-9][A-Za-z0-9.-]{0,252}(\/[A-Za-z0-9_][A-Za-z0-9._-]{0,99})*$/)).max(16),
  }).optional().catch(undefined),
  description: z.string().trim().min(1).max(200).regex(/^[^\p{Cc}]*$/u).optional().catch(undefined),
  privileged: z.boolean(),
  warmPoolSizing: z.object({ min: z.number().int().min(1), max: z.number().int().max(64) })
    .refine(({ min, max }) => min <= max).optional(),
  warmPoolSurge: z.boolean().optional(),
  warmPoolCount: z.number().int().positive().optional(),
  resources: z.array(z.object({
    kind: z.enum(["main", "sidecar", "init"]),
    name: z.string(),
    requests: quantities,
    limits: quantities,
  })).optional(),
  controller: z.string().optional(),
  clusterDisplayName: z.string().trim().min(1).max(80).regex(/^[\p{L}\p{N}][\p{L}\p{N} ._-]*$/u).optional().catch(undefined),
});
export type ExecutionPool = z.infer<typeof executionPool>;

// Connection check and the pools authorized by the token.
export const controllerCheck = defineRpc({
  name: "controller.check",
  input: connectionSchema,
  output: z.object({ checks: z.array(check), pools: z.array(executionPool), type: endpointType.optional() }),
});

const instancePod = z.object({
  name: z.string().min(1),
  namespace: z.string().min(1),
  pool: z.string(),
  controller: z.string(),
  reservationId: z.string().regex(/^[a-f0-9]{32}$/).optional().catch(undefined),
  warmPool: z.boolean(),
  state: z.enum(["starting", "ready", "terminating", "terminated", "unknown"]),
  phase: z.string(),
  stuckTerminatingSeconds: z.number().int().nonnegative().optional(),
  createdAt: z.iso.datetime({ offset: true }).optional().catch(undefined),
  reason: z.string().optional(),
});
const podSetupState = z.enum(["pending", "done", "failed"]);
const podWorkspace = z.object({
  name: z.string(),
  setup: podSetupState.optional(),
});
export const podInventory = z.object({
  pods: z.array(instancePod.omit({ pool: true }).extend({ workspaceId: z.string().optional(), profile: z.string() }).transform(({profile, ...pod}) => ({...pod, pool: profile}))),
  unavailable: z.array(z.string()),
});
export const warmPreparation = z.object({
  reservationId: z.string().regex(/^[a-f0-9]{32}$/),
  connectionId: z.string(),
  pool: z.string(),
  status: z.enum(["checkout", "submodules", "waiting"]),
  startedAt: z.number().int().positive().optional(),
});
export type WarmPreparation = z.infer<typeof warmPreparation>;

export const podsList = defineRpc({
  name: "pods.list",
  input: z.object({}),
  output: z.object({
    pods: z.array(instancePod.extend({
      connectionId: z.string(), connectionName: z.string(), workspace: podWorkspace.optional(),
    })),
    observedAt: z.number().int().positive().optional(),
    preparations: z.array(warmPreparation.extend({ connectionName: z.string() })).optional(),
    waiting: z.array(podWorkspace.extend({
      id: z.string(), pool: z.string().optional(), setup: z.enum(["pending", "failed"]),
    })),
    unavailable: z.array(z.string()),
  }),
});

export const instanceState = z.enum(["running", "starting", "stopping", "stuck", "failed", "absent", "unknown"]);
export type InstanceState = z.infer<typeof instanceState>;
export const checkoutState = z.enum(["moving", "failed"]);
// Observations carry neither operation IDs nor permission to act. Empty
// inventory describes visibility, not assignment, retirement or authority to park.
export const parkingObservation = z.enum(["not_enrolled", "no_route", "no_active_instance", "authority_unavailable",
  "gateway_unavailable", "conflict", "transport", "parking", "queued", "restoring"]);
export type ParkingObservation = z.infer<typeof parkingObservation>;
export const workspaceProgress = z.object({
  checkout: checkoutState.optional(),
  sandbox: instanceState,
  noVisiblePods: z.literal(true).optional(),
  inventoryClear: z.literal(true).optional(),
  availability: parkingObservation.optional(),
  parked: z.literal(true).optional(),
  instanceLookupError: z.enum(["transient", "unauthorized", "controller-draining"]).optional(),
  setup: z.lazy(() => workspaceSetup).optional(),
});
export type WorkspaceProgress = z.infer<typeof workspaceProgress>;
export const workspaceLaunchStatus = defineRpc({
  name: "workspace.launch.status",
  input: z.object({ workspaceId: z.string().min(1).max(200) }),
  output: workspaceProgress,
});
// A badge never needs an operation receipt, revision or permission to act.
export const badgeAssignment = z.object({
  workspaceId: parkingWorkspaceId,
  pool: poolId,
  privileged: z.boolean().optional(),
});
export const workspaceBadges = defineRpc({
  name: "workspace.badges",
  input: z.object({ connectionId: poolId, revision: z.string(), rows: z.array(badgeAssignment).min(1).max(128), availability: z.literal(true).optional() }),
  output: z.array(workspaceProgress.extend({
    ...badgeAssignment.shape,
    reconnecting: z.boolean().optional(),
    label: z.string().optional(),
    poolPrivilege: z.boolean().optional(),
  })),
});
export type BadgeAssignment = z.infer<typeof badgeAssignment>;
export type WorkspaceBadge = z.infer<typeof workspaceBadges.output>[number];

export const workspaceRow = workspaceProgress.extend({
  parking: z.object({
    parked: z.boolean(),
    pending: parkingChange.extend({ action: z.enum(["park", "requeue"]), route: z.string() }).optional(),
  }).optional(),
  id: z.string(),
  name: z.string(),
  title: z.string().optional(),
  directory: z.string(),
  assignedPool: z.string().optional(),
  assignedPrivilege: z.boolean().optional(),
  assignedConnection: z.string().optional(),
  createdWithPool: z.boolean(),
});
export const workspacesList = defineRpc({
  name: "workspaces.list",
  input: z.object({ availability: z.literal(true).optional() }),
  output: z.object({ workspaces: z.array(workspaceRow) }),
});

// The daemon-side setup of a workspace (server/worktree-setup.ts); absent when none was configured.
export const workspaceSetup = z.object({
  state: z.enum(["pending", "done", "failed"]),
  message: z.string().max(8192).optional(),
  provisioning: z.boolean().optional(),
  startedAt: z.string().max(64),
});
export type WorkspaceSetup = z.infer<typeof workspaceSetup>;
export const workspaceSetupStatus = defineRpc({
  name: "workspace.setup.status",
  input: z.object({ workspaceId: z.string().min(1).max(200) }),
  output: z.object({ setup: workspaceSetup.optional() }),
});
// Runs a failed setup again, with the command now configured for the workspace's repository.
export const workspaceSetupRetry = defineRpc({
  name: "workspace.setup.retry",
  input: z.object({ workspaceId: z.string().min(1).max(200) }),
  output: z.object({ setup: workspaceSetup }),
});
// Report the last restart after a Pod failure for 10 minutes, or a crash kept by the crash-loop guard.
// One call for every badge: the daemon's own record, never a controller request.
export const instanceRestarts = defineRpc({
  name: "sandbox.restarts",
  input: z.object({}),
  // kept: the pod crashed again soon after a restart and was kept; launches fail until it is stopped.
  output: z.object({ restarts: z.record(z.string(), z.object({ reason: z.string(), short: z.string(), at: z.string(), kept: z.boolean() })) }),
});

// Stops and removes the workspace pod (it is recreated at the next launch).
export const instanceStop = defineRpc({
  name: "sandbox.stop",
  input: z.object({ workspaceId: z.string().min(1).max(200), revision: z.string() }),
  output: z.object({}),
});

export const maxPortForwards = 32;
export const tcpPort = z.number().int().min(1).max(65535);
export const portForwards = defineRpc({
  name: "sandbox.port-forwards",
  input: z.object({
    workspaceId: z.string().min(1).max(200),
    ports: z.array(z.object({ podPort: tcpPort, hostPort: tcpPort.optional() })).max(maxPortForwards)
      .refine((ports) => new Set(ports.map(({ podPort }) => podPort)).size === ports.length, "Pod ports must be unique.")
      .optional(),
  }),
  output: z.object({
    forwards: z.array(z.object({ host: z.literal("127.0.0.1"), podPort: tcpPort, hostPort: tcpPort })),
  }),
});

// Checks live routing before the client saves with the same settings revision.
export const prepareSettingsSave = defineRpc({
  name: "settings.prepare-save",
  input: z.object({ revision: z.string(), values: settingsSchema }),
  output: z.object({}),
});

export const prepareCheckout = defineRpc({
  name: "checkout.prepare",
  input: z.object({
    projectId: z.string().min(1).max(200),
    ref: z.string().max(512),
    execution: z.union([z.literal("local"), z.object({ connectionId: z.string().max(200), pool: z.string().max(63) })]).optional(),
  }),
  output: z.object({}),
});

export const executionOptions = defineRpc({
  name: "execution.options",
  input: z.object({ connectionId: poolId.optional() }),
  output: z.object({
    localAllowed: z.boolean(),
    connectionId: poolId.optional(),
    pools: z.array(executionPool.pick({ id: true, label: true, privileged: true }).extend({ description: z.string() })),
    error: z.string().optional(),
  }),
});

const mountTarget = z.object({ connectionId: poolId, pool: poolId });
export const readWarmPool = defineRpc({
  name: "profile.warm-pool.read",
  input: mountTarget,
  output: z.object({
    mode: z.enum(["fixed", "auto"]),
    min: z.number().int().positive().optional(),
    max: z.number().int().positive().optional(),
    target: z.number().int().nonnegative().optional(),
    ready: z.number().int().nonnegative().optional(),
    preparing: z.number().int().nonnegative().optional(),
    demandPerMinute: z.number().nonnegative().optional(),
    p90LeadMs: z.number().positive().optional(),
  }),
});

const mountRevision = z.string().regex(/^[a-f0-9]{64}$/);
const mountAccess = z.enum(["ro", "rw"]);
export const poolMounts = z.object({
  required: z.array(z.object({
    label: z.string(),
    source: z.string(),
    destination: z.string(),
    container: z.string(),
    access: mountAccess,
    mapping: z.boolean().optional(),
    link: z.boolean().optional(),
    // Newer controllers: what the mount is, its group, and its path in the workspace.
    kind: z.enum(["worktree", "repository", "source", "home", "session", "volume", "slot", "internal"]).optional(),
    name: z.string().max(120).optional(),
    group: z.string().max(80).optional(),
    sandbox: z.string().optional(),
    homePath: z.string().optional(),
    // Added by the plugin server: the path on the daemon, or a note when there is none.
    daemon: z.string().optional(),
  })),
  optional: z.array(z.object({
    id: poolId,
    claimName: z.string(),
    subPath: z.string(),
    mountPath: z.string(),
    access: mountAccess,
    enabled: z.boolean(),
    revision: mountRevision,
    group: z.string().max(80).optional(),
  })),
  editable: z.boolean(),
  warm: z.boolean(),
});

export type PoolMounts = z.infer<typeof poolMounts>;

export const readPoolMounts = defineRpc({
  name: "profile.mounts.read",
  input: mountTarget,
  output: poolMounts,
});

export const setPoolMount = defineRpc({
  name: "profile.mounts.set",
  input: mountTarget.extend({ id: poolId, enabled: z.boolean(), revision: mountRevision }),
  output: poolMounts,
});

// The workspace API levels this plugin speaks to the Gateway, mirrored from internal/gateway/upstream.go.
// Requests name the level they are written in; the Gateway echoes it. A missing header means a
// Gateway from before v0.8.3, which speaks level 2.
export const workspaceApiHeader = "x-paseo-sandbox-api";
export const supportedWorkspaceApis: readonly number[] = [2];
export const workspaceApi = Math.max(...supportedWorkspaceApis);
export const workspaceApiSupportedHeader = "x-paseo-sandbox-api-supported";
export const initialWorkspaceApi = Math.min(...supportedWorkspaceApis);

// The level to write the next request at, given the levels the Gateway advertised. A Gateway
// without the supported header predates v0.8.3 and reads only level 2.
export function levelForPeer(advertised: string | string[] | undefined): number | undefined {
  if (Array.isArray(advertised)) return undefined;
  const peer = advertised === undefined ? [2]
    : advertised.split(",").map((part) => part.trim()).filter((part) => /^[1-9][0-9]{0,3}$/.test(part)).map(Number);
  const shared = peer.filter((value) => supportedWorkspaceApis.includes(value));
  return shared.length ? Math.max(...shared) : undefined;
}
export function compatibleWorkspaceApi(value: string | string[] | undefined): boolean {
  if (value === undefined) return true;
  return typeof value === "string" && /^[1-9][0-9]{0,3}$/.test(value) && supportedWorkspaceApis.includes(Number(value));
}

// Controllers may append "(privileged)" to a label; views that mark privilege separately drop it.
export const displayLabel = ({ label, privileged }: { label: string; privileged: boolean }) =>
  privileged ? label.replace(/\s*\(privileged\)$/i, "") : label;

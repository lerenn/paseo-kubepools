import type { GitLayout } from "./git.js";
import { readFileSync } from "node:fs";
import { request as httpsRequest } from "node:https";
import { z } from "zod";
import { compatibleWorkspaceApi, initialWorkspaceApi, levelForPeer, workspaceApiHeader, workspaceApiSupportedHeader, executionPool,
  supportedWorkspaceApis } from "../shared/contracts.js";

// The level to write each Gateway's requests at: the oldest level until the Gateway advertises
// its levels, then the highest shared one.
const gatewayLevels = new Map<string, number>();
const rolloutRetryHeader = "x-paseo-rollout-retry";
import type { Connection } from "../shared/settings.js";
import {
  parkingChange, parkingQuery, readParkingResult,
  type ParkingAction, type ParkingChange, type ParkingQuery, type ParkingStatus,
} from "../shared/parking.js";

export class ControllerError extends Error {
  constructor(
    public readonly status: number,
    message: string,
    // The rest of the error response, such as a crash-looping workspace's failure.
    public readonly body?: Record<string, unknown>,
  ) {
    super(message);
  }
}

const instanceStatus = z.object({
  profile: z.string(),
  phase: z.string(),
  ready: z.boolean(),
  deleting: z.boolean(),
  podUid: z.string().uuid().optional(),
  // The Git metadata layout the pod protects (v0.8.10 and later).
  gitLayout: z.enum(["none", "standalone", "linked"]).optional(),
  // Submodules (module paths under .git/modules) whose Git metadata the pod mounts writable (v0.8.14 and later).
  gitSubmodules: z.array(z.string().max(1024)).max(128).optional(),
  // Set when the workspace has been stopping for over 10 minutes without a confirmed writer stop.
  stuckTerminatingSeconds: z.number().int().nonnegative().optional(),
}).transform(({profile, ...value}) => ({...value, pool: profile})).nullable();
const statusResponse = z.object({ sandbox: instanceStatus });
// How a launch's workspace was started: a claimed warm pod, or cold and why.
// Why a workspace pod died, as the controller reports it.
const instanceFailure = z.object({
  container: z.string().max(63).optional(),
  reason: z.string().max(100),
  exitCode: z.number().int().optional(),
  finishedAt: z.string().max(40).optional(),
  limit: z.string().max(40).optional(),
  // SIGKILLed with a memory limit, where the runtime didn't report the OOM kill itself.
  likelyOOM: z.boolean().optional(),
  message: z.string().max(500).optional(),
  at: z.string().max(40).optional(),
  podUid: z.string().max(64).optional(),
  replaced: z.boolean().optional(),
});
export type InstanceFailure = z.infer<typeof instanceFailure>;
// How a launch's workspace was started: a claimed warm pod, or cold and why, and the dead pod it replaces.
const instanceStart = z.object({
  warmOutcome: z.enum(["hit", "empty", "incompatible", "unavailable"]).optional(),
  warm: z.literal(true).optional(), cold: z.string().max(500).optional(), replaced: instanceFailure.optional(),
}).refine((start) => start.warm || start.cold !== undefined || start.replaced);
export type InstanceStart = z.infer<typeof instanceStart>;
export type InstanceStatus = z.infer<typeof instanceStatus>;

// Retry only a named refusal before the workspace operation was dispatched, using a fresh connection.
export async function call<T>(c: Connection, method: string, path: string, body?: unknown, timeoutMs = 15_000, beforeRequest?: () => void, handoffTimeoutMs = timeoutMs): Promise<T> {
  const started = Date.now();
  const handoffDeadline = started + handoffTimeoutMs;
  let deadline = started + timeoutMs;
  for (;;) {
    beforeRequest?.();
    try {
      return await requestGateway<T>(c, method, path, body, Math.max(1, Math.min(timeoutMs, deadline - Date.now())), false, beforeRequest);
    } catch (error) {
      if (!(error instanceof RolloutRefusal)) throw error;
      if (error.previousController) deadline = handoffDeadline;
      if (Date.now() + 500 >= deadline) throw error;
      await new Promise((resolve) => setTimeout(resolve, 500));
    }
  }
}

export class GatewayUnavailable extends ControllerError {
  constructor(status: number, message: string, public readonly previousController = false) {
    super(status, message);
  }
}

class RolloutRefusal extends GatewayUnavailable {}

// The Stack release emits a retry-marked 503 with this capacity message.
// Surface it immediately so the launcher can wait outside the hook deadline.
export class InstanceCapacityUnavailable extends GatewayUnavailable {}

const transientNetworkCodes = new Set(["EAI_AGAIN", "ECONNREFUSED", "ECONNRESET", "EHOSTUNREACH", "ENETUNREACH", "ETIMEDOUT"]);

function gatewayConnectionError(error: NodeJS.ErrnoException): ControllerError {
  const message = `Could not reach the Gateway (${error.code ?? error.message}).`;
  return error.code && transientNetworkCodes.has(error.code)
    ? new GatewayUnavailable(0, message)
    : new ControllerError(0, message);
}

// One JSON request to the Gateway. The token is read per call (a rotated file is picked up) and never logged.
function requestGateway<T>(c: Connection, method: string, path: string, body?: unknown, timeoutMs = 15_000, skipVersionRetry = false, beforeRequest?: () => void, availability = false): Promise<T> {
  const parking = path.startsWith("/v1/parking/");
  const level = parking ? 2 : gatewayLevels.get(c.controllerUrl) ?? initialWorkspaceApi;
  return new Promise((resolve, reject) => {
    let token = "";
    let ca: Buffer | undefined;
    try {
      token = path === "/healthz" ? "" : readFileSync(c.tokenFile, "utf8").trim();
      ca = c.caFile ? readFileSync(c.caFile) : undefined;
    } catch {
      return reject(new ControllerError(0, "Could not read the token file or CA file on the daemon host."));
    }
    const url = new URL(path === "/healthz" ? "/v1/gateway/healthz" : path.replace(/^\/v1\//, "/v1/gateway/"), c.controllerUrl);
    const payload = body === undefined ? undefined : JSON.stringify(body);
    if (parking) {
      if (!token || url.protocol !== "https:" || url.username || url.password) {
        return reject(new Error("A configured Gateway is required."));
      }
      // The final veto runs after reading the current trust material and
      // serializing the exact request. It is local and must be synchronous.
      const veto: unknown = beforeRequest?.();
      if (veto !== undefined) {
        void Promise.resolve(veto).catch(() => {});
        return reject(new Error("Expected a synchronous parking check."));
      }
    }
    const req = httpsRequest(
      url,
      {
        method,
        agent: false,
        ca,
        rejectUnauthorized: true,
        timeout: timeoutMs,
        headers: {
          [workspaceApiHeader]: String(level),
          ...(availability ? { "x-paseo-parking-availability": "1" } : {}),
          ...(token ? { authorization: `Bearer ${token}` } : {}),
          ...(payload ? { "content-type": "application/json", "content-length": Buffer.byteLength(payload) } : {}),
        },
      },
      (res) => {
        const chunks: Buffer[] = [];
        let size = 0;
        res.on("error", (error) => reject(gatewayConnectionError(error)));
        res.on("data", (chunk: Buffer) => {
          size += chunk.length;
          if (size > (parking ? 4096 : 256 * 1024)) req.destroy(new Error("Gateway response was too large"));
          else chunks.push(chunk);
        });
        res.on("end", () => {
          const status = res.statusCode ?? 0;
          if (parking) {
            // No version negotiation, rollout retries or error body forwarding.
            if (size > 4096 || status !== 200 || res.headers[workspaceApiHeader] !== "2" ||
                res.headers["content-type"] !== "application/json" || res.headers["content-encoding"] !== undefined ||
                res.headers[rolloutRetryHeader] !== undefined) {
              return reject(new Error("Parking response unavailable."));
            }
            try {
              const text = Buffer.concat(chunks).toString("utf8").trim();
              const result = JSON.parse(text);
              // The Gateway emits compact JSON. Duplicate keys disappear on re-encoding.
              if (text === JSON.stringify(result)) return resolve(result as T);
            } catch {
              // Report no response data to the caller.
            }
            return reject(new Error("Invalid parking response."));
          }
          // An ingress can answer before a Gateway is reachable. A Gateway's own 502 may instead
          // report an API mismatch, and 503 without the rollout marker can indicate a storage error.
          if (method === "GET" && res.headers[workspaceApiHeader] === undefined && [502, 503, 504].includes(status)) {
            return reject(new GatewayUnavailable(status, `The Gateway answered ${status}.`));
          }
          const next = levelForPeer(res.headers[workspaceApiSupportedHeader]);
          if (next !== undefined) gatewayLevels.set(c.controllerUrl, next);
          if (status !== 409 && !compatibleWorkspaceApi(res.headers[workspaceApiHeader])) {
            return reject(new ControllerError(status, `The Gateway speaks workspace API ${String(res.headers[workspaceApiHeader])}, ` +
              `but this plugin supports ${supportedWorkspaceApis.join(", ")}. Install the plugin release that matches the Gateway.`));
          }
          let parsed;
          try {
            parsed = JSON.parse(Buffer.concat(chunks).toString());
          } catch {
            return reject(new ControllerError(status, "The Gateway returned an invalid response."));
          }
          if (status === 503 && res.headers[rolloutRetryHeader] === "1") {
            const message = String(parsed?.error ?? "Workspace leadership is changing.");
            if (/^(?:Stack Docker state storage is at capacity\. Retry after a (?:sandbox|workspace) retires\.)$/.test(message)) {
              return reject(new InstanceCapacityUnavailable(status, message));
            }
            const previousController = message === "This workspace is still running a command on the previous controller. Retry shortly.";
            return reject(new RolloutRefusal(status, message, previousController));
          }
          // A refused request was never acted on, so it is safe to resend at the level the Gateway serves.
          // The body is the same at every level today; see internal/gateway/upstream.go before adding a level.
          if (status === 409 && parsed?.sandboxApi && next !== undefined && next !== level && !skipVersionRetry) {
            return void Promise.resolve().then(() => {
              beforeRequest?.();
              return requestGateway<T>(c, method, path, body, timeoutMs, true);
            }).then(resolve, reject);
          }
          if (status >= 200 && status < 300) resolve(parsed as T);
          else reject(new ControllerError(status, String(parsed?.error ?? `The Gateway answered ${status}.`),
            parsed && typeof parsed === "object" ? parsed : undefined));
        });
      },
    );
    req.on("timeout", () => {
      reject(new GatewayUnavailable(0, "Could not reach the Gateway (timeout)."));
      req.destroy();
    });
    req.on("error", (error) => reject(gatewayConnectionError(error)));
    req.end(payload);
  });
}

// A failed change may have committed. Resolve it by querying its original
// operation ID. The caller supplies an already authorized Gateway connection.
export async function parkingRequest(
  connection: Connection & { expected?: { pool: string; privileged: boolean }; availability?: boolean },
  ...[action, input, beforeSend]: [action: "status", input: ParkingQuery] |
    [action: ParkingAction, input: ParkingChange, beforeSend?: () => void]
): Promise<ParkingStatus> {
  if (action !== "status" && action !== "park" && action !== "requeue") throw new Error("Invalid parking action.");
  const query = action === "status" ? parkingQuery.parse(input) : parkingChange.parse(input);
  const body = connection.expected ? { ...query, expectedProfile: connection.expected.pool,
    expectedPrivileged: connection.expected.privileged } : query;
  const details = !!connection.expected && connection.availability === true && action === "status" && !query.operationId;
  const result = await requestGateway<unknown>(connection, "POST", "/v1/parking/" + action, body, 15_000, true,
    action === "status" ? undefined : beforeSend, details);
  return readParkingResult(action, query, result, details);
}

const instancePath = (workspaceId: string) => `/v1/sandboxes/${encodeURIComponent(workspaceId)}`;

export const health = async (c: Connection) =>
  z.object({ ok: z.literal(true), type: z.literal("gateway") }).parse(await call(c, "GET", "/healthz"));
export const pools = async (c: Connection, timeoutMs?: number) =>
  z.object({ profiles: z.array(executionPool) }).parse(await call(c, "GET", "/v1/profiles", undefined, timeoutMs)).profiles;
// A badge poll authorizes this exact set of workspace IDs once. On rollout
// or version refusal, leave rediscovery and authorization to the next poll.
export const badgeInventory = (c: Connection, workspaceIds: string[]) =>
  requestGateway(c, "POST", "/v1/pods", { workspaceIds }, 3_000, true);
export const getInstance = async (c: Connection, workspaceId: string) =>
  statusResponse.parse(await call(c, "GET", instancePath(workspaceId))).sandbox;
// Progress is polled by the client. Return the current refusal before the status RPC times out.
export const getInstanceProgress = async (c: Connection, workspaceId: string) =>
  statusResponse.parse(await requestGateway(c, "GET", instancePath(workspaceId), undefined, 4_000, false)).sandbox;
// The failure in a crash-loop error from a launch: the replacement died too and was kept.
export function keptFailure(error: unknown): InstanceFailure | undefined {
  if (!(error instanceof ControllerError) || error.status !== 409) return undefined;
  const parsed = instanceFailure.safeParse(error.body?.failure);
  return parsed.success ? { ...parsed.data, replaced: false } : undefined;
}

// The most recent Pod failure for this workspace (controllers from v0.8.15).
export const getInstanceFailure = async (c: Connection, workspaceId: string) => {
  const result = await call<{ lastFailure?: unknown }>(c, "GET", instancePath(workspaceId), undefined, 5_000);
  const parsed = instanceFailure.safeParse(result.lastFailure);
  return parsed.success ? parsed.data : undefined;
};
export const stopInstance = (c: Connection, workspaceId: string) => call(c, "DELETE", instancePath(workspaceId));

export class InstanceWriterBlocked extends Error {
  constructor() {
    super("Workspace recovery blocked. The previous session writer has not been confirmed stopped. Ask an administrator to verify termination before retrying.");
  }
}

export class InstanceProvisioningPending extends Error {
  constructor() {
    super("The workspace is still provisioning. When it shows ready, use the launch retry for your original message.");
  }
}

// Creates the workspace if needed and waits until it is ready (the Gateway answers immediately).
export async function ensureInstance(
  c: Connection & { pool: string; privileged?: boolean },
  workspaceId: string,
  paths: { root: string; gitDir: string | null; git: GitLayout; ssh?: string[] },
  { timeoutMs = 25_000, intervalMs = 1000, credentialRevision, launchId, onStart, beforeRequest, deferHandoff }: { timeoutMs?: number; intervalMs?: number; credentialRevision?: string; launchId?: string; onStart?: (start: InstanceStart) => void; beforeRequest?: () => void; deferHandoff?: boolean } = {},
): Promise<(InstanceStart & { gitSubmodules?: string[]; podUid?: string }) | undefined> {
  let start: InstanceStart | undefined;
  const deadline = Date.now() + timeoutMs;
  const body = {
    profile: c.pool, privileged: c.privileged, root: paths.root, ...(paths.gitDir ? { gitDir: paths.gitDir } : {}),
    // The pod mounts this layout's code-execution paths read-only; the controller refuses launches without it.
    git: paths.git,
    // SSH file names only (never contents), which the pod mounts read-only from the shared home.
    ...(paths.ssh && { ssh: paths.ssh }),
    // Lets the controller refuse a warm pod built from older provider credentials and start cold.
    ...(credentialRevision ? { credentialRevision } : {}),
    ...(launchId ? { launchId } : {}),
  };
  for (;;) {
    const remaining = deadline - Date.now();
    if (remaining <= 0) throw new InstanceProvisioningPending();
    const response = await call<{ sandbox: InstanceStatus; start?: unknown }>(c, "PUT", instancePath(workspaceId), body, Math.min(remaining, 15_000), beforeRequest, deferHandoff ? 0 : remaining);
    beforeRequest?.();
    const { sandbox: instance } = response;
    if (instance?.stuckTerminatingSeconds !== undefined) throw new InstanceWriterBlocked();
    // The request that started the workspace says whether it claimed a warm pod (newer controllers; older ones omit it).
    const parsed = instanceStart.safeParse(response.start);
    if (!start && parsed.success) {
      start = parsed.data;
      onStart?.(start);
    }
    if (!instance?.deleting && (instance?.phase === "Failed" || instance?.phase === "Succeeded")) {
      throw new Error("The workspace stopped before it became ready. Stop it in Paseo and retry.");
    }
    if (instance?.ready && !instance.deleting) {
      // An older Gateway drops the layout and an older controller ignores it; either way the pod would
      // leave Git metadata writable that the daemon runs. Don't use it.
      if (instance.gitLayout !== paths.git.layout) {
        throw new Error("The running pod lacks Git metadata protection. Upgrade the Gateway and the " +
          "controllers to v0.8.10 or later, and stop any workspace started before that.");
      }
      // With the submodules the pod mounts writable, when the controller reports them.
      return start || instance.gitSubmodules || instance.podUid ? { ...start,
        ...(instance.gitSubmodules && { gitSubmodules: instance.gitSubmodules }),
        ...(instance.podUid && { podUid: instance.podUid }),
      } : undefined;
    }
    if (Date.now() + intervalMs > deadline) throw new InstanceProvisioningPending();
    await new Promise((r) => setTimeout(r, intervalMs));
  }
}

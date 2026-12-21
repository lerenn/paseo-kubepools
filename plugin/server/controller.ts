import type { GitLayout } from "./git.js";
import { readFileSync } from "node:fs";
import { request as httpsRequest } from "node:https";
import { z } from "zod";
import { compatibleSandboxApi, initialSandboxApi, levelForPeer, sandboxApiHeader, sandboxApiSupportedHeader, sandboxProfile,
  supportedSandboxApis } from "../shared/contracts.js";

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
    // The rest of the error response, such as a crash-looping sandbox's failure.
    public readonly body?: Record<string, unknown>,
  ) {
    super(message);
  }
}

const sandboxStatus = z.object({
  profile: z.string(),
  phase: z.string(),
  ready: z.boolean(),
  deleting: z.boolean(),
  podUid: z.string().uuid().optional(),
  // The Git metadata layout the pod protects (v0.8.10 and later).
  gitLayout: z.enum(["none", "standalone", "linked"]).optional(),
  // Submodules (module paths under .git/modules) whose Git metadata the pod mounts writable (v0.8.14 and later).
  gitSubmodules: z.array(z.string().max(1024)).max(128).optional(),
  // Set when the sandbox has been stopping for over 10 minutes without a confirmed writer stop.
  stuckTerminatingSeconds: z.number().int().nonnegative().optional(),
}).nullable();
const statusResponse = z.object({ sandbox: sandboxStatus });
// How a launch's sandbox was started: a claimed warm pod, or cold and why.
// Why a sandbox pod died, as the controller reports it.
const sandboxFailure = z.object({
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
export type SandboxFailure = z.infer<typeof sandboxFailure>;
// How a launch's sandbox was started: a claimed warm pod, or cold and why, and the dead pod it replaces.
const sandboxStart = z.object({
  warmOutcome: z.enum(["hit", "empty", "incompatible", "unavailable"]).optional(),
  warm: z.literal(true).optional(), cold: z.string().max(500).optional(), replaced: sandboxFailure.optional(),
}).refine((start) => start.warm || start.cold !== undefined || start.replaced);
export type SandboxStart = z.infer<typeof sandboxStart>;
export type SandboxStatus = z.infer<typeof sandboxStatus>;

// Retry only a named refusal before the sandbox operation was dispatched, using a fresh connection.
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
export class SandboxCapacityUnavailable extends GatewayUnavailable {}

const transientNetworkCodes = new Set(["EAI_AGAIN", "ECONNREFUSED", "ECONNRESET", "EHOSTUNREACH", "ENETUNREACH", "ETIMEDOUT"]);

function gatewayConnectionError(error: NodeJS.ErrnoException): ControllerError {
  const message = `Could not reach the Gateway (${error.code ?? error.message}).`;
  return error.code && transientNetworkCodes.has(error.code)
    ? new GatewayUnavailable(0, message)
    : new ControllerError(0, message);
}

// One JSON request to the Gateway. The token is read per call (a rotated file is picked up) and never logged.
function requestGateway<T>(c: Connection, method: string, path: string, body?: unknown, timeoutMs = 15_000, retried = false, beforeRequest?: () => void): Promise<T> {
  const parking = path.startsWith("/v1/parking/");
  const level = parking ? 2 : gatewayLevels.get(c.controllerUrl) ?? initialSandboxApi;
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
          [sandboxApiHeader]: String(level),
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
            if (size > 4096 || status !== 200 || res.headers[sandboxApiHeader] !== "2" ||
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
          if (method === "GET" && res.headers[sandboxApiHeader] === undefined && [502, 503, 504].includes(status)) {
            return reject(new GatewayUnavailable(status, `The Gateway answered ${status}.`));
          }
          const next = levelForPeer(res.headers[sandboxApiSupportedHeader]);
          if (next !== undefined) gatewayLevels.set(c.controllerUrl, next);
          if (status !== 409 && !compatibleSandboxApi(res.headers[sandboxApiHeader])) {
            return reject(new ControllerError(status, `The Gateway speaks sandbox API ${String(res.headers[sandboxApiHeader])}, ` +
              `but this plugin supports ${supportedSandboxApis.join(", ")}. Install the plugin release that matches the Gateway.`));
          }
          let parsed;
          try {
            parsed = JSON.parse(Buffer.concat(chunks).toString());
          } catch {
            return reject(new ControllerError(status, "The Gateway returned an invalid response."));
          }
          if (status === 503 && res.headers[rolloutRetryHeader] === "1") {
            const message = String(parsed?.error ?? "Sandbox leadership is changing.");
            if (message === "Stack Docker state storage is at capacity. Retry after a sandbox retires.") {
              return reject(new SandboxCapacityUnavailable(status, message));
            }
            const previousController = message === "This workspace is still running a command on the previous controller. Retry shortly.";
            return reject(new RolloutRefusal(status, message, previousController));
          }
          // A refused request was never acted on, so it is safe to resend at the level the Gateway serves.
          // The body is the same at every level today; see internal/gateway/upstream.go before adding a level.
          if (status === 409 && parsed?.sandboxApi && next !== undefined && next !== level && !retried) {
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
  connection: Connection & { expected?: { profile: string; privileged: boolean } },
  ...[action, input, beforeSend]: [action: "status", input: ParkingQuery] |
    [action: ParkingAction, input: ParkingChange, beforeSend?: () => void]
): Promise<ParkingStatus> {
  if (action !== "status" && action !== "park" && action !== "requeue") throw new Error("Invalid parking action.");
  const query = action === "status" ? parkingQuery.parse(input) : parkingChange.parse(input);
  const body = connection.expected ? { ...query, expectedProfile: connection.expected.profile,
    expectedPrivileged: connection.expected.privileged } : query;
  const result = await requestGateway<unknown>(connection, "POST", "/v1/parking/" + action, body, 15_000, false,
    action === "status" ? undefined : beforeSend);
  return readParkingResult(action, query, result);
}

const sandboxPath = (workspaceId: string) => `/v1/sandboxes/${encodeURIComponent(workspaceId)}`;

export const health = async (c: Connection) =>
  z.object({ ok: z.literal(true), type: z.literal("gateway") }).parse(await call(c, "GET", "/healthz"));
export const profiles = async (c: Connection, timeoutMs?: number) =>
  z.object({ profiles: z.array(sandboxProfile) }).parse(await call(c, "GET", "/v1/profiles", undefined, timeoutMs)).profiles;
export const getSandbox = async (c: Connection, workspaceId: string) =>
  statusResponse.parse(await call(c, "GET", sandboxPath(workspaceId))).sandbox;
// Progress is polled by the client. Return the current refusal before the status RPC times out.
export const getSandboxProgress = async (c: Connection, workspaceId: string) =>
  statusResponse.parse(await requestGateway(c, "GET", sandboxPath(workspaceId), undefined, 4_000, false)).sandbox;
// The failure in a crash-loop error from a launch: the replacement died too and was kept.
export function keptFailure(error: unknown): SandboxFailure | undefined {
  if (!(error instanceof ControllerError) || error.status !== 409) return undefined;
  const parsed = sandboxFailure.safeParse(error.body?.failure);
  return parsed.success ? { ...parsed.data, replaced: false } : undefined;
}

// The workspace's last sandbox failure, if its pod died recently (controllers from v0.8.15).
export const getSandboxFailure = async (c: Connection, workspaceId: string) => {
  const result = await call<{ lastFailure?: unknown }>(c, "GET", sandboxPath(workspaceId), undefined, 5_000);
  const parsed = sandboxFailure.safeParse(result.lastFailure);
  return parsed.success ? parsed.data : undefined;
};
export const stopSandbox = (c: Connection, workspaceId: string) => call(c, "DELETE", sandboxPath(workspaceId));

export class SandboxProvisioningPending extends Error {
  constructor() {
    super("The sandbox is still provisioning. When it shows ready, use the launch retry for your original message.");
  }
}

// Creates the sandbox if needed and waits until it is ready (the Gateway answers immediately).
export async function ensureSandbox(
  c: Connection & { profile: string; privileged?: boolean },
  workspaceId: string,
  paths: { root: string; gitDir: string | null; git: GitLayout; ssh?: string[] },
  { timeoutMs = 25_000, intervalMs = 1000, credentialRevision, launchId, onStart, beforeRequest, deferHandoff }: { timeoutMs?: number; intervalMs?: number; credentialRevision?: string; launchId?: string; onStart?: (start: SandboxStart) => void; beforeRequest?: () => void; deferHandoff?: boolean } = {},
): Promise<(SandboxStart & { gitSubmodules?: string[]; podUid?: string }) | undefined> {
  let start: SandboxStart | undefined;
  const deadline = Date.now() + timeoutMs;
  const body = {
    profile: c.profile, privileged: c.privileged, root: paths.root, ...(paths.gitDir ? { gitDir: paths.gitDir } : {}),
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
    if (remaining <= 0) throw new SandboxProvisioningPending();
    const response = await call<{ sandbox: SandboxStatus; start?: unknown }>(c, "PUT", sandboxPath(workspaceId), body, Math.min(remaining, 15_000), beforeRequest, deferHandoff ? 0 : remaining);
    beforeRequest?.();
    const { sandbox } = response;
    // The request that started the sandbox says whether it claimed a warm pod (newer controllers; older ones omit it).
    const parsed = sandboxStart.safeParse(response.start);
    if (!start && parsed.success) {
      start = parsed.data;
      onStart?.(start);
    }
    if (!sandbox?.deleting && (sandbox?.phase === "Failed" || sandbox?.phase === "Succeeded")) {
      throw new Error("The sandbox stopped before it became ready. Stop it in Paseo and retry.");
    }
    if (sandbox?.ready && !sandbox.deleting) {
      // An older Gateway drops the layout and an older controller ignores it; either way the pod would
      // leave Git metadata writable that the daemon runs. Don't use it.
      if (sandbox.gitLayout !== paths.git.layout) {
        throw new Error("The sandbox doesn't protect this workspace's Git metadata. Upgrade the Gateway and the " +
          "controllers to v0.8.10 or later, and stop any sandbox started before that.");
      }
      // With the submodules the pod mounts writable, when the controller reports them.
      return start || sandbox.gitSubmodules || sandbox.podUid ? { ...start,
        ...(sandbox.gitSubmodules && { gitSubmodules: sandbox.gitSubmodules }),
        ...(sandbox.podUid && { podUid: sandbox.podUid }),
      } : undefined;
    }
    if (Date.now() + intervalMs > deadline) throw new SandboxProvisioningPending();
    await new Promise((r) => setTimeout(r, intervalMs));
  }
}

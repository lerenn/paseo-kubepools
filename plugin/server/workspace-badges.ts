import type { PluginHandlerContext, PluginSettings } from "@getpaseo/plugin/server";
import type { z } from "zod";
import { podInventory, type ParkingObservation, type WorkspaceBadge, type WorkspaceProgress, type workspaceBadges } from "../shared/contracts.js";
import { executionChoice, executionKey } from "../shared/execution.js";
import { parkingId, type ParkingStatus } from "../shared/parking.js";
import { isConfigured, type settingsSchema } from "../shared/settings.js";
import { badgeInventory, ControllerError, GatewayUnavailable, parkingRequest, pools } from "./controller.js";

export function instanceLookupFailure(error: unknown): Pick<WorkspaceProgress, "sandbox" | "instanceLookupError"> {
  if (error instanceof GatewayUnavailable) {
    return { sandbox: "unknown", instanceLookupError: error.previousController ? "controller-draining" : "transient" };
  }
  if (error instanceof ControllerError && (error.status === 401 || error.status === 403)) {
    return { sandbox: "unknown", instanceLookupError: "unauthorized" };
  }
  return { sandbox: "unknown" };
}

type Dependencies = {
  settings: PluginSettings<typeof settingsSchema>;
  observationVersion(id: string): number | undefined;
  provisioning(id: string): boolean;
  checkout(cwd: string): Promise<WorkspaceProgress["checkout"]>;
  setup(id: string): Promise<WorkspaceProgress["setup"]>;
};

type Request = z.infer<typeof workspaceBadges.input>;
const podStates = { ready: "running", starting: "starting", terminating: "stopping", terminated: "failed", unknown: "unknown" } as const;

type Observation = ParkingObservation | "parked" | "running";

function observation(status: ParkingStatus): Observation {
  if (status.state === "unknown") return "transport";
  if (status.state !== "held") return status.state;
  switch (status.holdReason) {
    case "gateway_unavailable": case "authority_unavailable": case "not_enrolled": case "no_route": case "no_active_instance":
      return status.holdReason;
    default: return "conflict";
  }
}

// Slow parking lookups must not hold linked rows until the plugin RPC timeout.
async function before<T>(deadline: number, work: Promise<T>): Promise<T | undefined> {
  let timer: ReturnType<typeof setTimeout>;
  const timeout = new Promise<undefined>(resolve => {
    timer = setTimeout(() => resolve(undefined), Math.max(0, deadline - Date.now()));
  });
  try {
    return await Promise.race([work, timeout]);
  } finally {
    clearTimeout(timer!);
  }
}

// Only the daemon's current assignment can authorize a lookup. Client inputs
// select visible rows and pin the route the result will be displayed against.
export function createBadgeReader(deps: Dependencies, budgetMs = 4_000) {
  type Attempt = { started: number; seen: number; retryAt: number; refusal?: ParkingObservation };
  const attempts = new Map<string, Attempt>();
  const pending = new Map<string, Promise<Observation | undefined>>();

  return async ({ connectionId, revision, rows, availability }: Request, { paseo }: PluginHandlerContext): Promise<WorkspaceBadge[]> => {
    const deadline = Date.now() + budgetMs;
    const settings = await before(deadline, deps.settings.read());
    if (settings?.status !== "ready" || settings.revision !== revision) return [];
    const config = settings.values;
    const connection = config.connections.find(c => c.id === connectionId && isConfigured(c));
    if (!connection) return [];
    const requested = new Map(rows.map(row => [row.workspaceId, row]));
    if (requested.size !== rows.length) return [];

    async function assignments() {
      const result = new Map<string, string>();
      const seen = new Set<string>();
      let cursor: string | undefined;
      do {
        const page = await paseo.workspaces.list({ includeBackground: true, page: { limit: 200, cursor } });
        for (const w of page.entries) {
          const row = requested.get(w.id);
          if (!row || w.archivingAt || config.localWorkspaces.includes(w.id)) continue;
          const saved = config.workspaces.find(a => a.id === w.id);
          const choice = executionChoice.safeParse(w.metadata?.[executionKey]);
          const route = saved ?? (choice.success && choice.data !== "local" ? choice.data : undefined);
          if (route?.connectionId === connectionId && route.pool === row.pool && route.privileged === row.privileged) {
            result.set(w.id, w.workspaceDirectory ?? w.projectRootPath);
          }
        }
        cursor = page.pageInfo.nextCursor ?? undefined;
        if (!cursor || result.size === requested.size) break;
        if (seen.has(cursor) || Date.now() >= deadline + 1_000) return new Map<string, string>();
        seen.add(cursor);
      } while (cursor);
      const live = await deps.settings.read();
      return live.status === "ready" && live.revision === revision ? result : new Map<string, string>();
    }

    const assigned = await before(deadline, assignments());
    if (!assigned?.size) return [];
    const versions = new Map([...assigned.keys()].map(id => [id, deps.observationVersion(id)]));
    const unchanged = (id: string) => versions.get(id) !== undefined && versions.get(id) === deps.observationVersion(id);
    const workspaceIds = [...assigned.keys()].filter(unchanged);
    if (!workspaceIds.length) return [];
    // The ordinary workspace GET can retire Pods. Only the linked, read-only
    // inventory is suitable here. Never infer parking from absence alone.
    const snapshot = await before(deadline, Promise.all([
      badgeInventory(connection, workspaceIds)
        .then(value => podInventory.parse(value)).catch(instanceLookupFailure),
      pools(connection, 3_000).catch(() => []),
      Promise.all(workspaceIds.map(async (id): Promise<WorkspaceBadge> => ({
        ...requested.get(id)!, sandbox: "unknown",
        checkout: await deps.checkout(assigned.get(id)!).catch(() => undefined),
        setup: await deps.setup(id),
      }))),
    ]));
    if (!snapshot) return [];
    const [inventory, grants, badges] = snapshot;

    // Keep the turn order for visible assignments even when their cooldown
    // expires. Only retire history for rows that have left the polling set.
    const now = Date.now();
    for (const [key, { seen }] of attempts) if (seen + 120_000 <= now) attempts.delete(key);
    const candidates: { row: WorkspaceBadge; key: string }[] = [];
    for (const row of badges) {
      const id = row.workspaceId;
      const matches = grants.filter(p => p.id === row.pool);
      const grant = matches.length === 1 ? matches[0] : undefined;
      if (grant && (row.privileged === undefined || row.privileged === grant.privileged)) {
        row.label = grant.label;
        row.poolPrivilege = grant.privileged;
      }
      if (deps.provisioning(id)) row.sandbox = "starting";
      if (!("pods" in inventory)) {
        if (row.sandbox !== "starting") Object.assign(row, inventory);
        continue;
      }
      const linked = inventory.pods.filter(p => p.workspaceId === id);
      if (!grant || row.poolPrivilege === undefined || inventory.unavailable.some(
        name => !name || !grant.controller || name === grant.controller)) continue;
      const key = JSON.stringify([revision, connectionId, id, row.pool, row.privileged, versions.get(id), availability]);
      if (linked.length) {
        attempts.delete(key);
        const [pod] = linked;
        if (linked.length === 1 && !pod.warmPool && pod.pool === row.pool &&
            (!grant.controller || pod.controller === grant.controller)) {
          row.sandbox = pod.state === "terminating" && pod.stuckTerminatingSeconds !== undefined
            ? "stuck" : podStates[pod.state];
        } else if (availability) row.availability = "conflict";
        continue;
      }
      // A legacy assignment can still report linked progress, but cannot pin a parking read.
      if (row.privileged === undefined || row.sandbox === "starting" || row.checkout ||
          row.setup && row.setup.state !== "done" || !parkingId.safeParse(id).success) continue;
      // Older Gateways can report a complete empty inventory, but do not
      // acknowledge a missing link. An unlinked Pod might be this workspace.
      if (!grant.controller || inventory.pods.some(p => !p.controller)) continue;
      const visible = inventory.pods.filter(p => p.controller === grant.controller);
      const active = visible.filter(p => !p.warmPool);
      if (active.some(p => !p.workspaceId) || new Set(active.map(p => p.workspaceId)).size !== active.length) continue;
      if (availability) {
        row.inventoryClear = true;
        if (!visible.length) row.noVisiblePods = true;
      }
      const previous = attempts.get(key);
      if (previous) previous.seen = now;
      if (!previous || previous.retryAt <= now) candidates.push({ row, key });
      else if (availability) row.availability = previous.refusal;
    }

    // Give unobserved rows first turn on the next poll if a group runs out
    // of time. Share only in-flight reads. Never cache a positive result.
    candidates.sort((a, b) => (attempts.get(a.key)?.started ?? 0) - (attempts.get(b.key)?.started ?? 0));
    const confirmed = new Map<string, Observation>();
    for (let i = 0; i < candidates.length && Date.now() < deadline; i += 4) {
      const current = await before(deadline, assignments());
      if (!current || Date.now() >= deadline) break;
      const group = candidates.slice(i, i + 4).map(async ({ row, key }) => {
        const id = row.workspaceId;
        if (!current.has(id) || !unchanged(id) || deps.provisioning(id)) return;
        let read = pending.get(key);
        if (!read) {
          const attempt: Attempt = { started: Date.now(), seen: now, retryAt: 0 };
          attempts.set(key, attempt);
          const expected = { pool: row.pool, privileged: row.privileged! };
          read = parkingRequest({ ...connection, expected, availability }, "status", { workspaceId: id }).then(status => {
            if (status.workspaceId !== id || Date.now() >= deadline) return;
            const result = observation(status);
            if (result !== "running" && result !== "parked" && status.state === "held" && result !== "no_active_instance" && result !== "no_route") {
              attempt.retryAt = Date.now() + (result === "not_enrolled" ? 25_000 : 60_000);
              attempt.refusal = result;
            }
            return result;
          }).catch(() => {
            attempt.retryAt = Date.now() + 30_000;
            attempt.refusal = "transport";
            return attempt.refusal;
          }).finally(() => pending.delete(key));
          pending.set(key, read);
        }
        const result = await before(deadline, read);
        if (result && Date.now() < deadline) confirmed.set(id, result);
      });
      await Promise.all(group);
    }

    // Include linked, negative and failed observations in the final check.
    const latest = await before(deadline + 1_000, assignments());
    if (!latest) return [];
    return badges.filter(row => latest.has(row.workspaceId) && unchanged(row.workspaceId)).map(row => {
      const result = confirmed.get(row.workspaceId);
      if (deps.provisioning(row.workspaceId)) {
        row.sandbox = "starting";
        delete row.availability;
        delete row.noVisiblePods;
        delete row.inventoryClear;
      } else if (result === "parked") row.parked = true;
      else if (result === "running") {
        row.sandbox = "running";
        delete row.noVisiblePods;
        delete row.inventoryClear;
      } else if (result && availability) {
        row.availability = result;
        if (result === "no_active_instance") row.sandbox = "absent";
      }
      return row;
    });
  };
}

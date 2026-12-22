import { lifecycle } from "./lifecycle-log.js";
import { createHash } from "node:crypto";
import { mkdir, readFile, realpath, rename, stat, writeFile } from "node:fs/promises";
import { dirname, join, posix } from "node:path";
import { z } from "zod";
import type { WarmPreparation } from "../shared/contracts.js";
import { isConfigured, type Configuration, type NamedConnection } from "../shared/settings.js";
import { filePool, type ResolvedFileSlot } from "./files-only.js";
import { createWarmSizing, type WarmBounds, type WarmOutcome } from "./warm-sizing.js";
import { call, pools } from "./controller.js";
import { createBaseFetcher, type BaseFetcher } from "./base-fetch.js";
import { credentialRevision } from "./provider-files.js";
import { syncCredentialMirror } from "./credential-mirror.js";
import { prepareGitProtection } from "./git.js";
import { checkPreparedSubmodules } from "./warm-checkout.js";
import { discoverSshFiles, type SshSetting } from "./ssh-files.js";
import { qualifyBaseRef, type PoolKey, type Reservation, type ReservationStore } from "./prepared-worktree.js";

// How warm pods pick a project and base ref:
// every New workspace draft signal and every created workspace records (project, base branch) as the
// most recent target of its execution pool. Each controller pool with warmPoolCount = N keeps N
// reserved checkouts, assigned round-robin to its N most recently used targets (unused for 7 days
// expires). A draft for a target without any reserved checkout also prepares one unbound checkout,
// kept for 10 minutes, so Local and cold launches still skip the Git checkout.

const targetTtlMs = 7 * 24 * 60 * 60_000;
const draftTtlMs = 5 * 60_000;
const unboundTtlMs = 10 * 60_000;
const claimedGraceMs = 10 * 60_000;
const poolCacheMs = 60_000;
const observationTtlMs = 10_000;

type PoolSettings = { count: number; surge?: boolean; ssh?: SshSetting; bounds?: WarmBounds };
type PoolSizing = { endpointKey?: string; estimator: ReturnType<typeof createWarmSizing>; preparing: Map<string, number>; target?: number };

type PoolObservation = {
  at: number;
  endpointKey: string;
  fixed: number;
  bounds?: WarmBounds;
  target: number;
  ready: number;
  preparing: number;
  demandPerMinute?: number;
  p90LeadMs?: number;
};

async function endpointKey(connection: NamedConnection) {
  try {
    const token = (await readFile(connection.tokenFile, "utf8")).trim();
    if (token) return createHash("sha256").update(JSON.stringify([connection.controllerUrl, connection.caFile, token])).digest("hex");
  } catch {
    // Omit observations without a readable credential. Reconcile still reports its own failure.
  }
}

type Target = { projectId: string; repo: string; ref: string; pool: PoolKey | null; lastUsed: number };
const targetSchema = z.object({
  projectId: z.string(), repo: z.string(), ref: z.string(), lastUsed: z.number(),
  pool: z.object({ connectionId: z.string(), profile: z.string() }).nullable(),
});
const states = z.object({ reservations: z.array(z.object({
  id: z.string(), state: z.string(),
  // Why the controller replaced this reservation's warm pod (newer controllers; older ones omit it).
  preparing: z.object({ reason: z.string(), detail: z.string().optional() }).optional(),
  replaced: z.object({ reason: z.string(), detail: z.string().optional() }).optional(),
})) });
function preparingReason(reason: string | undefined) {
  switch (reason) {
    case "base-changed":
    case "checkout-mismatch":
    case "revision-mismatch":
    case "readiness-timeout":
    case "pod-create-failed":
    case "pod-not-live":
      return reason;
    default:
      return "other";
  }
}
const sameKey = (a: PoolKey | null, b: PoolKey | null) =>
  a === b || (a !== null && b !== null && a.connectionId === b.connectionId && a.profile === b.profile);
const sameTarget = (a: { repo: string; ref: string }, b: { repo: string; ref: string }) => a.repo === b.repo && a.ref === b.ref;

export type Execution = "local" | { connectionId: string; pool: string } | undefined;
const poolOf = (execution: Execution): PoolKey | null =>
  execution && execution !== "local" ? { connectionId: execution.connectionId, profile: execution.pool } : null;

export function createWarmPlanner(options: {
  configuration(): Promise<Configuration>;
  store: ReservationStore;
  files?: (config: Configuration) => Promise<ResolvedFileSlot[] | undefined>;
  stateDirectory: string;
  discover?: typeof pools;
  publish?: (connection: NamedConnection, body: unknown) => Promise<unknown>;
  syncCredentials?: () => Promise<unknown>;
  // The launch's Git checks for a reservation before its warm pod is offered (tests substitute it).
  protectGit?: typeof prepareGitProtection;
  sshFiles?: typeof discoverSshFiles;
  credentialRevision?: typeof credentialRevision;
  credentialIntervalMs?: number;
  intervalMs?: number;
  backgroundPreparation?: boolean;
  // Background fetch of reserved bases; `false` disables it (tests).
  fetcher?: BaseFetcher | false;
  log?: (message: string) => void;
}) {
  const { store, stateDirectory } = options;
  // Keep the entire Pod planner (including its async publication re-reads)
  // blind to the independent files-only namespace.
  const podReservations = () => store.list().filter(r => !r.files);
  const discover = options.discover ?? pools;
  const publish = options.publish ?? ((connection, body) => call(connection, "PUT", "/v1/warm-pool", body, 5_000));
  const targetsFile = join(stateDirectory, "targets.json");
  const log = options.log ?? ((message: string) => console.error(message));
  const publishFailures = new Set<string>();
  const eligibility = new Map<string, boolean>();
  const podStates = new Map<string, { state: string; replaced: boolean }>();
  let targets: Target[] = [];
  let draft: { repo: string; ref: string; projectId: string; pool: PoolKey | null; at: number } | undefined;
  const creating = new Map<string, { pool: PoolKey | null; at: number }>();
  const poolCache = new Map<string, { at: number; counts: Map<string, PoolSettings> }>();
  const sizing = new Map<string, PoolSizing>();
  const observations = new Map<string, PoolObservation>();
  let stopped = false;
  let timer: ReturnType<typeof setTimeout> | undefined;
  // A fetched base that moved triggers a pass, whose locked refresh moves the parked checkouts.
  const fetcher = options.fetcher === false ? undefined
    : options.fetcher ?? createBaseFetcher({ onMoved: () => schedule(0), urlFile: join(stateDirectory, "fetch-urls.json") });
  const shutdown = new AbortController();
  let recovery: Promise<void> | undefined;
  let running: Promise<void> = Promise.resolve();
  let preparation: Promise<void> | undefined;
  let cleanup: Promise<void> = Promise.resolve();
  let saving: Promise<void> = Promise.resolve();
  const background = new Set<Promise<unknown>>();
  function track(work: Promise<unknown>) {
    background.add(work);
    void work.finally(() => background.delete(work));
  }
  const retiring = new Set<string>();

  function retireAfterPublish(id: string) {
    if (retiring.has(id)) return;
    retiring.add(id);
    store.setPodReady?.(id, false);
    cleanup = cleanup.then(() => store.retire(id)).catch(() => undefined).finally(() => {
      retiring.delete(id);
      schedule(0);
    });
  }
  const prepareRetry = new Map<string, number>();

  async function loadTargets() {
    try {
      targets = z.array(targetSchema).parse(JSON.parse(await readFile(targetsFile, "utf8")));
    } catch {
      targets = [];
    }
  }
  async function saveTargets() {
    await mkdir(stateDirectory, { recursive: true, mode: 0o700 });
    await writeFile(targetsFile + ".tmp", JSON.stringify(targets), { mode: 0o600 });
    await rename(targetsFile + ".tmp", targetsFile);
  }

  async function use(projectId: string, repo: string, ref: string, execution: Execution, isDraft: boolean) {
    await recovery;
    if (stopped) return;
    const qualified = await qualifyBaseRef(repo, ref);
    if (stopped || !qualified) return;
    const pool = poolOf(execution);
    const target = { projectId, repo, ref: qualified, pool, lastUsed: Date.now() };
    if (isDraft) draft = { ...target, at: Date.now() };
    // The creation request carries the workspace's actual Execution; it wins over any draft.
    else creating.set(JSON.stringify([repo, qualified]), { pool, at: Date.now() });
    targets = [target, ...targets.filter((entry) => !(sameKey(entry.pool, pool) && sameTarget(entry, target)))]
      .filter((entry) => entry.lastUsed > Date.now() - targetTtlMs).slice(0, 256);
    saving = saving.then(saveTargets).catch(() => undefined);
    await saving;
    schedule(0);
  }

  async function warmCounts(connection: NamedConnection) {
    const cached = poolCache.get(connection.id);
    if (cached && cached.at > Date.now() - poolCacheMs) return cached.counts;
    const counts = new Map<string, PoolSettings>((await discover(connection, 5_000))
      .filter((pool) => pool.warmPoolSizing || (pool.warmPoolCount ?? 0) > 0)
      .map((pool) => [pool.id, { count: pool.warmPoolCount ?? 0, ssh: pool.ssh, surge: pool.warmPoolSurge, bounds: pool.warmPoolSizing }]));
    poolCache.set(connection.id, { at: Date.now(), counts });
    return counts;
  }

  // Desired reserved checkouts for one controller pool, as (target, count).
  function desired(pool: PoolKey, count: number) {
    const recent = targets.filter((entry) => sameKey(entry.pool, pool) && entry.lastUsed > Date.now() - targetTtlMs)
      .sort((a, b) => b.lastUsed - a.lastUsed).slice(0, count);
    const slots = new Map<string, { target: Target; count: number }>();
    for (let index = 0; recent.length && index < count; index++) {
      const target = recent[index % recent.length]!;
      const key = JSON.stringify([target.repo, target.ref]);
      slots.set(key, { target, count: (slots.get(key)?.count ?? 0) + 1 });
    }
    return slots;
  }

  async function reconcile() {
    // A callback may schedule a pass before startup has read all receipts.
    await recovery;
    if (stopped) return;
    if (store.needsRecovery?.()) {
      await store.load(shutdown.signal);
      if (stopped || store.needsRecovery() === "all") return;
    }
    const config = await options.configuration();
    const slots = store.needsRecovery?.() ? undefined : await options.files?.(config).catch(() => undefined);
    if (stopped) return;
    // Fetch the remote-tracking bases of reserved checkouts in the background.
    const fetchTargets = new Map(podReservations()
      .filter((r) => (["ready", "refreshing", "preparing"].includes(r.phase)) && r.ref.startsWith("refs/remotes/"))
      .map((r) => [JSON.stringify([r.repo, r.ref]), { repo: r.repo, ref: r.ref }]));
    const pools = new Map<string, PoolSettings & { pool: PoolKey; connection: NamedConnection }>();
    for (const connection of config.connections.filter(isConfigured)) {
      try {
        for (const [poolId, settings] of await warmCounts(connection)) {
          if (filePool(config, { connectionId: connection.id, profile: poolId })) continue;
          pools.set(JSON.stringify([connection.id, poolId]), { pool: { connectionId: connection.id, profile: poolId }, ...settings, connection });
        }
      } catch {
        // An unreachable controller keeps its reservations until it answers again.
        for (const r of podReservations()) if (r.pool?.connectionId === connection.id && !filePool(config, r.pool)) {
          pools.set(JSON.stringify([connection.id, r.pool.profile]), { pool: r.pool, count: -1, ...poolCache.get(connection.id)?.counts.get(r.pool.profile), connection });
        }
      }
    }
    // A verified base that cannot move in place is replaced alongside its old checkout.
    const needsReplacement = new Set<string>();
    for (const r of podReservations()) if (r.phase === "ready" && !retiring.has(r.id)) {
      const pool = r.pool && pools.get(JSON.stringify([r.pool.connectionId, r.pool.profile]));
      if (await store.refresh(r.id, pool ? pool.surge : false).catch(() => undefined) === "replacement-needed") {
        needsReplacement.add(r.id);
      }
    }
    const reservations = podReservations();
    for (const key of publishFailures) if (!pools.has(key)) publishFailures.delete(key);
    const activeIds = new Set(podReservations().map(({ id }) => id));
    for (const id of eligibility.keys()) if (!activeIds.has(id)) eligibility.delete(id);
    for (const id of podStates.keys()) if (!activeIds.has(id)) podStates.delete(id);
    for (const [key, until] of prepareRetry) if (until <= Date.now()) prepareRetry.delete(key);
    for (const key of sizing.keys()) {
      const pool = pools.get(key);
      if (!pool || (pool.count >= 0 && !pool.bounds)) sizing.delete(key);
    }
    for (const key of observations.keys()) if (!pools.has(key)) observations.delete(key);
    let prepared = false;
    let synced = false;
    const prepareOnce = async (target: { projectId: string; repo: string; ref: string }, pool: PoolKey | null, files?: string) => {
      const key = JSON.stringify([target.repo, target.ref, pool, files]);
      if (prepared || stopped || preparation || (prepareRetry.get(key) ?? 0) > Date.now()) return;
      prepared = true;
      const started = Date.now();
      preparation = store.prepare(target.projectId, target.repo, target.ref, pool, files).catch(() => undefined)
        .then((reservation) => {
          if (reservation) {
            prepareRetry.delete(key);
            if (pool && !files) sizing.get(JSON.stringify([pool.connectionId, pool.profile]))?.preparing.set(reservation.id, started);
          } else {
            prepareRetry.set(key, Date.now() + 30_000);
          }
        }).finally(() => {
          preparation = undefined;
          schedule(0);
        });
      if (!options.backgroundPreparation) await preparation;
    };

    // A grant outage suspends reconciliation. Removal, revocation or a new binding
    // retires only an untouched spare. Never overlap replacements in the same slot.
    if (slots) {
      const ready = new Set<string>();
      for (const r of store.list()) {
        if (!r.files) continue;
        if (r.phase === "claimed") {
          if ((r.claimedAt ?? 0) <= Date.now() - claimedGraceMs) await store.retire(r.id);
          continue;
        }
        if (r.phase !== "ready" && !(r.phase === "preparing" && r.checkpoint)) continue;
        const slot = slots.find(t => t.files === r.files);
        if (!slot || ready.has(r.files)) await store.retire(r.id);
        else if (r.phase === "ready" && await store.refresh(r.id, false, slot.entry).catch(() => undefined) === "files-current") {
          ready.add(r.files);
          fetchTargets.set(JSON.stringify([slot.repo, slot.ref]), { repo: slot.repo, ref: slot.ref });
        }
      }
      for (const slot of slots) {
        const existing = store.list().filter(r => r.files && sameKey(slot.pool, r.pool) && r.phase !== "claimed");
        if (!existing.length || (existing.length === 1 && existing[0].files === slot.files &&
            existing[0].phase === "preparing" && existing[0].checkpoint)) {
          await prepareOnce(slot, slot.pool, slot.files);
        }
      }
    }

    if (fetcher && !stopped) track(fetcher.tick([...fetchTargets.values()]).catch(() => undefined));

    for (const [poolName, { pool, count, connection, ssh, bounds, surge }] of pools) {
      const credentialKey = await endpointKey(connection);
      let dynamic = sizing.get(poolName);
      let targetCount = count;
      let estimate: ReturnType<PoolSizing["estimator"]["size"]> | undefined;
      if (bounds) {
        if (!dynamic || dynamic.endpointKey !== credentialKey) {
          dynamic = { endpointKey: credentialKey, estimator: createWarmSizing(), preparing: new Map() };
          sizing.set(poolName, dynamic);
        }
        estimate = dynamic.estimator.size(bounds, count, Date.now());
        const { target, eligible, p90 } = estimate;
        if (dynamic.target !== target) {
          log(JSON.stringify({ msg: "warm pool target changed", action: "warm-pool-target", profile: pool.profile,
            connection: connection.id, target, eligibleLaunches: eligible, p90LeadMs: p90 ?? null }));
          dynamic.target = target;
        }
        targetCount = target;
      }
      const mine = reservations.filter((r) => sameKey(r.pool, pool) && !retiring.has(r.id));
      let wanted = 0;
      const extra: Reservation[] = [];
      const surplus = new Set<string>();
      if (targetCount >= 0) {
        let preferred = 0;
        const slots = desired(pool, targetCount);
        wanted = [...slots.values()].reduce((sum, slot) => sum + slot.count, 0);
        const open = mine.filter((r) => ["ready", "preparing", "refreshing"].includes(r.phase));
        for (const r of open) {
          const slot = slots.get(JSON.stringify([r.repo, r.ref]));
          if (slot && slot.count > 0 && !needsReplacement.has(r.id)) {
            slot.count--;
            preferred++;
            if (r.phase === "preparing" && r.checkpoint) await prepareOnce(slot.target, pool);
          } else {
            extra.push(r);
          }
        }
        // Keep obsolete but verified standbys in the desired budget until
        // their replacements arrive. An actual pool shrink releases excess.
        extra.sort((a, b) => Number(podStates.get(b.id)?.state === "ready" && !needsReplacement.has(b.id)) -
          Number(podStates.get(a.id)?.state === "ready" && !needsReplacement.has(a.id)));
        const keep = surge ? Math.max(0, wanted - preferred) +
          Math.min(preferred, Math.max(0, open.length - wanted)) : 0;
        for (const r of extra.splice(keep)) {
          if (r.phase !== "ready" && !(r.phase === "preparing" && r.checkpoint)) continue;
          surplus.add(r.id);
          dynamic?.preparing.delete(r.id);
        }
        if (!surge || (wanted > 0 && preferred + extra.length < 2 * wanted)) {
          for (const { target, count: missing } of slots.values()) {
            if (missing > 0) await prepareOnce(target, pool);
          }
        }
      }
      // Publish an acknowledged standby during claim verification without asking for a new pod.
      const claimInFlight = (r: Reservation) => (r.phase === "claiming" && (r.claimHoldUntil ?? 0) > Date.now()) ||
        (r.phase === "claimed" && !r.released && (r.claimedAt ?? 0) > Date.now() - claimedGraceMs);
      const candidates = podReservations().filter((r) => sameKey(r.pool, pool) &&
        (claimInFlight(r) || (!retiring.has(r.id) && !surplus.has(r.id) &&
          (r.phase === "ready" || r.phase === "refreshing"))));
      // A warm pod mounts its checkout's Git metadata before any launch, so it gets the launch's checks
      // first. An unclaimed reservation's admin directory is parked.
      const published: typeof candidates = [];
      for (const r of candidates) {
        if (r.phase === "claimed" || r.phase === "claiming") { published.push(r); continue; }
        const identity = { reservationId: r.id, connectionId: pool.connectionId, profile: pool.profile };
        try {
          await (options.protectGit ?? prepareGitProtection)({ root: r.path, commonDir: r.commonDir, layout: "linked", admin: r.id, parked: true });
          if (r.submodules) await checkPreparedSubmodules(r, r.submodules, false);
          published.push(r);
          if (eligibility.get(r.id) !== true) lifecycle("reservation", "eligible", identity, { write: log });
          eligibility.set(r.id, true);
        } catch {
          // A claim can unpark the admin directory while this pass checks it.
          // Its own verification decides whether to keep the standby.
          const current = podReservations().find(({ id }) => id === r.id);
          if (current && (current.phase === "claiming" || current.phase === "claimed")) continue;
          store.setPodReady?.(r.id, false);
          if (r.submodules) retireAfterPublish(r.id);
          if (eligibility.get(r.id) !== false) lifecycle("reservation", "ineligible", identity, { reason: "checkout-mismatch", write: log });
          eligibility.set(r.id, false);
        }
      }
      if (dynamic) {
        for (const [id, started] of dynamic.preparing) {
          if (!candidates.some((r) => r.id === id && r.phase !== "claimed") || Date.now() - started > 30 * 60_000) {
            dynamic.preparing.delete(id);
          }
        }
      }
      try {
        // Keep workspace credentials current before any warm pod is created from them.
        if (!synced) {
          synced = true;
          await (options.syncCredentials ?? syncCredentialMirror)().catch(() => undefined);
        }
        const credential = await (options.credentialRevision ?? credentialRevision)(pool.connectionId, pool.profile);
        const files = ssh && await (options.sshFiles ?? discoverSshFiles)(ssh).catch(() => []);
        // Re-read claims after all asynchronous verification and file discovery.
        const eligible = new Set(published.map(({ id }) => id));
        const verified = podReservations().filter((r) => sameKey(r.pool, pool) &&
          (claimInFlight(r) || (eligible.has(r.id) && (r.phase === "ready" || r.phase === "refreshing"))));
        const unclaimed = verified.filter((r) => r.phase === "ready" || r.phase === "refreshing");
        const extraIds = new Set(extra.map(({ id }) => id));
        const obsolete = extra.filter((r) => unclaimed.some(({ id }) => id === r.id));
        const incoming = unclaimed.filter((r) => !extraIds.has(r.id)).reverse();
        const handoffs = new Map<string, string>();
        if (surge) {
          const count = Math.min(obsolete.length, incoming.length, unclaimed.length - wanted);
          for (let i = 0; i < count; i++) handoffs.set(obsolete[i]!.id, incoming[i]!.id);
        }
        const response = states.parse(await publish(connection, {
          profile: pool.profile,
          ...(surge && { standbyTarget: wanted }),
          credentialRevision: credential,
          reservations: verified.map((r) => ({
            id: r.id, root: r.path, gitDir: r.commonDir, claimed: r.phase === "claimed" || r.phase === "claiming",
            ...(handoffs.has(r.id) && { retireFor: handoffs.get(r.id) }),
            ...(surge && needsReplacement.has(r.id) && { baseStale: true }),
            ...(r.submodules?.length && { submodules: r.submodules.map(({ module, admin }) => ({ module, admin })) }),
          })),
          // The same SSH files a launch would offer, so a warm pod matches it.
          ...(files && { ssh: files }),
        }));
        const claimed = new Set(verified.filter(claimInFlight).map(({ id }) => id));
        for (const id of surplus) if (!claimed.has(id)) retireAfterPublish(id);
        const identity = { connectionId: pool.connectionId, profile: pool.profile };
        if (publishFailures.delete(poolName)) lifecycle("pool", "ready", identity, { write: log });
        const reported = new Map(response.reservations.map((entry) => [entry.id, entry.state]));
        for (const { id } of published) store.setPodReady?.(id, reported.get(id) === "ready" && !needsReplacement.has(id));
        for (const { id, state, replaced, preparing } of response.reservations) {
          const started = dynamic?.preparing.get(id);
          if (dynamic && state === "ready" && started !== undefined && published.some((r) => r.id === id && r.phase !== "claimed")) {
            dynamic.estimator.ready(started, Date.now());
            dynamic.preparing.delete(id);
          }
          if (!activeIds.has(id) && !published.some((entry) => entry.id === id)) continue;
          const reservation = { ...identity, reservationId: id };
          const previous = podStates.get(id);
          if ((replaced || (preparing && preparing.reason !== "pod-starting")) && !previous?.replaced) lifecycle("pool", "retry", reservation, {
            reason: preparingReason((replaced ?? preparing)?.reason), write: log,
          });
          if (state !== previous?.state && (state === "starting" || state === "ready" || state === "assigned")) {
            lifecycle("pool", state, reservation, { write: log });
          }
          podStates.set(id, { state, replaced: Boolean(replaced || (preparing && preparing.reason !== "pod-starting")) });
          if (state === "assigned") await store.retire(id);
          if (state === "retired" && handoffs.has(id)) retireAfterPublish(id);
        }
        const acknowledgedAt = Date.now();
        if (credentialKey && credentialKey === await endpointKey(connection)) {
          const active = podReservations().filter((r) => sameKey(r.pool, pool) && !retiring.has(r.id) &&
            !surplus.has(r.id) && !needsReplacement.has(r.id));
          const ready = active.filter((r) => r.phase === "ready" && eligible.has(r.id) && reported.get(r.id) === "ready").length;
          const preparing = active.filter((r) => r.phase === "preparing" ||
            ((r.phase === "ready" || r.phase === "refreshing") && eligible.has(r.id) &&
              (reported.get(r.id) === "starting" || reported.get(r.id) === "preparing"))).length;
          observations.set(poolName, {
            at: acknowledgedAt, endpointKey: credentialKey, fixed: count, bounds,
            target: targetCount, ready, preparing, demandPerMinute: estimate?.demandPerMinute, p90LeadMs: estimate?.p90,
          });
        } else {
          observations.delete(poolName);
        }
      } catch {
        observations.delete(poolName);
        for (const { id } of published) store.setPodReady?.(id, false);
        if (!publishFailures.has(poolName)) {
          publishFailures.add(poolName);
          lifecycle("pool", "failed", { connectionId: pool.connectionId, profile: pool.profile }, { reason: "unavailable", write: log });
        }
      }
      for (const r of podReservations()) {
        if (sameKey(r.pool, pool) && r.phase === "claimed" && (r.claimedAt ?? 0) <= Date.now() - claimedGraceMs) {
          await store.retire(r.id);
        }
      }
    }

    // Reservations of pools that no longer have a warm pool, and expired unbound checkouts.
    for (const r of podReservations()) {
      const orphaned = r.pool !== null && !pools.has(JSON.stringify([r.pool.connectionId, r.pool.profile]));
      const stale = r.pool === null && r.created <= Date.now() - unboundTtlMs;
      const claimedLong = r.phase === "claimed" && (r.claimedAt ?? 0) <= Date.now() - claimedGraceMs;
      if ((orphaned && (r.phase === "ready" || (r.phase === "preparing" && r.checkpoint))) || (stale && r.phase === "ready") || claimedLong) await store.retire(r.id);
    }
    if (draft && !(draft.pool && filePool(config, draft.pool)) && draft.at > Date.now() - draftTtlMs &&
        !podReservations().some((r) => sameTarget(r, draft!) && ["ready", "preparing"].includes(r.phase))) {
      await prepareOnce(draft, null);
    }
  }

  let due = Infinity;
  let scheduledPass = false;
  let rerun = false;
  let credentialTimer: ReturnType<typeof setInterval> | undefined;
  function schedule(delay = options.intervalMs ?? 5_000) {
    if (stopped) return;
    if (scheduledPass) {
      if (delay === 0) rerun = true;
      return;
    }
    // Never postpone an earlier pass, such as one requested by a draft.
    if (Date.now() + delay >= due) return;
    clearTimeout(timer);
    due = Date.now() + delay;
    timer = setTimeout(() => {
      due = Infinity;
      scheduledPass = true;
      running = running.then(reconcile).catch(() => {
        console.error("KubePools could not reconcile prepared checkouts and warm pods.");
      }).finally(() => {
        scheduledPass = false;
        const delay = rerun ? 0 : undefined;
        rerun = false;
        schedule(delay);
      });
    }, delay);
    timer.unref?.();
  }

  return {
    async start() {
      if (stopped || recovery) return recovery;
      recovery = store.load(shutdown.signal).then(() => stopped ? undefined : loadTargets());
      await recovery;
      if (stopped) return;
      schedule(0);
      // Keep the credential mirror current for every workspace, with or without warm pools.
      // Skip a tick while the previous sync is still running, for example on a hung volume.
      let syncing = false;
      const sync = () => {
        if (syncing || stopped) return;
        syncing = true;
        track((options.syncCredentials ?? syncCredentialMirror)().catch(() => undefined).finally(() => { syncing = false; }));
      };
      sync();
      credentialTimer = setInterval(sync, options.credentialIntervalMs ?? 5_000);
      credentialTimer.unref?.();
    },
    replenish: () => schedule(0),
    // New workspace draft: project, base branch and the selected Execution.
    draft: (projectId: string, repo: string, ref: string, execution: Execution) => use(projectId, repo, ref, execution, true),
    async observation(connection: NamedConnection, poolId: string) {
      const credentialKey = await endpointKey(connection);
      const selected = (await discover(connection, 5_000)).find(({ id }) => id === poolId);
      if (stopped || !selected || !credentialKey || credentialKey !== await endpointKey(connection)) return;
      const fixed = selected.warmPoolCount ?? 0;
      const bounds = selected.warmPoolSizing;
      const current = observations.get(JSON.stringify([connection.id, poolId]));
      const observed = current && current.at > Date.now() - observationTtlMs &&
        current.endpointKey === credentialKey && current.fixed === fixed &&
        current.bounds?.min === bounds?.min && current.bounds?.max === bounds?.max;
      const sample = observed ? {
        target: current.target, ready: current.ready, preparing: current.preparing,
        demandPerMinute: current.demandPerMinute, p90LeadMs: current.p90LeadMs,
      } : undefined;
      return bounds ? { mode: "auto" as const, ...bounds, ...sample }
        : { mode: "fixed" as const, target: fixed, ...sample };
    },
    preparations(): WarmPreparation[] {
      if (stopped) return [];
      return store.list().flatMap((reservation): WarmPreparation[] => {
        const { id, pool, phase, submodules } = reservation;
        if (!pool || reservation.files) return [];
        const status = phase === "preparing" ? (submodules ? "submodules" : "checkout")
          : phase === "ready" && eligibility.get(id) === true && !podStates.has(id) ? "waiting" : undefined;
        return status ? [{
          reservationId: id, connectionId: pool.connectionId, pool: pool.profile, status,
          ...(phase === "preparing" && reservation.created > 0 && !reservation.checkpoint &&
            { startedAt: reservation.created }),
        }] : [];
      });
    },
    // A created workspace keeps its target warm for its pool.
    created: (projectId: string, repo: string, ref: string, execution: Execution) => use(projectId, repo, ref, execution, false),
    launch(connectionId: string, poolId: string, workspaceId: string, gitDir: string, outcome: WarmOutcome) {
      const pool = { connectionId, profile: poolId };
      const dynamic = sizing.get(JSON.stringify([connectionId, poolId]));
      const now = Date.now();
      if (!dynamic || !targets.some((target) => sameKey(target.pool, pool) && target.repo === dirname(gitDir)
        && target.lastUsed > now - targetTtlMs)) return;
      if (dynamic.estimator.launch(workspaceId, outcome, now) && (outcome === "hit" || outcome === "empty")) schedule(0);
    },
    // Which pool the worktree manager should prefer for this project and base.
    preference(repo: string, ref: string): PoolKey | null | undefined {
      const created = creating.get(JSON.stringify([repo, ref]));
      if (created && created.at > Date.now() - 60_000) return created.pool;
      return draft && draft.at > Date.now() - draftTtlMs && sameTarget(draft, { repo, ref }) ? draft.pool : undefined;
    },
    reconcileNow: () => (running = running.then(reconcile).catch(() => {
      console.error("KubePools could not reconcile prepared checkouts and warm pods.");
    })),
    async stop() {
      stopped = true;
      shutdown.abort();
      clearTimeout(timer);
      clearInterval(credentialTimer);
      fetcher?.stop();
      await Promise.all([recovery, running, preparation, saving, ...background]);
      await cleanup;
    },
  };
}

export type WarmPlanner = ReturnType<typeof createWarmPlanner>;
export type { Reservation };

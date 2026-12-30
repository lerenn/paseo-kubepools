import { readMemory } from "./server/memory-diagnostics.js";
import { randomUUID } from "node:crypto";
import { lifecycle, type Identity } from "./server/lifecycle-log.js";
import { mkdir, readFile, rename, rm, writeFile } from "node:fs/promises";
import { homedir } from "node:os";
import { dirname, join } from "node:path";
import { defineAgentTool, type PluginServerContext } from "@getpaseo/plugin/server";
import { z } from "zod";
import { podsList, portForwards, tcpPort, controllerCheck, executionOptions, prepareCheckout, prepareSettingsSave, poolMounts, readPoolMounts, readWarmPool, setPoolMount, instanceRestarts, instanceStop, workspaceSetupRetry, workspaceSetupStatus, workspaceLaunchStatus, workspaceBadges, workspacesList, workspaceProgress, type BadgeAssignment, type WorkspaceProgress, type WorkspaceSetup } from "./shared/contracts.js";
import { isConfigured, workspaceRoute, poolSettings, type Configuration } from "./shared/settings.js";
import { call, GatewayUnavailable, InstanceCapacityUnavailable, getInstance, getInstanceFailure, getInstanceProgress, health, pools, InstanceWriterBlocked, InstanceProvisioningPending, stopInstance } from "./server/controller.js";
import { createControllerHandoff } from "./server/controller-handoff.js";
import { createBadgeReader } from "./server/workspace-badges.js";
import { registerParking } from "./server/parking.js";
import { createPortForwards } from "./server/port-forward.js";
import { createCrashRecovery } from "./server/crash-recovery.js";
import { EnsureRetry, serveEnsureSocket } from "./server/ensure-socket.js";
import { clearEnsureSocket, setEnsureSocket } from "./server/launch.js";
import { checkController } from "./server/check.js";
import { InstanceRepositoryPending, wrapFor, type LaunchInput } from "./server/hooks.js";

import { executionChoice, executionKey, executionPools, withWorkspaceExecution } from "./shared/execution.js";
import type { PaseoApi } from "@getpaseo/client";
import { listPods } from "./server/pods.js";
import { createFileClaims, createFileTargets, registeredProject } from "./server/files-only.js";
import { createWarmPlanner } from "./server/warm-pool.js";
import { prepareWorkspaceCreation, workspaceCreationExecution } from "./server/workspace-creation.js";
import { warmSubmodulePolicy } from "./server/warm-checkout.js";
import { CheckoutWaitTimeout, createReservationStore } from "./server/prepared-worktree.js";
import { configureSafeGit, trustFileName } from "./server/safe-git.js";
import { checkRoutingChange } from "./server/routing.js";
import { withDaemonPaths } from "./server/mount-view.js";
import { createSetupGate, setupFor, shortWaitSeconds, type SetupJob } from "./server/worktree-setup.js";
import { resolveRepo } from "./server/repo.js";
import { prepareGitProtection } from "./server/git.js";
import { verifyBaseOnOrigin, verifyCheckout } from "./server/verify-checkout.js";
import { runSafeGit } from "./server/safe-git.js";

export default function contribute(server: PluginServerContext) {
  const settings = server.registerSettings(poolSettings);
  async function configuration(): Promise<Configuration> {
    const result = await settings.read();
    if (result.status !== "ready") throw new Error("KubePools settings are invalid. Open KubePools to fix them.");
    return result.values;
  }
  // Prepared checkouts are built into New workspace; warm pods of every pool mount one each.
  const paseoHome = process.env.PASEO_HOME ?? join(homedir(), ".paseo");
  // Programs a repository legitimately configures (git-crypt, LFS…) are trusted as first seen.
  configureSafeGit({ trustFile: trustFileName(paseoHome) });
  const worktreesBase = join(paseoHome, "worktrees");
  // Paseo supplies its project directory API on callbacks, not at contribution time.
  let projects: PaseoApi["projects"] | undefined;
  const fileClaims = createFileClaims();
  const fileTargets = createFileTargets({
    configuration, discover: pools, projects: async () => (await projects?.list())?.projects,
  });
  const reservations = createReservationStore(worktreesBase, {
    async warmSetup(reservation) {
      if (reservation.files) return fileTargets.policy(reservation);
      const { repo, pool } = reservation;
      if (!pool) return;
      const config = await configuration();
      const entry = await setupFor(config.worktreeSetup, { sourceCheckout: repo, pool: `${pool.connectionId}/${pool.profile}` });
      if (!entry) return;
      return warmSubmodulePolicy(entry, reservation);
    },
  });
  const setupGate = createSetupGate();
  // Before launching, mount the submodules created during setup. Replace the
  // unused Pod if it lacks those mounts.
  const startAfterSetup = (paseo: PaseoApi, workspaceId: string, cwd: string) => async () => {
    await launch({ workspaceId, cwd, env: {} }, paseo, { gate: false, withSetup: false, timeoutMs: 5 * 60_000, replaceStale: true });
  };
  // The configured setup for a workspace's checkout and execution pool, if any.
  async function setupJob(config: Configuration, workspaceId: string, cwd: string): Promise<SetupJob | undefined> {
    const route = workspaceRoute(config, workspaceId);
    if (!route?.workspace.pool || !config.worktreeSetup.length) return undefined;
    const repo = await resolveRepo(cwd);
    const sourceCheckout = repo.gitDir ? dirname(repo.gitDir) : repo.root;
    const entry = await setupFor(config.worktreeSetup, { sourceCheckout, pool: `${route.workspace.connectionId}/${route.workspace.pool}` });
    // Setup runs repository code on the daemon: only on a base origin's protected branch holds, and only
    // on a worktree whose files are exactly that commit's (workspaces can write refs and objects).
    const before = async () => {
      const commit = await runSafeGit(repo.root, ["rev-parse", "--verify", "HEAD^{commit}"], { timeoutMs: 10_000 });
      await verifyBaseOnOrigin({ sourceCheckout, commit, ...(entry?.baseBranches && { branches: entry.baseBranches }) });
      // A workspace started before refs/replace was read-only could still plant replace refs; refuse them here too.
      await prepareGitProtection({ root: repo.root, commonDir: repo.gitDir ?? join(repo.root, ".git"), layout: repo.git.layout,
        ...(repo.git.layout === "linked" && { admin: repo.git.admin }) });
      await verifyCheckout({ worktree: repo.root, commit, commonDir: repo.gitDir ?? join(repo.root, ".git") });
    };
    return entry && { worktree: repo.root, sourceCheckout, entry, before };
  }
  const planner = createWarmPlanner({
    configuration, store: reservations, files: fileTargets.resolve, backgroundPreparation: true, stateDirectory: join(worktreesBase, ".sandbox-reservations"),
  });
  void planner.start().catch(() => console.error("KubePools could not load prepared checkouts."));
  let disposed = false;
  function attachProjects(paseo: PaseoApi) {
    const next = paseo?.projects;
    if (disposed || !next || projects === next) return;
    projects = next;
    planner.replenish();
  }
  async function gitProject(paseo: PaseoApi, projectId: string | undefined, cwd?: string) {
    // Only callback entry can replace the planner's project directory.
    if (disposed || !projectId && !cwd) return;
    const { projects } = await paseo.projects.list();
    return registeredProject(projects, projectId, cwd);
  }
  const legacySweeps = new Map<string, number>();
  // Remove v0.6.x prepared checkouts no workspace uses, at most every 30 minutes per project.
  async function sweepLegacy(paseo: PaseoApi, repo: string) {
    if ((legacySweeps.get(repo) ?? 0) > Date.now() - 30 * 60_000) return;
    legacySweeps.set(repo, Date.now());
    // Every page; a failed or partial listing aborts the sweep.
    const directories: string[] = [];
    let cursor: string | undefined;
    for (let page = 0; ; page++) {
      if (page > 1000) return;
      const { entries, pageInfo } = await paseo.workspaces.list({ includeBackground: true, page: { limit: 200, ...(cursor && { cursor }) } });
      for (const entry of entries) {
        for (const path of [entry.workspaceDirectory, entry.projectRootPath]) if (typeof path === "string" && path) directories.push(path);
      }
      if (!pageInfo) return;
      if (!pageInfo.hasMore) break;
      if (!pageInfo.nextCursor) return;
      cursor = pageInfo.nextCursor;
    }
    // v0.6 kept its records next to its config file (PASEO_HOME unless relocated).
    const legacyConfig = process.env.PASEO_SANDBOX_PREPARED_WORKTREE_CONFIG;
    const { removed, kept } = await reservations.sweepLegacy(repo, directories,
      [paseoHome, ...(legacyConfig ? [dirname(legacyConfig)] : [])]);
    if (removed.length || kept.length) {
      console.log(`KubePools removed ${removed.length} unused legacy prepared checkouts and kept ${kept.length}.`);
    }
  }
  server.handle(prepareCheckout, async ({ projectId, ref, execution }, { paseo }) => {
    attachProjects(paseo);
    const project = await gitProject(paseo, projectId);
    if (project && !disposed) {
      await planner.draft(project.projectId, project.projectRootPath, ref, execution);
      if (!disposed) void sweepLegacy(paseo, project.projectRootPath).catch(() => undefined);
    }
    return {};
  });
  // Hold launches until the settings write changes the revision or the client disappears.
  let save: { revision: string; expires: number } | undefined;
  let routingOperations = 0;
  // Dead workspace pods: their replacement is logged and shown on the workspace badge, and agents whose
  // turn they ended are reopened and asked to continue.
  let recoveryApi: PaseoApi | undefined;
  const handoff = createControllerHandoff({
    async deadlineMs() {
      if (!recoveryApi) return undefined;
      const seconds = (await configuration()).controllerHandoffDeadlineSeconds;
      return seconds === undefined ? undefined : seconds * 1000;
    },
    agent: (id) => recoveryApi!.agents.ref(id),
    async draining(workspaceId) {
      const workspace = await recoveryApi?.workspaces.ref(workspaceId).refresh();
      if (!workspace || workspace.archivingAt) return false;
      const route = workspaceRoute(withWorkspaceExecution(await configuration(), [workspace]), workspaceId);
      if (!route || !isConfigured(route.connection)) return false;
      try {
        await getInstanceProgress(route.connection, workspaceId);
        return false;
      } catch (error) {
        if (error instanceof GatewayUnavailable && error.previousController) return true;
        throw error;
      }
    },
    log: (error) => console.error("KubePools: controller handoff:", error),
  });
  let handoffStopped = false;
  let handoffTimer: ReturnType<typeof setTimeout>;
  let nextHandoffDiscovery = 0;
  async function pollHandoff() {
    try {
      if (recoveryApi && Date.now() >= nextHandoffDiscovery) {
        nextHandoffDiscovery = Date.now() + 30_000;
        if ((await configuration()).controllerHandoffDeadlineSeconds !== undefined) {
          let cursor: string | undefined;
          do {
            const list = await recoveryApi.agents.list({ scope: "active", includeBackground: true, filter: { statuses: ["idle", "running"] }, page: { limit: 100, cursor } });
            for (const { agent } of list.entries) {
              if (agent.workspaceId) handoff.track(agent.id, agent.workspaceId);
            }
            cursor = list.pageInfo.nextCursor ?? undefined;
          } while (cursor && !handoffStopped);
        }
      }
      await handoff.poll();
    } catch (error) {
      console.error("KubePools: could not check controller handoffs:", error);
    } finally {
      if (!handoffStopped) handoffTimer = setTimeout(() => void pollHandoff(), 5_000).unref();
    }
  }
  void pollHandoff();
  const crashRecovery = createCrashRecovery({
    async memoryDiagnostics(workspaceId) {
      if (!recoveryApi) return undefined;
      const connection = await resolveWorkspaceConnection(workspaceId, recoveryApi)();
      if (!connection.pool) return undefined;
      return readMemory({ ...connection, pool: connection.pool }, workspaceId);
    },
    async workspaceReady(workspaceId) {
      if (!recoveryApi) return false;
      const connection = await resolveWorkspaceConnection(workspaceId, recoveryApi)();
      const status = await getInstanceProgress(connection, workspaceId);
      if (status?.stuckTerminatingSeconds !== undefined) return "blocked" as const;
      return status !== null && status.ready && !status.deleting;
    },
    async lastFailure(workspaceId) {
      const config = await configuration();
      // A workspace routed by its creation choice carries it in its metadata.
      const workspace = config.workspaces.some(({ id }) => id === workspaceId) || !recoveryApi ? null
        : await recoveryApi.workspaces.ref(workspaceId).refresh();
      const route = workspaceRoute(withWorkspaceExecution(config, workspace ? [workspace] : []), workspaceId);
      if (!route || !isConfigured(route.connection)) return undefined;
      return getInstanceFailure(route.connection, workspaceId);
    },
  });
  const restarted = (workspaceId: string, failure: Parameters<typeof crashRecovery.restarted>[1]) =>
    crashRecovery.restarted(workspaceId, failure);
  const crashKept = (workspaceId: string, failure: Parameters<typeof crashRecovery.crashKept>[1]) =>
    crashRecovery.crashKept(workspaceId, failure);

  // A launch the controller served ends a kept crash shown on the badge.
  const ensured = (workspaceId: string) => crashRecovery.launched(workspaceId);

  const provisioning = new Map<string, Set<Promise<void>>>();
  const archived = new Set<string>();

  function assertNotArchived(workspaceId: string) {
    if (archived.has(workspaceId)) throw new Error("The workspace has been archived.");
  }

  function trackProvisioning(workspaceId: string) {
    assertNotArchived(workspaceId);
    const pending = provisioning.get(workspaceId) ?? new Set<Promise<void>>();
    provisioning.set(workspaceId, pending);
    let resolve!: () => void;
    const promise = new Promise<void>((done) => { resolve = done; });
    pending.add(promise);
    return () => {
      pending.delete(promise);
      if (!pending.size) provisioning.delete(workspaceId);
      resolve();
    };
  }

  async function launch(input: LaunchInput, paseo: PaseoApi,
    { gate = true, withSetup = true, timeoutMs = 25_000, replaceStale = false, signal }: {
      gate?: boolean; withSetup?: boolean; timeoutMs?: number; replaceStale?: boolean; signal?: AbortSignal;
    } = {}) {
    recoveryApi = paseo;
    // A workspace adopted from a reserved checkout may still be moving to its base commit.
    // Nothing starts in it, pool-backed or local, until that is done. Teardown and history only
    // read or remove the workspace, so they are not held back (a failed workspace can be archived).
    // The gate and the workspace start share Paseo's 30-second hook budget.
    const started = Date.now();
    const since = performance.now();
    const identity: Identity = { workspaceId: input.workspaceId ?? undefined, launchId: randomUUID() };
    if (gate && !input.reuseOnly && !input.allowUnassigned) {
      const checkoutSince = performance.now();
      try {
        await reservations.awaitReady(input.cwd, 10_000);
      } catch (error) {
        if (input.workspaceId) {
          identity.reservationId = await reservations.reservationFor(input.cwd).catch(() => undefined);
          lifecycle("checkout", error instanceof CheckoutWaitTimeout ? "timeout" : "failed", identity, { since: checkoutSince });
        }
        throw new Error("The checkout is unavailable. Check workspace progress before retrying the launch.");
      }
    }
    if (!input.workspaceId) return undefined;
    const workspaceId = input.workspaceId;
    identity.reservationId = await reservations.reservationFor(input.cwd).catch(() => undefined);
    routingOperations++;
    try {
      if (save && save.expires > Date.now() && (await settings.read()).revision === save.revision) {
        throw new Error("KubePools routing is being saved. Retry the launch.");
      }
      const config = await configuration();
      const saved = config.workspaces.some(({ id }) => id === workspaceId) || config.localWorkspaces.includes(workspaceId);
      const savedRoute = workspaceRoute(config, workspaceId);
      const workspace = saved && (input.reuseOnly || !savedRoute) ? undefined
        : await paseo.workspaces.ref(workspaceId).refresh();
      if (!saved && !workspace) throw new Error("KubePools could not read the workspace execution route.");
      const effective = withWorkspaceExecution(config, workspace ? [workspace] : []);
      const routed = Boolean(workspaceRoute(effective, workspaceId));
      if (routed && !input.reuseOnly && (!workspace || workspace.archivingAt || archived.has(workspaceId))) {
        if (!input.allowUnassigned) throw new Error("The workspace is unavailable or is being archived.");
        input = { ...input, reuseOnly: true };
      }
      const tracked = routed && !input.reuseOnly && !input.allowUnassigned;
      if (tracked) lifecycle("launch", "start", identity);
      try {
        const startTimeoutMs = () => Math.max(1_000, timeoutMs - (Date.now() - started));
        // Claude waits for a harness that is slow to start; other providers give up after about 30 s, so
        // their launcher stops earlier with a message saying why.
        const setup = withSetup ? async (budgetMs: number) => {
          const result = await setupGate.check(workspaceId, {
            budgetMs, ...(input.provider !== undefined && input.provider !== "claude" && { waitSeconds: shortWaitSeconds }),
          });
          if (tracked && result) lifecycle("launch", "deferred", identity, { since });
          return result;
        } : undefined;
        const options = { startTimeoutMs: startTimeoutMs(), ...(setup && { setup }), replaceStale,
          identity, provisioning: () => trackProvisioning(workspaceId),
          beforeProvision: () => {
            signal?.throwIfAborted();
            assertNotArchived(workspaceId);
          } };
        const wrap = await wrapFor({ configuration: async () => effective, ...options, restarted, crashKept, ensured, warmLaunch: planner.launch }, input);
        if (tracked && wrap) lifecycle("launch", "wrapped", identity, { since });
        return wrap;
      } catch (error) {
        if (tracked) lifecycle("launch", error instanceof InstanceProvisioningPending || error instanceof InstanceRepositoryPending
          ? "timeout" : "failed", identity, { since });
        throw error;
      }
    } finally {
      routingOperations--;
    }
  }

  server.handle(prepareSettingsSave, async ({ revision, values }, { paseo }) => {
    attachProjects(paseo);
    const current = await settings.read();
    if (current.revision !== revision) throw new Error("Settings changed. Try again.");
    if (routingOperations || (save?.revision === revision && save.expires > Date.now())) {
      throw new Error("KubePools has another operation in progress. Try again.");
    }
    const pending = { revision, expires: Infinity };
    save = pending;
    try {
      if (current.status === "ready") {
        const { entries } = await paseo.workspaces.list({ includeBackground: true });
        await checkRoutingChange(
          withWorkspaceExecution(current.values, entries),
          withWorkspaceExecution(values, entries),
          undefined, id => parking.protectedWorkspace(id) || provisioning.has(id) || forwards.list(id).length > 0,
        );
      }
      const previous = current.status === "ready" ? current.values.defaultExecution : null;
      if (values.defaultExecution !== null && JSON.stringify(previous) !== JSON.stringify(values.defaultExecution)) {
        await workspaceCreationExecution(values, undefined, pools);
      }
      pending.expires = Date.now() + 10_000;
      return {};
    } catch (error) {
      if (save === pending) save = undefined;
      throw error;
    }
  });

  const poolRequests = new Map<string, ReturnType<typeof pools>>();
  server.handle(executionOptions, async ({ connectionId }, { paseo }) => {
    attachProjects(paseo);
    const snapshot = await settings.read();
    if (snapshot.status !== "ready") throw new Error("KubePools settings are unavailable.");
    const config = snapshot.values;
    const localAllowed = !config.requirePool;
    const gateway = config.connections.find((connection) =>
      isConfigured(connection) && (connectionId === undefined || connection.id === connectionId));
    if (!gateway) return { localAllowed, pools: [], error: "Configure the Gateway on this host." };
    try {
      const key = JSON.stringify([snapshot.revision, gateway.id]);
      let request = poolRequests.get(key);
      if (!request) {
        request = pools(gateway, 5_000).finally(() => poolRequests.delete(key));
        poolRequests.set(key, request);
      }
      const allowed = await request;
      return {
        localAllowed, connectionId: gateway.id, pools: executionPools(allowed),
        ...(!allowed.length && { error: "This host’s Gateway credential has no authorized pools." }),
      };
    } catch {
      return { localAllowed, pools: [], error: "This host’s Gateway pools are unavailable." };
    }
  });
  // Host-local discovery for other trusted workspace creators. Only labels and
  // workspace metadata are exported. The create hook still authorizes each choice.
  const executionCatalogDirectory = join(paseoHome, "plugin-data", "workspace-executions");
  const executionCatalogPath = join(executionCatalogDirectory, "kubernetes-sandbox.json");
  const catalogPublisher = randomUUID();
  let catalogStopped = false;
  let catalogTimer: ReturnType<typeof setTimeout>;
  async function refreshExecutionCatalog() {
    try {
      const config = await configuration();
      const gateways = config.connections.filter(isConfigured);
      const choices = config.requirePool ? [] : [
        { id: "local", label: "Local", isolation: "local", metadata: { [executionKey]: "local" } },
      ];
      const routes = await Promise.all(gateways.map(async (gateway) => {
        const allowed = await pools(gateway, 5_000);
        return executionPools(allowed).map(({ id, label, privileged }) => ({
          id: JSON.stringify([gateway.id, id, privileged]),
          label: gateways.length > 1 ? `${label} (${gateway.name})` : label,
          isolation: "worktree",
          metadata: { [executionKey]: { connectionId: gateway.id, pool: id, privileged } },
        }));
      }));
      if (catalogStopped) return;
      await mkdir(executionCatalogDirectory, { recursive: true, mode: 0o700 });
      const temporary = `${executionCatalogPath}.${randomUUID()}.tmp`;
      try {
        await writeFile(temporary, JSON.stringify({
          version: 1, publisher: catalogPublisher, pid: process.pid, expiresAt: Date.now() + 60_000, choices: [...choices, ...routes.flat()],
        }), { mode: 0o600 });
        if (!catalogStopped) await rename(temporary, executionCatalogPath);
      } finally {
        await rm(temporary, { force: true });
      }
    } catch {
      // Preserve the last successful snapshot until it expires.
    } finally {
      if (!catalogStopped) catalogTimer = setTimeout(() => void refreshExecutionCatalog(), 20_000).unref();
    }
  }
  void refreshExecutionCatalog();

  async function mountRequest(connectionId: string, pool: string, update?: { id: string; enabled: boolean; revision: string }) {
    const { connections } = await configuration();
    const connection = connections.find((candidate) => candidate.id === connectionId && isConfigured(candidate));
    if (!connection) throw new Error("The selected Gateway connection is unavailable.");
    return withDaemonPaths(poolMounts.parse(await call(connection, update ? "PUT" : "GET",
      `/v1/profiles/${encodeURIComponent(pool)}/mounts`, update)), homedir());
  }
  server.handle(readPoolMounts, ({ connectionId, pool }, { paseo }) => {
    attachProjects(paseo);
    return mountRequest(connectionId, pool);
  });
  server.handle(readWarmPool, async ({ connectionId, pool }, { paseo }) => {
    attachProjects(paseo);
    const { connections } = await configuration();
    const connection = connections.find((candidate) => candidate.id === connectionId && isConfigured(candidate));
    if (!connection) throw new Error("The selected Gateway connection is unavailable.");
    const observed = await planner.observation(connection, pool);
    if (!observed) throw new Error("Warm pool data is unavailable for this pool.");
    return observed;
  });
  server.handle(setPoolMount, ({ connectionId, pool, id, enabled, revision }, { paseo }) => {
    attachProjects(paseo);
    return mountRequest(connectionId, pool, { id, enabled, revision });
  });
  server.handle(controllerCheck, async (connection, { paseo }) => {
    attachProjects(paseo);
    return checkController(connection, { health, pools });
  });
  server.handle(podsList, async (_, { paseo }) => {
    attachProjects(paseo);
    const config = await configuration();
    const entries = await paseo.workspaces.list().then(({ entries }) => entries, () => []);
    return listPods(config, entries, setupSummary, planner.preparations());
  });
  // Ordinary workspace GET may retire a writer. Management and progress
  // polling use the same passive, assignment-checked reader as the sidebar.
  server.handle(workspaceLaunchStatus, async ({ workspaceId }, context) => {
    attachProjects(context.paseo);
    recoveryApi = context.paseo;
    const workspace = await context.paseo.workspaces.ref(workspaceId).refresh();
    const snapshot = await settings.read();
    if (!workspace || snapshot.status !== "ready") return { sandbox: "unknown" as const };
    const route = workspaceRoute(withWorkspaceExecution(snapshot.values, [workspace]), workspaceId);
    if (!route) return { sandbox: "absent" as const };
    const { pool, privileged, connectionId } = route.workspace;
    if (!pool) return { sandbox: "unknown" as const };
    const [row] = await observeWorkspaces({ connectionId, revision: snapshot.revision,
      rows: [{ workspaceId, pool, privileged }] }, context);
    return workspaceProgress.parse(row ?? { sandbox: "unknown" });
  });
  server.handle(workspacesList, async ({ availability }, context) => {
    attachProjects(context.paseo);
    const snapshot = await settings.read();
    if (snapshot.status !== "ready") throw new Error("Workspace settings are unavailable.");
    const list = await context.paseo.workspaces.list({ includeBackground: true });
    const effective = withWorkspaceExecution(snapshot.values, list.entries);
    const groups = new Map<string, BadgeAssignment[]>();
    const rows = list.entries.map(w => {
      const assignment = workspaceRoute(effective, w.id)?.workspace;
      if (assignment?.pool && !w.archivingAt) {
        const { connectionId, pool, privileged } = assignment;
        const group = groups.get(connectionId) ?? [];
        group.push({ workspaceId: w.id, pool, privileged });
        groups.set(connectionId, group);
      }
      const choice = executionChoice.safeParse(w.metadata?.[executionKey]);
      return {
        id: w.id, name: w.name, title: w.title ?? undefined, directory: w.workspaceDirectory ?? w.projectRootPath,
        assignedPool: assignment?.pool, assignedPrivilege: assignment?.privileged,
        assignedConnection: assignment?.connectionId, createdWithPool: choice.success && choice.data !== "local",
      };
    });
    const progress = new Map<string, WorkspaceProgress>();
    await Promise.all([...groups].map(async ([connectionId, rows]) => {
      const observed = await observeWorkspaces({ connectionId, revision: snapshot.revision, rows, availability }, context);
      for (const row of observed) progress.set(row.workspaceId, workspaceProgress.parse(row));
    }));
    return { workspaces: rows.map(row => ({
      ...row, sandbox: row.assignedConnection ? "unknown" as const : "absent" as const,
      ...progress.get(row.id), parking: parking.recovery(row.id),
    })) };
  });
  const setupSummary = async (workspaceId: string): Promise<WorkspaceSetup | undefined> => {
    const recorded = await setupGate.status(workspaceId);
    return recorded && { state: recorded.state, startedAt: recorded.startedAt, ...(recorded.provisioning && { provisioning: true }),
      ...(recorded.state === "failed" && { message: recorded.provisioning
        ? "Worktree setup finished. Retry workspace provisioning."
        : "Worktree setup could not finish. Check the setup configuration before retrying." }) };
  };
  server.handle(workspaceSetupStatus, async ({ workspaceId }, { paseo }) => {
    attachProjects(paseo);
    return { setup: await setupSummary(workspaceId) };
  });
  server.handle(workspaceSetupRetry, async ({ workspaceId }, { paseo }) => {
    attachProjects(paseo);
    const recorded = await setupGate.status(workspaceId);
    if (recorded?.state !== "failed") throw new Error("Only a failed workspace setup can be retried.");
    const workspace = await paseo.workspaces.ref(workspaceId).refresh();
    const cwd = workspace?.workspaceDirectory;
    if (!workspace || !cwd) throw new Error("Workspace is unavailable.");
    try {
      await reservations.awaitReady(cwd, 10_000);
    } catch {
      throw new Error("The checkout could not reach its base. Repair or recreate the workspace before retrying setup.");
    }
    const job = await setupJob(withWorkspaceExecution(await configuration(), [workspace]), workspaceId, cwd);
    // No setup applies any more (or it failed only because that couldn't be told): clear the failure.
    if (!job) {
      await setupGate.forget(workspaceId);
      return { setup: { state: "done" as const, startedAt: recorded.startedAt, message: "No worktree setup applies to this workspace." } };
    }
    // Holds launches while it runs again, like the first run. Answer once it started (or was refused).
    lifecycle("setup", "retry", { workspaceId });
    const run = setupGate.retry(workspaceId, job, startAfterSetup(paseo, workspaceId, cwd));
    await Promise.race([run.catch(() => undefined), new Promise((resolve) => setTimeout(resolve, 2_000))]);
    const setup = await setupSummary(workspaceId);
    if (!setup) throw new Error("Workspace setup could not be retried.");
    return { setup };
  });

  server.handle(instanceRestarts, async (_, { paseo }) => {
    attachProjects(paseo);
    return { restarts: crashRecovery.recentRestarts() };
  });

  const forwards = createPortForwards();
  const parking = registerParking(server, {
    settings, attachProjects,
    reserve() {
      routingOperations++;
      return () => { routingOperations--; };
    },
    unavailable: id => archived.has(id) || !!(save && save.expires > Date.now()),
    busy: id => provisioning.has(id) || forwards.list(id).length > 0,
  });
  const observeWorkspaces = createBadgeReader({
    settings,
    observationVersion: parking.observationVersion,
    provisioning: id => provisioning.has(id),
    checkout: cwd => reservations.checkoutStatus(cwd),
    setup: setupSummary,
  });
  server.handle(workspaceBadges, async (input, context) => {
    attachProjects(context.paseo);
    const rows = await observeWorkspaces(input, context);
    return rows.map(row => crashRecovery.isReconnecting(row.workspaceId) ? { ...row, reconnecting: true } : row);
  });
  function resolveWorkspaceConnection(workspaceId: string, paseo: PaseoApi) {
    return async () => {
      const config = await configuration();
      const workspace = await paseo.workspaces.ref(workspaceId).refresh();
      if (!workspace || workspace.archivingAt || archived.has(workspaceId)) {
        throw new Error("Workspace is unavailable.");
      }
      const route = workspaceRoute(withWorkspaceExecution(config, [workspace]), workspaceId);
      if (!route || !isConfigured(route.connection)) {
        throw new Error("This workspace has no configured Gateway connection.");
      }
      return { ...route.connection, cwd: workspace.workspaceDirectory, pool: route.workspace.pool, privileged: route.workspace.privileged };
    };
  }

  const forwardPort = defineAgentTool({
    name: "forward_port",
    description: "Forward a TCP port in your workspace to a loopback address on the Paseo daemon host. Use the returned address to open the workspace app in a Paseo browser that can reach the daemon host's loopback.",
    input: z.strictObject({ podPort: tcpPort.describe("TCP port in the workspace") }),
    async execute({ podPort }, { agent, paseo, signal }) {
      if (!agent.workspaceId) throw new Error("This agent has no workspace.");
      signal.throwIfAborted();
      const mapping = await forwards.add(agent.workspaceId, podPort, resolveWorkspaceConnection(agent.workspaceId, paseo));
      return {
        text: `Workspace port ${podPort} is forwarded to ${mapping.host}:${mapping.hostPort} on the Paseo daemon host.`,
        structuredContent: mapping,
      };
    },
  });

  const removePortForward = defineAgentTool({
    name: "remove_port_forward",
    description: "Remove a TCP port forward from your workspace by workspace port. This closes active connections on that forward. Call forward_port to recreate it.",
    input: z.strictObject({ podPort: tcpPort.describe("TCP port in the workspace") }),
    async execute({ podPort }, { agent, paseo, signal }) {
      if (!agent.workspaceId) throw new Error("This agent has no workspace.");
      signal.throwIfAborted();
      const removed = await forwards.remove(agent.workspaceId, podPort, resolveWorkspaceConnection(agent.workspaceId, paseo));
      return {
        text: removed ? `Removed the forward for workspace port ${podPort}.` : `Workspace port ${podPort} was already unforwarded.`,
        structuredContent: { podPort, removed },
      };
    },
  });

  server.handle(portForwards, async ({ workspaceId, ports }, { paseo }) => {
    attachProjects(paseo);
    const resolveRoute = resolveWorkspaceConnection(workspaceId, paseo);
    if (ports === undefined) {
      await resolveRoute();
      return { forwards: forwards.list(workspaceId) };
    }
    return { forwards: await forwards.configure(workspaceId, ports, resolveRoute) };
  });

  async function stopWithLog(connection: Parameters<typeof stopInstance>[0], workspaceId: string, archive = false) {
    const since = performance.now();
    const reason = archive ? "archive" as const : undefined;
    lifecycle("stop", "start", { workspaceId }, { reason });
    try {
      await stopInstance(connection, workspaceId);
      await forwards.stop(workspaceId);
      lifecycle("stop", "requested", { workspaceId }, { since, reason });
    } catch (error) {
      lifecycle("stop", "failed", { workspaceId }, { since, reason });
      throw error;
    }
  }

  server.handle(instanceStop, async ({ workspaceId, revision }, { paseo }) => {
    attachProjects(paseo);
    const finishStop = parking.beginStop(workspaceId);
    routingOperations++;
    try {
      const current = await settings.read();
      if (current.status !== "ready" || current.revision !== revision ||
          (save?.revision === revision && save.expires > Date.now())) {
        throw new Error("Workspace routing changed or is being saved. Refresh and confirm the stop again.");
      }
      const workspace = await paseo.workspaces.ref(workspaceId).refresh();
      if (!workspace) throw new Error("Workspace is unavailable.");
      const route = workspaceRoute(withWorkspaceExecution(current.values, [workspace]), workspaceId);
      if (!route || !isConfigured(route.connection)) throw new Error("This workspace has no configured Gateway connection.");
      await stopWithLog(route.connection, workspaceId);
      crashRecovery.forget(workspaceId);
      return {};
    } finally {
      finishStop();
      routingOperations--;
    }
  });

  const removers = [
    server.registerWorktreeManager({
      async create(request, { signal, paseo }) {
        if (disposed) return;
        attachProjects(paseo);
        const slot = fileClaims.take(request);
        const preferred = request.kind === "branch-off" ? planner.preference(request.sourceCheckout, request.baseRef) : undefined;
        const result = await reservations.claim(request, slot?.pool ?? preferred, signal, slot?.files);
        if (slot) planner.replenish();
        return result;
      },
    }),
    server.addHook("workspace.create.before", async ({ request }, { paseo, signal }) => {
      attachProjects(paseo);
      const intent = fileClaims.begin(request, signal);
      const config = await configuration();
      const prepared = await prepareWorkspaceCreation(config, request, pools);
      const { source } = request;
      if (source.kind === "worktree" && source.action !== "checkout" && (source.baseBranch || config.warmTargets?.length)) {
        const project = await gitProject(paseo, source.projectId, config.warmTargets?.length ? source.cwd : undefined)
          .catch(() => undefined);
        if (project) {
          const input = prepared ?? request;
          const execution = executionChoice.safeParse(input.metadata?.[executionKey]);
          if (source.baseBranch) {
            await planner.created(project.projectId, project.projectRootPath, source.baseBranch,
              execution.success ? execution.data : undefined).catch(() => undefined);
          }
          if (config.warmTargets?.length) return fileClaims.remember(config, input, project.projectRootPath, project.projectId, intent) ?? prepared;
        }
      }
      return prepared;
    }),
    server.addHook("agent.open.before", async ({ request }, { paseo }) => {
      attachProjects(paseo);
      const notes: string[] = [];
      let wrap;
      try {
        wrap = await launch({
          workspaceId: request.workspaceId,
          cwd: request.cwd,
          env: request.env,
          wrap: request.wrap,
          allowUnassigned: request.purpose === "history",
          provider: request.provider,
          notes,
          deferHandoff: request.purpose !== "history" && (request.reason !== "refresh" || handoff.reopening(request.agentId)),
          openDuringHandoff: handoff.reopening(request.agentId),
        }, paseo);
      } catch (error) {
        if (error instanceof InstanceWriterBlocked || error instanceof InstanceProvisioningPending || error instanceof InstanceRepositoryPending) throw error;
        if (error instanceof GatewayUnavailable && error.previousController) {
          // Playbooks recognizes this hook error as safe to retry before an agent is created.
          throw new Error("Your workspace is reconnecting. Try again shortly.", { cause: error });
        }
        throw new Error("KubePools could not open the agent. Check the workspace status and Execution settings before retrying.");
      }
      if (!wrap) return undefined;
      const workspaceId = request.workspaceId;
      const interactive = workspaceId && request.purpose === "interactive";
      if (interactive) {
        handoff.track(request.agentId, workspaceId);
        notes.unshift(
          "Your commands run inside this workspace's Kubernetes workspace. In your shell, localhost refers to the workspace pod. " +
          "Before opening a service running in the workspace with browser_new_tab or browser_navigate, call forward_port " +
          "with the service's workspace port without asking the user to configure a forward. Then open the URL using the returned host and hostPort, keeping " +
          "the original scheme, path, and query. The forwarded address is loopback on the Paseo daemon host, " +
          "so use a Paseo browser that can reach that loopback.",
        );
      }
      return {
        ...request,
        wrap,
        ...(interactive && { tools: [...request.tools, forwardPort, removePortForward, ...parking.tools] }),
        ...(notes.length && { appendSystemPrompt: [...(request.appendSystemPrompt ?? []), ...notes] }),
      };
    }),
    server.addHook("terminal.create.before", async ({ request }, { paseo }) => {
      attachProjects(paseo);
      const wrap = await launch({ workspaceId: request.workspaceId, cwd: request.cwd, env: request.env, wrap: request.wrap }, paseo);
      return wrap ? { ...request, wrap } : undefined;
    }),
    server.addHook("command.run.before", async ({ request }, { paseo }) => {
      attachProjects(paseo);
      const wrap = await launch({
        workspaceId: request.workspaceId,
        cwd: request.cwd,
        env: request.env,
        wrap: request.wrap,
        reuseOnly: request.purpose === "teardown",
      }, paseo);
      return wrap ? { ...request, wrap } : undefined;
    }),
    // Claim the warm pod as soon as the workspace exists, while its checkout finishes moving to
    // the base; launches still wait for the checkout.
    server.addHook("workspace.create.after", async ({ workspace }, { paseo }) => {
      attachProjects(paseo);
      // Start the configured setup without holding the hook: once the checkout reached its base, before
      // anything ran in it. Launches wait for it. Registered synchronously (see createSetupGate).
      const config = configuration().then((values) => withWorkspaceExecution(values, [workspace]));
      void reservations.reservationFor(workspace.cwd).then((reservationId) => {
        if (reservationId) lifecycle("checkout", "assigned", { workspaceId: workspace.id, reservationId });
      }).catch(() => undefined);
      void setupGate.schedule(workspace.id, async () => setupJob(await config, workspace.id, workspace.cwd),
        () => reservations.whenMoved(workspace.cwd), startAfterSetup(paseo, workspace.id, workspace.cwd)).catch(() => undefined);
      // Configured setup can still change the checkout. Claim after it finishes so the controller
      // can compare the final mounts with the warm pod.
      const route = workspaceRoute(await config, workspace.id);
      const pool = route?.workspace.pool && `${route.workspace.connectionId}/${route.workspace.pool}`;
      if (pool && (await config).worktreeSetup.some(({ pools }) => !pools || pools.includes(pool))) return;
      if (!await reservations.pendingFor(workspace.cwd)) return;
      await launch({ workspaceId: workspace.id, cwd: workspace.cwd, env: {} }, paseo, { gate: false }).catch(() => undefined);
    }),
    // A workspace pod that dies mid-turn fails the agent's turn: reopen the agent on a replacement pod
    // and ask it once to continue (server/crash-recovery.ts).
    server.addHook("agent.turn.before", async ({ agent }, { paseo }) => {
      attachProjects(paseo);
      recoveryApi = paseo;
      if (agent.workspaceId) handoff.track(agent.id, agent.workspaceId);
      handoff.turnStarted(agent.id);
      crashRecovery.turnStarted(agent.id);
    }),
    server.addHook("agent.turn.after", async ({ agent, outcome, turnId }, { paseo }) => {
      attachProjects(paseo);
      if (outcome.kind !== "failed") return;
      recoveryApi = paseo;
      if (handoff.turnFailed(agent.id, turnId, outcome.error.message)) return;
      void crashRecovery.turnFailed(agent, paseo.agents.ref(agent.id), turnId, outcome.error.message);
    }),
    server.addHook("workspace.archive.after", async ({ workspace }, { paseo }) => {
      attachProjects(paseo);
      archived.add(workspace.id);
      handoff.forget(workspace.id);
      await forwards.stop(workspace.id);
      const pending = [...(provisioning.get(workspace.id) ?? [])];
      void reservations.forget(workspace.cwd).catch(() => undefined);
      void setupGate.forget(workspace.id).catch(() => undefined);
      crashRecovery.forget(workspace.id);
      // Let the archive hook return while workspace cleanup runs in the background.
      void configuration().then(async (config) => {
        const route = workspaceRoute(withWorkspaceExecution(config, [workspace]), workspace.id);
        if (!route || !isConfigured(route.connection)) return;
        // Wait for the last PUT response before DELETE so an in-flight create cannot follow cleanup.
        await Promise.all(pending);
        await stopWithLog(route.connection, workspace.id, true);
      }).catch(() => {
        console.error("KubePools could not clean up the workspace of an archived workspace.");
      });
    }),
  ];
  // A harness Paseo respawns with its saved wrap (no launch hook) finds its workspace gone: the launcher
  // asks over this socket, and the same launch runs as in the hook, with all its checks.
  const ensureSocket = serveEnsureSocket(join(paseoHome, ".kubernetes-sandbox"), async ({ workspaceId, cwd, expectedRoute }, signal) => {
    if (!recoveryApi) throw new Error("KubePools has not launched anything since the daemon started; reopen the agent.");
    lifecycle("launch", "retry", { workspaceId }, { reason: "restart" });
    try {
      const wrap = await launch({ workspaceId, cwd, env: {}, expectedRoute }, recoveryApi, { timeoutMs: 90_000, ...(expectedRoute && { signal }) });
      if (wrap?.includes("--wait-for-capacity")) {
        throw new EnsureRetry("Stack Docker state storage is still at capacity.");
      }
      if (expectedRoute && wrap?.includes("--setup-state")) {
        throw new EnsureRetry("The queued workspace setup is still running.");
      }
    } catch (error) {
      if (expectedRoute && (error instanceof InstanceCapacityUnavailable || error instanceof InstanceProvisioningPending)) {
        throw new EnsureRetry(error.message);
      }
      throw error;
    }
  }).then((socket) => {
    if (socket) setEnsureSocket(socket.path, socket.owner, socket.capacityPath);
    return socket;
  }, (error: unknown) => {
    console.error(`KubePools could not open its launch socket: ${error instanceof Error ? error.message : String(error)}`);
    return undefined;
  });

  return async () => {
    disposed = true;
    projects = undefined;
    handoffStopped = true;
    clearTimeout(handoffTimer);
    handoff.stop();
    void forwards.dispose();
    catalogStopped = true;
    clearTimeout(catalogTimer);
    void readFile(executionCatalogPath, "utf8").then(async (contents) => {
      if (JSON.parse(contents).publisher === catalogPublisher) await rm(executionCatalogPath, { force: true });
    }).catch(() => undefined);
    const stopping = planner.stop();
    for (const remove of removers) remove();
    void ensureSocket.then((socket) => {
      if (!socket) return;
      clearEnsureSocket(socket.owner);
      return socket.close();
    });
    await stopping;
  };
}

import { lifecycle, warmMissReason, type Identity } from "./lifecycle-log.js";
import type { ExpectedRoute } from "./ensure-socket.js";
import { discoverSshFiles } from "./ssh-files.js";
import { isConfigured, poolRequiredMessage, workspaceRoute, type Configuration } from "../shared/settings.js";
import { ensureInstance, GatewayUnavailable, InstanceCapacityUnavailable, getInstance, keptFailure, InstanceWriterBlocked, InstanceProvisioningPending, pools, stopInstance, type InstanceFailure, type InstanceStart } from "./controller.js";
import { credentialRevision } from "./provider-files.js";
import { syncCredentialMirror } from "./credential-mirror.js";
import { resolveRepo, type RepoInfo } from "./repo.js";
import type { WarmOutcome } from "./warm-sizing.js";
import { buildWrap, forwardableEnv, hasCapacitySocket, hasEnsureSocket, type Wrap } from "./launch.js";

export type HookDeps = {
  configuration(): Promise<Configuration>;
  repo?(cwd: string): Promise<RepoInfo>;
  ensure?: (...args: Parameters<typeof ensureInstance>) => Promise<Awaited<ReturnType<typeof ensureInstance>> | void>;
  credentialRevision?: typeof credentialRevision;
  syncCredentials?: () => Promise<unknown>;
  status?: typeof getInstance;
  pools?: typeof pools;
  sshFiles?: typeof discoverSshFiles;
  // Paseo gives hooks 30 seconds; stop waiting for a starting workspace before that.
  startTimeoutMs?: number;
  // Lifecycle correlation and optional test sink.
  identity?: Identity;
  log?: (message: string) => void;
  // Waits up to `budgetMs` for the workspace's daemon-side setup: nothing left to wait for, or the
  // launcher options to wait for the rest. Throws when setup failed.
  setup?(budgetMs: number): Promise<{ stateFile: string; timeoutSeconds: number } | undefined>;
  stop?: typeof stopInstance;
  // Right after setup, before anything ran in the worktree: replace a pod (such as a claimed warm pod)
  // that doesn't mount the submodules setup created.
  replaceStale?: boolean;
  // A launch replaced a dead workspace pod.
  restarted?: (workspaceId: string, failure: InstanceFailure) => void;
  // A launch was refused because the replacement pod crashed too and was kept.
  crashKept?: (workspaceId: string, failure: InstanceFailure) => void;
  // The controller started (or confirmed) the workspace for this launch.
  warmLaunch?: (connectionId: string, pool: string, workspaceId: string, gitDir: string, outcome: WarmOutcome) => void;
  ensured?: (workspaceId: string) => void;
  provisioning?: () => () => void;
  beforeProvision?: () => void;
};

export type LaunchInput = {
  expectedRoute?: ExpectedRoute;
  workspaceId: string | null;
  cwd: string;
  env: Record<string, string>;
  wrap?: readonly string[];
  allowUnassigned?: boolean;
  // Never create a workspace for this launch (worktree teardown after the workspace was archived).
  reuseOnly?: boolean;
  // The agent provider, for agent launches.
  provider?: string;
  // Collects short facts about the workspace for the agent's system prompt.
  notes?: string[];
  deferHandoff?: boolean;
  openDuringHandoff?: boolean;
};

export class InstanceRepositoryPending extends Error {
  constructor() {
    super("KubePools is still checking the workspace repository. Retry the original launch shortly.");
  }
}

async function repoBeforeDeadline(check: Promise<RepoInfo>, deadline: number): Promise<RepoInfo> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  try {
    return await Promise.race([
      check,
      new Promise<never>((_, reject) => {
        timer = setTimeout(() => reject(new InstanceRepositoryPending()), Math.max(0, deadline - Date.now()));
      }),
    ]);
  } finally {
    clearTimeout(timer);
  }
}

// Returns the wrap for an opted-in workspace, starting its Pod if needed. `undefined` means run locally.
export async function wrapFor(deps: HookDeps, input: LaunchInput): Promise<Wrap | undefined> {
  if (!input.workspaceId) return undefined;
  const config = await deps.configuration();
  const route = workspaceRoute(config, input.workspaceId);
  if (!route) {
    if (input.expectedRoute) throw new Error("The queued workspace execution route changed.");
    if (config.requirePool && !input.allowUnassigned && !input.reuseOnly) {
      throw new Error(poolRequiredMessage);
    }
    return undefined;
  }
  if (input.wrap) {
    throw new Error("Another plugin selected a launch wrapper. Remove the conflicting wrapper and retry.");
  }
  const { workspace, connection } = route;
  if (!isConfigured(connection)) throw new Error("Verify and save the Gateway connection in KubePools before launching this assigned workspace.");
  if (!workspace.pool) throw new Error("Choose a pool for this workspace in KubePools.");
  const privileged = workspace.privileged ?? (config.requirePool ? false : undefined);
  if (input.expectedRoute && (input.expectedRoute.connectionId !== workspace.connectionId ||
      input.expectedRoute.url !== connection.controllerUrl ||
      input.expectedRoute.profile !== workspace.pool || input.expectedRoute.privileged !== privileged)) {
    throw new Error("The queued workspace execution route changed.");
  }
  const deadline = Date.now() + (deps.startTimeoutMs ?? 25_000);
  // Setup creates submodule worktrees, whose Git metadata the pod mounts: wait for it first, keeping
  // time to start the pod. Still running, the pod is started when it finishes (see the setup gate), and
  // the launcher waits for both.
  const setup = input.reuseOnly ? undefined : await deps.setup?.(Math.max(0, deadline - Date.now() - 12_000));
  let repo: RepoInfo;
  try {
    if (Date.now() >= deadline) throw new InstanceRepositoryPending();
    repo = await repoBeforeDeadline((deps.repo ?? resolveRepo)(input.cwd), deadline);
  } catch (error) {
    if (error instanceof InstanceRepositoryPending) throw error;
    throw new Error("KubePools could not read the workspace repository.", { cause: error });
  }
  let waitForHandoff = false;
  let waitForCapacity = false;
  let finishProvisioning: (() => void) | undefined;
  try {
    let allowed;
    const verifyPrivilege = workspace.privileged !== undefined || config.requirePool;
    // The pool also says whether, and from where, workspaces mount SSH keys.
    const listed = (deps.pools ?? pools)(connection, Math.min(5_000, Math.max(1, deadline - Date.now())))
      .then((all) => all.find(({ id }) => id === workspace.pool));
    if (!verifyPrivilege) listed.catch(() => undefined);
    if (verifyPrivilege) {
      allowed = await listed;
      if (verifyPrivilege && (!allowed || allowed.privileged !== (workspace.privileged ?? false))) {
        throw new Error("The saved pool is unavailable or its privilege level changed. Select an authorized pool in KubePools → Workspaces.");
      }
    }
    // Workspaces mount the credential mirror; bring it up to date before any pod starts or command runs.
    // A hung home volume must not use up Paseo's hook deadline, so wait at most a few seconds.
    await Promise.race([
      (deps.syncCredentials ?? syncCredentialMirror)().catch(() => undefined),
      new Promise((resolve) => setTimeout(resolve, Math.min(5_000, Math.max(0, (deadline - Date.now()) / 4))).unref?.()),
    ]);
    if (input.reuseOnly) {
      const instance = await (deps.status ?? getInstance)(connection, input.workspaceId);
      if (!instance?.ready || instance.deleting || instance.pool !== workspace.pool) return undefined;
    } else if (!setup) {
      const target = { ...connection, pool: workspace.pool };
      // Without a revision the controller still claims a matching warm pod by its published inventory.
      const revision = await (deps.credentialRevision ?? credentialRevision)(workspace.connectionId, workspace.pool)
        .catch(() => undefined);
      const pool = allowed ?? await listed.catch(() => undefined);
      const ssh = pool?.ssh ? await (deps.sshFiles ?? discoverSshFiles)(pool.ssh) : undefined;
      if (repo.git.layout === "standalone") {
        console.error("KubePools: the workspace has a standalone checkout, so Git in its workspace is read-mostly: " +
          "status, log, diff and branches work, but commits and fetches fail. Use a Paseo worktree to commit from a workspace.");
        input.notes?.push("This workspace runs on a standalone checkout, so its Git metadata is read-mostly: status, log, " +
          "diff and switching branches work, but commits and fetches fail. Ask the user to use a Paseo worktree to commit.");
      }
      const ensure = (onStart: (start: InstanceStart) => void) => (deps.ensure ?? ensureInstance)(
        privileged === undefined ? target : { ...target, privileged },
        input.workspaceId!, { root: repo.root, gitDir: repo.gitDir, git: repo.git, ...(ssh && { ssh }) },
        {
          timeoutMs: deadline - Date.now(),
          deferHandoff: input.openDuringHandoff && hasEnsureSocket(), ...(revision ? { credentialRevision: revision } : {}),
          launchId: deps.identity?.launchId,
          beforeRequest: deps.beforeProvision,
          onStart: (start) => {
            if (start.warmOutcome && repo.gitDir) {
              deps.warmLaunch?.(connection.id, workspace.pool!, input.workspaceId!, repo.gitDir, start.warmOutcome);
            }
            onStart(start);
          },
        },
      );
      const ensureLogged = async () => {
        const identity = { workspaceId: input.workspaceId!, ...deps.identity };
        const since = performance.now();
        lifecycle("provision", "start", identity, { write: deps.log });
        let observed = false;
        const reportStart = (start: InstanceStart) => {
          observed = true;
          if (start.replaced) {
            deps.restarted?.(input.workspaceId!, start.replaced);
            lifecycle("provision", "retry", { ...identity, podUid: start.replaced.podUid }, { since, reason: "restart", write: deps.log });
          }
          if (start.warm || start.cold !== undefined || start.warmOutcome) {
            lifecycle("warm-claim", start.warm ? "hit" : "miss", identity, {
              since, write: deps.log, ...(start.warm ? {} : { reason: warmMissReason(start.cold, start.warmOutcome) }),
            });
          }
        };
        try {
          deps.beforeProvision?.();
          const start = await ensure(reportStart);
          deps.beforeProvision?.();
          if (!observed && start) reportStart(start);
          lifecycle("provision", "ready", { ...identity, podUid: start?.podUid }, { since, write: deps.log });
          return start;
        } catch (error) {
          lifecycle("provision", error instanceof InstanceProvisioningPending ? "timeout" : "failed", identity,
            { since, write: deps.log });
          throw error;
        }
      };
      // A submodule initialized after the workspace started has read-only Git metadata in it.
      const missingFrom = (instance: Awaited<ReturnType<typeof ensure>>) => {
        const mounted = instance ? instance.gitSubmodules : undefined;
        return mounted && repo.git.layout === "linked" ? (repo.git.submodules ?? []).filter(({ module }) => !mounted.includes(module)) : [];
      };
      finishProvisioning = deps.provisioning?.();
      let missing = missingFrom(await ensureLogged());
      deps.ensured?.(input.workspaceId);
      if (missing.length && deps.replaceStale) {
        await (deps.stop ?? stopInstance)(connection, input.workspaceId);
        missing = missingFrom(await ensureLogged());
      }
      if (missing.length) {
        input.notes?.push(`Git in submodule${missing.length > 1 ? "s" : ""} ${missing.slice(0, 5).map(({ module }) => module).join(", ")}` +
          `${missing.length > 5 ? ` and ${missing.length - 5} more` : ""} is read-only in this workspace: it was set up after the workspace started. ` +
          "Ask the user to stop this workspace (KubePools → Workspaces) and relaunch to make it writable.");
      }
    }
  } catch (e) {
    const kept = keptFailure(e);
    if (kept && input.workspaceId) deps.crashKept?.(input.workspaceId, kept);
    if (e instanceof InstanceWriterBlocked || e instanceof InstanceProvisioningPending) throw e;
    if (e instanceof InstanceCapacityUnavailable) {
      if (input.expectedRoute || input.reuseOnly || input.allowUnassigned || !hasCapacitySocket()) throw e;
      waitForCapacity = true;
    } else if (e instanceof GatewayUnavailable && e.previousController) {
      if (!input.deferHandoff || input.reuseOnly || !hasEnsureSocket()) throw e;
      waitForHandoff = true;
    } else throw new Error(`KubePools could not start the workspace: ${e instanceof Error ? e.message : "unknown error"}`);
  } finally {
    finishProvisioning?.();
  }
  return buildWrap(connection, input.workspaceId, {
    ...(setup && { setup }),
    pool: workspace.pool,
    connectionId: workspace.connectionId,
    waitForHandoff,
    waitForCapacity,
    privileged,
    cwd: input.cwd,
    envNames: forwardableEnv(input.env),
  });
}

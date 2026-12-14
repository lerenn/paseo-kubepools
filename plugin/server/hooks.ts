import { lifecycle, warmMissReason, type Identity } from "./lifecycle-log.js";
import type { ExpectedRoute } from "./ensure-socket.js";
import { discoverSshFiles } from "./ssh-files.js";
import { isConfigured, profileRequiredMessage, workspaceRoute, type Configuration } from "../shared/settings.js";
import { ensureSandbox, GatewayUnavailable, SandboxCapacityUnavailable, getSandbox, keptFailure, SandboxProvisioningPending, profiles, stopSandbox, type SandboxFailure, type SandboxStart } from "./controller.js";
import { credentialRevision } from "./provider-files.js";
import { syncCredentialMirror } from "./credential-mirror.js";
import { resolveRepo, type RepoInfo } from "./repo.js";
import type { WarmOutcome } from "./warm-sizing.js";
import { buildWrap, forwardableEnv, hasCapacitySocket, hasEnsureSocket, type Wrap } from "./launch.js";

export type HookDeps = {
  configuration(): Promise<Configuration>;
  repo?(cwd: string): Promise<RepoInfo>;
  ensure?: (...args: Parameters<typeof ensureSandbox>) => Promise<Awaited<ReturnType<typeof ensureSandbox>> | void>;
  credentialRevision?: typeof credentialRevision;
  syncCredentials?: () => Promise<unknown>;
  status?: typeof getSandbox;
  profiles?: typeof profiles;
  sshFiles?: typeof discoverSshFiles;
  // Paseo gives hooks 30 seconds; stop waiting for a starting sandbox before that.
  startTimeoutMs?: number;
  // Lifecycle correlation and optional test sink.
  identity?: Identity;
  log?: (message: string) => void;
  // Waits up to `budgetMs` for the workspace's daemon-side setup: nothing left to wait for, or the
  // launcher options to wait for the rest. Throws when setup failed.
  setup?(budgetMs: number): Promise<{ stateFile: string; timeoutSeconds: number } | undefined>;
  stop?: typeof stopSandbox;
  // Right after setup, before anything ran in the worktree: replace a pod (such as a claimed warm pod)
  // that doesn't mount the submodules setup created.
  replaceStale?: boolean;
  // A launch replaced a dead sandbox pod.
  restarted?: (workspaceId: string, failure: SandboxFailure) => void;
  // A launch was refused because the replacement pod crashed too and was kept.
  crashKept?: (workspaceId: string, failure: SandboxFailure) => void;
  // The controller started (or confirmed) the sandbox for this launch.
  warmLaunch?: (connectionId: string, profile: string, workspaceId: string, gitDir: string, outcome: WarmOutcome) => void;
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
  // Never create a sandbox for this launch (worktree teardown after the workspace was archived).
  reuseOnly?: boolean;
  // The agent provider, for agent launches.
  provider?: string;
  // Collects short facts about the sandbox for the agent's system prompt.
  notes?: string[];
  deferHandoff?: boolean;
  openDuringHandoff?: boolean;
};

export class SandboxRepositoryPending extends Error {
  constructor() {
    super("Kubernetes Sandbox is still checking the workspace repository. Retry the original launch shortly.");
  }
}

async function repoBeforeDeadline(check: Promise<RepoInfo>, deadline: number): Promise<RepoInfo> {
  let timer: ReturnType<typeof setTimeout> | undefined;
  try {
    return await Promise.race([
      check,
      new Promise<never>((_, reject) => {
        timer = setTimeout(() => reject(new SandboxRepositoryPending()), Math.max(0, deadline - Date.now()));
      }),
    ]);
  } finally {
    clearTimeout(timer);
  }
}

// Returns the wrap for an opted-in workspace, creating its sandbox if needed. `undefined` means run locally.
export async function wrapFor(deps: HookDeps, input: LaunchInput): Promise<Wrap | undefined> {
  if (!input.workspaceId) return undefined;
  const config = await deps.configuration();
  const route = workspaceRoute(config, input.workspaceId);
  if (!route) {
    if (input.expectedRoute) throw new Error("The queued workspace execution route changed.");
    if (config.requireSandboxProfile && !input.allowUnassigned && !input.reuseOnly) {
      throw new Error(profileRequiredMessage);
    }
    return undefined;
  }
  if (input.wrap) {
    throw new Error("Another plugin selected a launch wrapper. Remove the conflicting wrapper and retry.");
  }
  const { workspace, connection } = route;
  if (!isConfigured(connection)) throw new Error("Verify and save the Gateway connection in Kubernetes Sandbox before launching this assigned workspace.");
  if (!workspace.profile) throw new Error("Choose a profile for this workspace in Kubernetes Sandbox.");
  const privileged = workspace.privileged ?? (config.requireSandboxProfile ? false : undefined);
  if (input.expectedRoute && (input.expectedRoute.connectionId !== workspace.connectionId ||
      input.expectedRoute.url !== connection.controllerUrl ||
      input.expectedRoute.profile !== workspace.profile || input.expectedRoute.privileged !== privileged)) {
    throw new Error("The queued workspace execution route changed.");
  }
  const deadline = Date.now() + (deps.startTimeoutMs ?? 25_000);
  // Setup creates submodule worktrees, whose Git metadata the pod mounts: wait for it first, keeping
  // time to start the pod. Still running, the pod is started when it finishes (see the setup gate), and
  // the launcher waits for both.
  const setup = input.reuseOnly ? undefined : await deps.setup?.(Math.max(0, deadline - Date.now() - 12_000));
  let repo: RepoInfo;
  try {
    if (Date.now() >= deadline) throw new SandboxRepositoryPending();
    repo = await repoBeforeDeadline((deps.repo ?? resolveRepo)(input.cwd), deadline);
  } catch (error) {
    if (error instanceof SandboxRepositoryPending) throw error;
    throw new Error("Kubernetes Sandbox could not read the workspace repository.", { cause: error });
  }
  let waitForHandoff = false;
  let waitForCapacity = false;
  let finishProvisioning: (() => void) | undefined;
  try {
    let allowed;
    const verifyPrivilege = workspace.privileged !== undefined || config.requireSandboxProfile;
    // The profile also says whether, and from where, sandboxes mount SSH keys.
    const listed = (deps.profiles ?? profiles)(connection, Math.min(5_000, Math.max(1, deadline - Date.now())))
      .then((all) => all.find(({ id }) => id === workspace.profile));
    if (!verifyPrivilege) listed.catch(() => undefined);
    if (verifyPrivilege) {
      allowed = await listed;
      if (verifyPrivilege && (!allowed || allowed.privileged !== (workspace.privileged ?? false))) {
        throw new Error("The saved profile is unavailable or its privilege level changed. Select an authorized profile in Kubernetes Sandbox → Workspaces.");
      }
    }
    // Sandboxes mount the credential mirror; bring it up to date before any pod starts or command runs.
    // A hung home volume must not use up Paseo's hook deadline, so wait at most a few seconds.
    await Promise.race([
      (deps.syncCredentials ?? syncCredentialMirror)().catch(() => undefined),
      new Promise((resolve) => setTimeout(resolve, Math.min(5_000, Math.max(0, (deadline - Date.now()) / 4))).unref?.()),
    ]);
    if (input.reuseOnly) {
      const sandbox = await (deps.status ?? getSandbox)(connection, input.workspaceId);
      if (!sandbox?.ready || sandbox.deleting || sandbox.profile !== workspace.profile) return undefined;
    } else if (!setup) {
      const target = { ...connection, profile: workspace.profile };
      // Without a revision the controller still claims a matching warm pod by its published inventory.
      const revision = await (deps.credentialRevision ?? credentialRevision)(workspace.connectionId, workspace.profile)
        .catch(() => undefined);
      const profile = allowed ?? await listed.catch(() => undefined);
      const ssh = profile?.ssh ? await (deps.sshFiles ?? discoverSshFiles)(profile.ssh) : undefined;
      if (repo.git.layout === "standalone") {
        console.error("Kubernetes Sandbox: the workspace has a standalone checkout, so Git in its sandbox is read-mostly: " +
          "status, log, diff and branches work, but commits and fetches fail. Use a Paseo worktree to commit from a sandbox.");
        input.notes?.push("This sandbox runs on a standalone checkout, so its Git metadata is read-mostly: status, log, " +
          "diff and switching branches work, but commits and fetches fail. Ask the user to use a Paseo worktree to commit.");
      }
      const ensure = (onStart: (start: SandboxStart) => void) => (deps.ensure ?? ensureSandbox)(
        privileged === undefined ? target : { ...target, privileged },
        input.workspaceId!, { root: repo.root, gitDir: repo.gitDir, git: repo.git, ...(ssh && { ssh }) },
        {
          timeoutMs: deadline - Date.now(),
          deferHandoff: input.openDuringHandoff && hasEnsureSocket(), ...(revision ? { credentialRevision: revision } : {}),
          launchId: deps.identity?.launchId,
          beforeRequest: deps.beforeProvision,
          onStart: (start) => {
            if (start.warmOutcome && repo.gitDir) {
              deps.warmLaunch?.(connection.id, workspace.profile!, input.workspaceId!, repo.gitDir, start.warmOutcome);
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
        const reportStart = (start: SandboxStart) => {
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
          lifecycle("provision", error instanceof SandboxProvisioningPending ? "timeout" : "failed", identity,
            { since, write: deps.log });
          throw error;
        }
      };
      // A submodule initialized after the sandbox started has read-only Git metadata in it.
      const missingFrom = (sandbox: Awaited<ReturnType<typeof ensure>>) => {
        const mounted = sandbox ? sandbox.gitSubmodules : undefined;
        return mounted && repo.git.layout === "linked" ? (repo.git.submodules ?? []).filter(({ module }) => !mounted.includes(module)) : [];
      };
      finishProvisioning = deps.provisioning?.();
      let missing = missingFrom(await ensureLogged());
      deps.ensured?.(input.workspaceId);
      if (missing.length && deps.replaceStale) {
        await (deps.stop ?? stopSandbox)(connection, input.workspaceId);
        missing = missingFrom(await ensureLogged());
      }
      if (missing.length) {
        input.notes?.push(`Git in submodule${missing.length > 1 ? "s" : ""} ${missing.slice(0, 5).map(({ module }) => module).join(", ")}` +
          `${missing.length > 5 ? ` and ${missing.length - 5} more` : ""} is read-only in this sandbox: it was set up after the sandbox started. ` +
          "Ask the user to stop this workspace's sandbox (Kubernetes Sandbox → Workspaces) and relaunch to make it writable.");
      }
    }
  } catch (e) {
    const kept = keptFailure(e);
    if (kept && input.workspaceId) deps.crashKept?.(input.workspaceId, kept);
    if (e instanceof SandboxProvisioningPending) throw e;
    if (e instanceof SandboxCapacityUnavailable) {
      if (input.expectedRoute || input.reuseOnly || input.allowUnassigned || !hasCapacitySocket()) throw e;
      waitForCapacity = true;
    } else if (e instanceof GatewayUnavailable && e.previousController) {
      if (!input.deferHandoff || input.reuseOnly || !hasEnsureSocket()) throw e;
      waitForHandoff = true;
    } else throw new Error(`Kubernetes Sandbox could not start the sandbox: ${e instanceof Error ? e.message : "unknown error"}`);
  } finally {
    finishProvisioning?.();
  }
  return buildWrap(connection, input.workspaceId, {
    ...(setup && { setup }),
    profile: workspace.profile,
    connectionId: workspace.connectionId,
    waitForHandoff,
    waitForCapacity,
    privileged,
    cwd: input.cwd,
    envNames: forwardableEnv(input.env),
  });
}

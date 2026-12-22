import { createHash, randomUUID } from "node:crypto";
import type { PluginHookRequests, PluginWorktreeCreateInput } from "@getpaseo/plugin/server";
import { executionChoice, executionKey } from "../shared/execution.js";
import { isConfigured, type Configuration, type NamedConnection, type WarmTarget } from "../shared/settings.js";
import type { pools } from "./controller.js";
import type { PoolKey, Reservation } from "./prepared-worktree.js";
import { setupFor, type WorktreeSetupEntry } from "./worktree-setup.js";
import { warmSubmodulePolicy } from "./warm-checkout.js";

type Project = { projectId: string; projectRootPath: string; projectKind: string };
type FileSlot = {
  projectId: string; repo: string; ref: string; pool: PoolKey; files: string;
};

export type ResolvedFileSlot = FileSlot & { entry: WorktreeSetupEntry };

export function registeredProject(projects: readonly Project[], id?: string, cwd?: string) {
  const matches = projects.filter(p => id ? p.projectId === id : p.projectRootPath === cwd);
  const project = matches.length === 1 ? matches[0] : undefined;
  if (project?.projectKind === "git" && (!cwd || project.projectRootPath === cwd)) return project;
}

export function filePool(config: Configuration, pool: PoolKey) {
  return config.warmTargets?.find(t => t.connectionId === pool.connectionId && t.pool === pool.profile);
}

// Never persist paths from a creation request as authority. Resolve the registered project and
// current grant on each pass. A missing API (e.g. at startup) leaves the inventory dormant.
export function createFileTargets(options: {
  configuration(): Promise<Configuration>;
  projects(): Promise<readonly Project[] | undefined>;
  discover: typeof pools;
}) {
  async function resolve(config: Configuration, requested = config.warmTargets ?? []) {
    if (!requested.length) return [];
    const projects = await options.projects();
    if (!projects) return;
    const catalogs = new Map<string, ReturnType<typeof pools>>();
    async function slot(t: WarmTarget) {
      const project = registeredProject(projects!, t.projectId);
      const connection = config.connections.find(c => c.id === t.connectionId && isConfigured(c));
      if (!connection || !project) return;
      const repo = project.projectRootPath;
      const entry = await setupFor(config.worktreeSetup, { sourceCheckout: repo, pool: t.connectionId + "/" + t.pool });
      if (!entry) return;
      let catalog = catalogs.get(connection.id);
      if (!catalog) catalogs.set(connection.id, catalog = options.discover(connection, 5_000));
      const allowed = (await catalog).filter(p => p.id === t.pool);
      if (allowed.length !== 1 || allowed[0].warmPoolCount || allowed[0].warmPoolSizing) return;
      const pool = { connectionId: t.connectionId, profile: t.pool };
      const target = { projectId: t.projectId, repo, ref: t.ref, pool };
      return { ...target, files: binding(target, connection, allowed[0].privileged), entry };
    }
    const results = await Promise.all(requested.map(slot));
    return results.filter(s => s !== undefined);
  }

  return {
    resolve,
    async policy(r: Reservation) {
      const config = await options.configuration();
      const t = r.pool && filePool(config, r.pool);
      const slot = t && (await resolve(config, [t]))?.[0];
      if (!slot || slot.projectId !== r.projectId || slot.ref !== r.ref || slot.repo !== r.repo || slot.files !== r.files) {
        throw new Error("The files-only target is no longer authorized.");
      }
      return warmSubmodulePolicy(slot.entry, r);
    },
  };
}

function binding(slot: Omit<FileSlot, "files">, c: NamedConnection, privileged: boolean) {
  return createHash("sha256").update(JSON.stringify([slot.projectId, slot.repo, slot.ref,
    c.id, slot.pool.profile, privileged, c.controllerUrl, c.caFile, c.tokenFile])).digest("hex");
}

// The worktree manager receives a branch and slug, but no Execution or project ID. Only a
// matching, authorized workspace.create.before may supply the one-shot handoff. A draft or
// the last workspace created on this base is never proof of which pool a new request selected.
type Creation = PluginHookRequests["workspace.create.before"];
type Intent = { expires: number; slug: string; signal?: AbortSignal; slot?: FileSlot };
export function createFileClaims() {
  const pending = new Map<string, Intent>();
  // Fence a named request synchronously, before even resolving the directory.
  // We cannot disambiguate by repository if that lookup fails. Overlapping
  // names therefore take the normal checkout path, including Local requests.
  function begin(request: Creation, signal?: AbortSignal) {
    const { source } = request;
    if (source.kind !== "worktree") return null;
    const branch = source.branchName?.trim() || source.worktreeSlug?.trim();
    const now = Date.now();
    for (const [k, item] of pending) if (item.expires <= now) pending.delete(k);
    const intent: Intent = { expires: now + 60_000, slug: source.worktreeSlug?.trim() || branch || "", signal };
    if (branch && pending.has(branch)) {
      pending.set(branch, intent); // A later completion cannot resurrect the earlier request.
      return null;
    }
    if (pending.size >= 256) return null;
    if (branch) pending.set(branch, intent);
    return intent;
  }
  return {
    begin,
    remember(config: Configuration, request: Creation, repo: string, registeredId?: string, intent = begin(request)) {
      const { source } = request;
      if (!intent || intent.signal?.aborted || intent.expires <= Date.now() ||
          source.kind !== "worktree" || source.action === "checkout" || source.checkoutSource || source.githubPrNumber) return;
      if (source.cwd && source.cwd !== repo) return;
      const choice = executionChoice.safeParse(request.metadata?.[executionKey]).data;
      if (!choice || choice === "local") return;
      const t = config.warmTargets?.find(t => t.projectId === (source.projectId ?? registeredId) &&
        t.connectionId === choice.connectionId && t.pool === choice.pool);
      const c = t && config.connections.find(c => c.id === t.connectionId && isConfigured(c));
      if (!t || !c) return;
      const branch = source.branchName?.trim() || source.worktreeSlug?.trim();
      if (branch && pending.get(branch) !== intent) return;
      const target = { projectId: t.projectId, repo, ref: t.ref, pool: { connectionId: t.connectionId, profile: t.pool } };
      intent.slot = { ...target, files: binding(target, c, choice.privileged) };
      if (!branch && pending.size < 256) {
        intent.slug = "workspace-" + randomUUID();
        pending.set(intent.slug, intent);
        return { ...request, source: { ...source, worktreeSlug: intent.slug } };
      }
    },
    take(request: PluginWorktreeCreateInput) {
      const claim = pending.get(request.branch);
      if (!claim?.slot) return;
      pending.delete(request.branch);
      if (!claim.signal?.aborted && claim.expires > Date.now() && request.slug === claim.slug &&
          request.kind === "branch-off" && !request.untrusted && !request.startPoint &&
          claim.slot.ref === request.baseRef && request.repoRoot === claim.slot.repo &&
          request.sourceCheckout === claim.slot.repo) return claim.slot;
    },
  };
}

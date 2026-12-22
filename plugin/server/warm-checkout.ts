import { verifyModules, type VerificationOptions } from "./module-verification.js";
import { createHash } from "node:crypto";
import { lstat, mkdir, mkdtemp, readFile, realpath, rename, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { pathToFileURL } from "node:url";
import { discoverSubmodules, prepareGitProtection, type Submodule } from "./git.js";
import type { Reservation } from "./prepared-worktree.js";
import { daemonGitConfigValues, localGitConfig, runSafeGit } from "./safe-git.js";
import { maxSubmoduleDepth, maxSubmodules, validModuleAdmin, validModuleCheckout, validModulePath } from "./submodule-paths.js";
import { hasVerifiedGitlinks, verifiedGitlinks, verifyCheckout, type VerifyResult } from "./verify-checkout.js";
import type { WorktreeSetupEntry } from "./worktree-setup.js";

export type WarmSubmodulePolicy = { key: string; origin: string; baseBranches?: readonly string[]; destinations: ReadonlyMap<string, string> };
export type PreparedSubmodule = Submodule & {
  checkout: string;
  commit: string;
  origin?: { url: string; name: string; parent?: string };
};
const git = (cwd: string, ...args: string[]) => runSafeGit(cwd, args, { timeoutMs: 30_000, noPrograms: true });

function commonDirectory(r: Reservation, module: string) {
  return join(r.commonDir, "modules", module);
}

// Keep scp-relative paths distinct from the absolute paths used by SSH URLs.
function endpoint(url: string) {
  const scp = /^git@([a-zA-Z0-9.-]+):([a-zA-Z0-9_./-]+)$/.exec(url);
  const network = /^(https:\/\/|ssh:\/\/git@)[a-zA-Z0-9.-]+(?::[0-9]+)?(\/[a-zA-Z0-9_./-]+)$/.exec(url);
  if (!scp && !network) return;
  const parsed = network ? URL.parse(url) : null;
  if (network && !parsed) return;
  const path = (scp ?? network)![2]!;
  if (path.split("/").some((part) => part === "." || part === "..")) return;
  const port = parsed?.port ?? "";
  const transport = parsed?.protocol === "https:" ? "https" : "ssh";
  return { host: (parsed?.hostname ?? scp![1]!).toLowerCase(),
    port, transport, path };
}

function endpointKey(target: NonNullable<ReturnType<typeof endpoint>>) {
  return JSON.stringify([target.transport, target.host, target.port, target.path]);
}

async function approvedDestinations(repo: string, origin: string) {
  const entries = await daemonGitConfigValues(repo, `paseo.${origin}.warmsubmoduleendpoint`);
  if (entries.length > 128) throw new Error("Too many approved warm submodule endpoints.");
  const approved = new Map<string, string>();
  for (const entry of entries) {
    const [source, destination = source, extra] = entry.split(" ");
    const from = source && endpoint(source);
    if (!from || !destination || !endpoint(destination) || extra !== undefined) {
      throw new Error("Invalid daemon warm submodule endpoint.");
    }
    const key = endpointKey(from);
    if (approved.has(key)) throw new Error("Ambiguous daemon warm submodule endpoint.");
    approved.set(key, destination);
  }
  return approved;
}

export class UnapprovedSubmoduleDestination extends Error {}

function resolveDestination(url: string, origin: string, approved: ReadonlyMap<string, string>) {
  const from = endpoint(origin);
  const target = endpoint(url);
  if (!from || !target) throw new Error("Unsafe submodule URL.");
  const destination = approved.get(endpointKey(target));
  if (destination) return destination;
  // A nested project must not implicitly authorize a different project on an alternate host.
  if (from.host !== target.host || from.port !== target.port) {
    throw new UnapprovedSubmoduleDestination("Unapproved submodule destination.");
  }
  return url;
}

function equivalentEndpoints(a: string, b: string) {
  const left = endpoint(a);
  const right = endpoint(b);
  return Boolean(left && right && endpointKey(left) === endpointKey(right));
}

const gitlinkCache = new Map<string, boolean>();

export async function warmSubmodulePolicy(entry: WorktreeSetupEntry | undefined, r: Reservation): Promise<WarmSubmodulePolicy | undefined> {
  const cacheKey = JSON.stringify([r.repo, r.commit]);
  let hasGitlinks = gitlinkCache.get(cacheKey);
  if (hasGitlinks === undefined) {
    hasGitlinks = await hasVerifiedGitlinks(r.repo, r.commit);
    if (gitlinkCache.size >= 256) gitlinkCache.delete(gitlinkCache.keys().next().value!);
    gitlinkCache.set(cacheKey, hasGitlinks);
  }
  if (!hasGitlinks && !r.files) return;
  const origin = await safeOrigin(r.repo);
  if (!endpoint(origin)) throw new Error("Unsupported origin for warm submodules.");
  const destinations = await approvedDestinations(r.repo, origin);
  const key = createHash("sha256").update(JSON.stringify([2, entry, origin, [...destinations]])).digest("hex");
  return { key, origin, baseBranches: entry?.baseBranches, destinations };
}

async function safeOrigin(cwd: string, gitDir?: string, signal?: AbortSignal) {
  signal?.throwIfAborted();
  const config = await localGitConfig(cwd, gitDir ? ["--git-dir", gitDir] : []);
  const urls = config.filter(({ lower }) => lower === "remote.origin.url");
  if (urls.length !== 1 || config.some(({ lower }) => lower.startsWith("url.") || lower === "remote.origin.vcs")) {
    throw new Error("Ambiguous origin or Git URL override.");
  }
  const origin = urls[0]!.value;
  signal?.throwIfAborted();
  if (await git(cwd, ...(gitDir ? ["--git-dir", gitDir] : []), "remote", "get-url", "origin") !== origin) {
    throw new Error("Git rewrites the origin URL.");
  }
  return origin;
}

async function moduleConfig(root: string) {
  const file = join(root, ".gitmodules");
  const metadata = await lstat(file);
  if (!metadata.isFile() || metadata.size > 256 * 1024) throw new Error("Invalid .gitmodules.");
  const listing = await git(tmpdir(), "config", "--no-includes", "--null", "--file", file, "--list");
  const modules = new Map<string, { path?: string; url?: string }>();
  for (const record of listing.split("\0").filter(Boolean)) {
    const field = /^submodule\.(.+)\.(path|url|branch|update|ignore|fetchrecursesubmodules|shallow)\n([^\r\n]*)$/.exec(record);
    if (!field || !validModulePath(field[1]!)) throw new Error("Unsupported submodule configuration.");
    const [, name, key, value] = field;
    if (key === "update" && !["checkout", "merge", "rebase", "none"].includes(value!)) throw new Error("Unsafe submodule update mode.");
    if (key !== "path" && key !== "url") continue;
    const module = modules.get(name!) ?? {};
    if (module[key] !== undefined || !value) throw new Error("Ambiguous submodule configuration.");
    module[key] = value;
    modules.set(name!, module);
  }
  for (const name of modules.keys()) {
    const parts = name.split("/");
    while (parts.length > 1) {
      parts.pop();
      if (modules.has(parts.join("/"))) throw new Error("Overlapping submodule repository names.");
    }
  }
  return modules;
}

async function initializeModule(directParentOrigin: string, rawUrl: string, commit: string, commonDir: string, checkout: string,
  existing: boolean, localUrls: string[], policy: WarmSubmodulePolicy) {
  const authorized = (url: string) => resolveDestination(url, policy.origin, policy.destinations);
  const matches = (url: string, destination: string) => equivalentEndpoints(url, destination) ||
    equivalentEndpoints(authorized(url), destination);
  const checkOverride = (destination: string) => {
    if (localUrls.length > 1 || (localUrls.length && !matches(localUrls[0]!, destination))) {
      throw new Error("Local submodule URL differs from the verified URL.");
    }
  };
  const relative = /^\.\.?\/[a-z0-9_./-]+$/i.test(rawUrl);
  async function cachedAt(url: string) {
    if (await realpath(commonDir) !== commonDir) throw new Error("Unexpected submodule Git location.");
    await prepareGitProtection({ root: checkout, commonDir, layout: "linked" });
    if (!matches(await safeOrigin(tmpdir(), commonDir), url)) throw new Error("Cached submodule origin differs from the verified URL.");
    return git(tmpdir(), "--git-dir", commonDir, "cat-file", "-e", `${commit}^{commit}`)
      .then(() => true, () => false);
  }
  if (!relative) {
    const destination = authorized(rawUrl);
    checkOverride(destination);
    if (existing && await cachedAt(destination)) return destination;
  }
  const scratch = await mkdtemp(join(dirname(commonDir), ".paseo-module-"));
  const native = (...args: string[]) => runSafeGit(scratch, args, {
    timeoutMs: 120_000, noPrograms: true, isolatedConfig: true,
  });
  try {
    await native("init", "--template=", "--object-format=" + (commit.length === 64 ? "sha256" : "sha1"), "-q");
    await native("remote", "add", "origin", directParentOrigin);
    await writeFile(join(scratch, ".gitmodules"), `[submodule "module"]\npath = module\nurl = ${rawUrl}\n`);
    await native("add", "--", ".gitmodules");
    await native("update-index", "--add", "--cacheinfo", `160000,${commit},module`);
    await native("submodule", "init", "--", "module");
    const url = authorized(await native("config", "--local", "--get", "submodule.module.url"));
    checkOverride(url);
    if (existing && relative && await cachedAt(url)) return url;
    await native("remote", "add", "paseo-warm-module", url);
    if (await git(scratch, "remote", "get-url", "paseo-warm-module") !== url) {
      throw new Error("Git rewrites the verified submodule URL.");
    }
    await native("config", "--local", "submodule.module.url", url);
    await native("submodule", "update", "--checkout", "--no-recommend-shallow", "--", "module");
    const initialized = join(scratch, ".git", "modules", "module");
    await native("--git-dir", initialized, "config", "--local", "--unset", "core.worktree");
    // Publish the cache atomically. If a cache already exists, transfer only the verified gitlink
    // from the private repository. The network operation never uses the cached repository's config.
    if (!existing) {
      try {
        await rename(initialized, commonDir);
        return url;
      } catch (error) {
        const { code } = error as NodeJS.ErrnoException;
        if (code !== "ENOTEMPTY" && code !== "EEXIST") throw error;
      }
    }
    if (!await cachedAt(url)) {
      await runSafeGit(tmpdir(), ["--git-dir", commonDir, "fetch", "--quiet", "--no-tags",
        "--no-recurse-submodules", "--no-write-fetch-head", "--refmap=", "--upload-pack=git-upload-pack",
        pathToFileURL(initialized).href, commit], { timeoutMs: 120_000, allowProtocols: ["file"], noPrograms: true, isolatedConfig: true });
    }
    return url;
  } finally {
    await rm(scratch, { recursive: true, force: true });
  }
}

// A linked module can contain thousands of tiny blobs. On shared storage the time is
// dominated by file creation, so a single checkout can time out even with cached objects.
// Populate the initial index once and bound each write to a batch of verified paths.
async function materializeSubmodule(checkout: string, module: string, commit: string, paths: Iterable<string>) {
  await git(checkout, "read-tree", commit);
  const files = [...paths].sort();
  const batchSize = 256;
  for (let offset = 0; offset < files.length; offset += batchSize) {
    const input = files.slice(offset, offset + batchSize).join("\0") + "\0";
    try {
      await runSafeGit(checkout, ["-c", "checkout.workers=4", "-c", "checkout.thresholdForParallelism=64",
        "checkout-index", "--index", "-z", "--stdin"], {
        timeoutMs: 30_000, noPrograms: true, input,
      });
    } catch (error) {
      throw new Error(`checkout-index failed for submodule ${module} after ${offset}/${files.length} paths.`, { cause: error });
    }
  }
}

// The previous plan was verified before moving any checkout. Remove obsolete
// children deepest first, before Git can replace a gitlink with a file or directory.
export async function prunePreparedSubmodules(r: Reservation, previous: PreparedSubmodule[], root: string,
  parent: string | undefined, expected: VerifyResult["gitlinks"]) {
  const keep = new Set(expected.map(({ path }) => join(root, path)));
  for (const child of previous.filter(({ origin }) => origin?.parent === parent)) {
    if (!keep.has(child.checkout)) await removePreparedSubtree(r, previous, child.checkout);
  }
}

async function removePreparedSubtree(r: Reservation, previous: PreparedSubmodule[], root: string) {
  const removed = previous.filter(({ checkout }) => checkout === root || checkout.startsWith(root + "/"));
  await removePreparedSubmodules(r, removed);
  for (const item of removed) previous.splice(previous.indexOf(item), 1);
}

export async function prepareSubmodules(r: Reservation, policy: WarmSubmodulePolicy, gitlinks: VerifyResult["gitlinks"],
  prepared: PreparedSubmodule[], previous: PreparedSubmodule[] = []) {
  async function populate(root: string, parent: string | undefined, parentOrigin: string, expected: VerifyResult["gitlinks"], depth: number) {
    if (!expected.length) return;
    if (depth >= maxSubmoduleDepth || prepared.length + expected.length > maxSubmodules) throw new Error("Too many submodule checkouts.");
    const configured = await moduleConfig(root);
    if (configured.size !== expected.length) throw new Error("Submodule configuration differs from the verified gitlinks.");
    const parentGit = parent ? commonDirectory(r, parent) : r.commonDir;
    const parentConfig = await submoduleConfig(parentGit);
    for (const { path, commit } of expected) {
      const matching = [...configured].filter(([, entry]) => entry.path === path);
      const [name, entry] = matching.length === 1 ? matching[0]! : [];
      if (!name || !entry?.url || !validModuleCheckout(path)) throw new Error("Ambiguous or unsupported submodule path.");
      const module = parent ? parent + "/modules/" + name : name;
      const checkout = join(root, path);
      const commonDir = commonDirectory(r, module);
      if (!validModulePath(module) || prepared.some((item) => item.module === module)) {
        throw new Error("Invalid or duplicate submodule repository.");
      }
      const atPath = previous.find((item) => item.checkout === checkout);
      if (atPath && atPath.module !== module) {
        await removePreparedSubtree(r, previous, checkout);
        if (await realpath(dirname(checkout)) !== dirname(checkout)) throw new Error("Unexpected submodule location.");
        await mkdir(checkout, { mode: 0o700 });
      }
      if (await realpath(checkout) !== checkout) {
        throw new Error("Unexpected submodule location.");
      }
      const parentDirectory = dirname(commonDir);
      // Create each directory only after checking its parent, without following a planted link.
      let directory = parentGit;
      for (const part of ["modules", ...name.split("/").slice(0, -1)]) {
        directory = join(directory, part);
        await mkdir(directory, { mode: 0o700 }).catch((error: NodeJS.ErrnoException) => {
          if (error.code !== "EEXIST") throw error;
        });
        if (await realpath(directory) !== directory || await lstat(join(directory, "HEAD")).catch((error: NodeJS.ErrnoException) => {
          if (error.code !== "ENOENT") throw error;
        })) throw new Error("Unexpected module Git directory.");
      }
      if (parentDirectory !== directory) throw new Error("Unexpected module Git parent.");
      const existing = await lstat(commonDir).catch((error: NodeJS.ErrnoException) => {
        if (error.code !== "ENOENT") throw error;
      });
      if (existing && !existing.isDirectory()) throw new Error("Unexpected submodule Git directory.");
      const overrides = localModuleUrls(parentConfig, name);
      const url = await initializeModule(parentOrigin, entry.url, commit, commonDir, checkout, Boolean(existing), overrides, policy);
      if (await realpath(commonDir) !== commonDir) throw new Error("Unexpected submodule Git location.");
      await prepareGitProtection({ root: checkout, commonDir, layout: "linked" });
      const reusable = previous.find((item) => item.module === module && item.checkout === checkout);
      if (reusable) {
        if (!reusable.origin || !equivalentEndpoints(reusable.origin.url, url) || !validModuleAdmin(reusable.admin)) {
          throw new Error("A prepared submodule's verified origin or metadata changed.");
        }
        await prepareGitProtection({ root: checkout, commonDir, layout: "linked", admin: reusable.admin });
        if (reusable.commit !== commit) {
          const children = await verifiedGitlinks(commonDir, commit);
          await prunePreparedSubmodules(r, previous, checkout, module, children);
          await git(checkout, "checkout", "--detach", "--quiet", "--no-recurse-submodules", commit);
        }
        const { gitlinks: children } = await verifyCheckout({ worktree: checkout, commit, noPrograms: true });
        prepared.push({ ...reusable, commit, origin: { url, name, parent } });
        await populate(checkout, module, url, children, depth + 1);
        continue;
      }

      await git(commonDir, "--git-dir", commonDir, "worktree", "add", "--detach", "--quiet", "--no-checkout", checkout, commit);
      const pointer = (await readFile(join(checkout, ".git"), "utf8")).trim();
      const admin = pointer.slice(`gitdir: ${commonDir}/worktrees/`.length);
      if (!validModuleAdmin(admin) || pointer !== `gitdir: ${commonDir}/worktrees/${admin}`) {
        throw new Error("Unexpected submodule worktree metadata.");
      }
      await prepareGitProtection({ root: checkout, commonDir, layout: "linked", admin });
      const verified = await verifyCheckout({
        worktree: checkout, commit, noPrograms: true,
        materialize: (paths) => materializeSubmodule(checkout, module, commit, paths),
      });
      prepared.push({ module, admin, checkout, commit, origin: { url, name, parent } });
      await populate(checkout, module, url, verified.gitlinks, depth + 1);
    }
  }
  await populate(r.path, undefined, policy.origin, gitlinks, 0);
  await checkPreparedSubmodules(r, prepared);
}

async function submoduleConfig(gitDir: string) {
  const config = await localGitConfig(tmpdir(), ["--git-dir", gitDir]);
  if (config.some(({ lower }) => lower.startsWith("url.") || /^submodule\..+\.update$/.test(lower))) {
    throw new Error("Local Git overrides submodule configuration.");
  }
  return config;
}

function localModuleUrls(config: Awaited<ReturnType<typeof submoduleConfig>>, name: string) {
  return config.filter(({ key }) => key === `submodule.${name}.url`).map(({ value }) => value);
}

export async function checkWarmSubmoduleOrigins(r: Reservation, modules: PreparedSubmodule[], options: VerificationOptions = {}) {
  const parentOrigin = await safeOrigin(r.repo, undefined, options.signal);
  options.signal?.throwIfAborted();
  const approved = await approvedDestinations(r.repo, parentOrigin);
  const matches = (url: string, destination: string) => equivalentEndpoints(url, destination) ||
    equivalentEndpoints(resolveDestination(url, parentOrigin, approved), destination);
  const configs = new Map<string, ReturnType<typeof submoduleConfig>>();
  await verifyModules(modules, options, async ({ module, origin }) => {
    if (!origin) throw new Error("Submodule origin was not verified.");
    const parentDir = origin.parent ? commonDirectory(r, origin.parent) : r.commonDir;
    let config = configs.get(parentDir);
    if (!config) {
      config = submoduleConfig(parentDir);
      configs.set(parentDir, config);
    }
    const overrides = localModuleUrls(await config, origin.name);
    options.signal?.throwIfAborted();
    if (overrides.length > 1 || (overrides.length && !matches(overrides[0]!, origin.url)) ||
        !matches(await safeOrigin(tmpdir(), commonDirectory(r, module), options.signal), origin.url)) {
      throw new Error("A prepared submodule URL changed.");
    }
  });
}

// A files-only checkout can sit through a restart without any Pod validating
// its mount plan. Require the exact recursive gitlinks, including missing children.
export function checkPreparedChildren(modules: PreparedSubmodule[], root: string, parent: string | undefined,
  links: VerifyResult["gitlinks"]) {
  const children = modules.filter(m => m.origin?.parent === parent);
  if (children.length !== links.length || links.some(link => !children.some(m =>
    m.checkout === join(root, link.path) && m.commit === link.commit))) {
    throw new Error("The files-only checkout no longer matches the recorded gitlinks.");
  }
}

export async function checkPreparedSubmodules(
  r: Reservation, prepared: PreparedSubmodule[], checkWorktree = true, options: VerificationOptions & { verifyFiles?: boolean } = {},
) {
  options.signal?.throwIfAborted();
  const discovered = await discoverSubmodules(r.path, r.commonDir);
  if (discovered.length !== prepared.length) throw new Error("The prepared submodule mounts changed.");
  await verifyModules(prepared, options, async ({ module, admin, checkout, commit }) => {
    const mounted = discovered.some((entry) => entry.module === module && entry.admin === admin && entry.checkout === checkout);
    if (!mounted) throw new Error("A prepared submodule mount changed.");
    if (!checkWorktree) return;
    const check = (...args: string[]) => {
      options.signal?.throwIfAborted();
      return git(checkout, ...args);
    };
    if (await check("symbolic-ref", "-q", "HEAD").catch(() => "") ||
        await check("rev-parse", "HEAD") !== commit ||
        await check("diff", "--cached", "--name-only", "--ignore-submodules=none") ||
        await check("status", "--porcelain", "--untracked-files=all", "--ignored", "--ignore-submodules=all")) {
      throw new Error("A prepared submodule changed.");
    }
    if (options.verifyFiles) {
      options.signal?.throwIfAborted();
      const dir = join(commonDirectory(r, module), "worktrees", admin);
      for (const name of ["gitdir", "commondir", "HEAD"]) {
        const file = await lstat(join(dir, name));
        if (!file.isFile() || file.nlink !== 1) throw new Error("Unverified submodule metadata.");
      }
      if ((await readFile(join(dir, "HEAD"), "utf8")).trim() !== commit) throw new Error("Expected a detached submodule.");
      const verified = await verifyCheckout({ worktree: checkout, commit, noPrograms: true });
      checkPreparedChildren(prepared, checkout, module, verified.gitlinks);
    }
  });
}

export async function removePreparedSubmodules(r: Reservation, modules: PreparedSubmodule[]) {
  for (const sub of [...modules].reverse()) {
    const commonDir = commonDirectory(r, sub.module);
    // Git refuses normal removal when the index contains gitlinks, even after nested worktrees
    // are removed. The caller has checked ownership, detached HEAD and every checkout's status.
    await git(commonDir, "--git-dir", commonDir, "worktree", "remove", "--force", sub.checkout);
  }
}

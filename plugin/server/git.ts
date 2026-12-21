import { lstat, mkdir, readFile, readdir, realpath, stat } from "node:fs/promises";
import { homedir, tmpdir } from "node:os";
import { basename, dirname, isAbsolute, join, relative } from "node:path";
import { runSafeGit } from "./safe-git.js";
import { verifyModules } from "./module-verification.js";
import {
  maxSubmoduleDepth, maxSubmodules, overlapsModuleMetadata, validModuleAdmin, validModuleCheckout, validModulePath,
} from "./submodule-paths.js";

// The Git layout a launch reports, so the pod mounts the Git paths that would run code as the daemon
// read-only (internal/podspec), and the checks a launch makes first. Every Git
// command here runs through runSafeGit.

export type GitLayout =
  | { layout: "none" }
  | { layout: "standalone" }
  | { layout: "linked"; admin: string; submodules?: Submodule[] };

// A linked worktree's admin directory, verified: its .git file must point directly under
// <commonDir>/worktrees, and that directory's gitdir and commondir files must point back at the checkout
// and the common directory. A workspace can rewrite all three, so a redirection is refused, never followed.
export async function linkedWorktree(workTree: string, commonDir: string) {
  const pointer = /^gitdir:\s*(.+?)\s*$/m.exec(await readFile(join(workTree, ".git"), "utf8"))?.[1];
  if (!pointer || !isAbsolute(pointer)) return undefined;
  const name = basename(pointer);
  const gitDir = join(commonDir, "worktrees", name);
  if (pointer !== gitDir || !/^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$/.test(name)) return undefined;
  const back = (await readFile(join(gitDir, "gitdir"), "utf8").catch(() => "")).trim();
  if (back !== join(workTree, ".git")) return undefined;
  const common = (await readFile(join(gitDir, "commondir"), "utf8").catch(() => "")).trim();
  if (common && await realpath(isAbsolute(common) ? common : join(gitDir, common)).catch(() => "") !== await realpath(commonDir)) {
    return undefined;
  }
  return { gitDir, name };
}

// How a workspace's Git metadata is laid out.
export async function gitLayout(root: string, commonDir: string | null): Promise<GitLayout> {
  const entry = await stat(join(root, ".git")).catch(() => undefined);
  if (!entry) return { layout: "none" };
  if (entry.isDirectory()) return { layout: "standalone" };
  if (!commonDir) throw new Error("The workspace's .git file has an unexpected format.");
  const linked = await linkedWorktree(root, commonDir);
  if (!linked) {
    throw new Error("The workspace's .git file or its worktree metadata does not point back at this checkout. " +
      "Run `git worktree repair` on the daemon before launching a workspace.");
  }
  return { layout: "linked", admin: linked.name };
}

// The Git directory is mounted read-only in workspaces, with objects, refs and logs mounted read-write
// over it and worktrees/ hidden behind a pod-local directory (internal/podspec). These must exist
// before a launch: the kubelet would otherwise create them as root, which the daemon couldn't write later.
export const writableGitDirectories = ["objects", "refs", "logs"] as const;
const parkDirectory = "paseo-sandbox-reserved";

const inside = (parent: string, path: string) => {
  const rel = relative(parent, path);
  return rel === "" || (rel !== ".." && !rel.startsWith("../") && !isAbsolute(rel));
};

// Before a launch or a warm pod. Refuses what would still let a workspace run code as the daemon, warns
// about what only Paseo's own (not yet hardened) Git could run, and creates the mounted directories
// as the daemon user.
// - extensions.worktreeConfig makes the workspace's own config.worktree a writable config source.
// - reftable repositories keep their refs in reftable/, which workspaces can't write.
// - A commondir file in the main Git directory sends Git in the main checkout elsewhere.
// - A symlink or a hardlink among the protected files and directories that leads into workspace-writable
//   storage: the pod's read-only mount covers one name, but the daemon reaches the same file through
//   another. Workspace-writable storage is every checkout of the repository and the Git directory's
//   objects, refs, logs and admin directories.
// - An include that resolves into workspace-writable storage.
// - core.hooksPath or core.fsmonitor in workspace-writable storage (such as husky's .husky) is only
//   reported: the plugin's Git never runs them and the workspace keeps using its hooks in the pod, but
//   Paseo's own Git would run them (see docs/git-hardening-proposal.md).
export async function prepareGitProtection(
  { root, commonDir, layout, admin, parked = false, warn = console.error }:
  { root: string; commonDir: string; layout: GitLayout["layout"]; admin?: string; parked?: boolean; warn?: (message: string) => void },
) {
  if (layout === "none") return;
  // The repository's own config file and what it includes, not the hardened command line's pins.
  const config = (args: string[]) =>
    runSafeGit(tmpdir(), ["config", "--file", join(commonDir, "config"), ...args], { timeoutMs: 10_000 }).catch((error: unknown) => {
      // Git exits 1 with no diagnostic when a queried key is absent.
      if (error instanceof Error && error.message === "git exited with 1") return "";
      throw error;
    });
  const [worktreeConfig, refStorage, includes, hooksPath, fsmonitor] = await Promise.all([
    config(["--includes", "--bool", "--get", "extensions.worktreeConfig"]),
    config(["--includes", "--get", "extensions.refStorage"]),
    config(["--get-regexp", "^include(if\\..*)?\\.path$"]),
    config(["--includes", "--get", "core.hooksPath"]),
    config(["--includes", "--get", "core.fsmonitor"]),
  ]);
  if (worktreeConfig === "true") {
    throw new Error("This repository sets extensions.worktreeConfig, which lets a workspace write Git config the daemon " +
      "would run. Unset it (git config --unset extensions.worktreeConfig) to launch workspaces.");
  }
  if (refStorage === "reftable") {
    throw new Error("This repository stores refs in reftable, which workspaces can't update. Sandboxes support the files ref storage.");
  }
  // Every checkout of this repository, from the admin directories' back-pointers, and the Git directory's
  // writable parts. A standalone checkout's own .git is read-only in its pod.
  const checkouts = new Set([root]);
  for (const parent of ["worktrees", parkDirectory]) {
    const directory = join(commonDir, parent);
    const names = await readdir(directory).catch(() => [] as string[]);
    await verifyModules(names, { parallel: true }, async (name) => {
      const back = (await readFile(join(directory, name, "gitdir"), "utf8").catch(() => "")).trim();
      if (isAbsolute(back)) checkouts.add(dirname(back));
    });
  }
  const gitWritable = [...writableGitDirectories, "worktrees", parkDirectory].map((name) => join(commonDir, name));
  const expand = (path: string) => path.startsWith("~/") ? join(homedir(), path.slice(2)) : path;
  const instanceWritable = (path: string) => {
    const target = expand(path);
    return [...checkouts].some((checkout) => inside(checkout, target) && !inside(commonDir, target)) ||
      gitWritable.some((directory) => inside(directory, target));
  };
  const resolved = async (path: string) => realpath(path).catch(() => path);
  for (const line of includes.split("\n").filter(Boolean)) {
    const value = line.slice(line.indexOf(" ") + 1);
    const target = value.startsWith("~") || isAbsolute(value) ? expand(value) : join(commonDir, value);
    if (instanceWritable(target) || instanceWritable(await resolved(target))) {
      throw new Error(`This repository's config includes ${value}, which a workspace can write. Move the included file ` +
        "out of the checkouts and the Git directory's objects, refs and logs to launch workspaces.");
    }
  }
  for (const [key, value] of [["core.hooksPath", hooksPath], ["core.fsmonitor", fsmonitor]] as const) {
    if (!value || value === "true" || value === "false") continue;
    if ((!isAbsolute(value) && !value.startsWith("~")) || instanceWritable(value)) {
      warn(`KubePools: ${root} sets ${key} to "${value}", where a workspace can write. The plugin's Git never ` +
        "runs it; Paseo's own Git still may, so review it before working in this workspace on the daemon.");
    }
  }
  const adminDir = layout === "linked" && admin ? join(commonDir, parked ? parkDirectory : "worktrees", admin) : undefined;
  for (const name of [...writableGitDirectories, ...(layout === "linked" ? ["worktrees"] : [])]) {
    await mkdir(join(commonDir, name), { recursive: true, mode: 0o700 });
  }
  const expect = async (path: string, kind: "file" | "directory") => {
    const entry = await lstat(path).catch(() => undefined);
    if (!entry || entry.isSymbolicLink() || (kind === "file" ? !entry.isFile() : !entry.isDirectory())) {
      throw new Error(`${path} must be a real ${kind}, not a symlink, before a workspace can use this repository. ` +
        "Check it for tampering, then restore it on the daemon.");
    }
    if (kind === "file" && entry.nlink > 1) {
      throw new Error(`${path} has other hard links, through which a workspace could change it. Check it for tampering, ` +
        "then replace it with a single copy on the daemon.");
    }
  };
  await expect(commonDir, "directory");
  if (await lstat(join(commonDir, "commondir")).catch(() => undefined)) {
    throw new Error(`${join(commonDir, "commondir")} redirects this repository's Git to another directory, as a workspace ` +
      "from before v0.8.10 could have planted. Check it, remove it on the daemon, and launch again.");
  }
  await expect(join(commonDir, "config"), "file");
  for (const name of [...writableGitDirectories, ...(layout === "linked" ? ["worktrees"] : [])]) {
    await expect(join(commonDir, name), "directory");
  }
  // Replace refs swap any object Git reads, for Paseo's own Git too: pods mount refs/replace read-only,
  // so it must exist as a real directory, and hold none (a workspace from before v0.8.17 could have planted some).
  const replace = join(commonDir, "refs", "replace");
  await mkdir(replace, { recursive: true, mode: 0o700 });
  await expect(replace, "directory");
  const packed = await readFile(join(commonDir, "packed-refs"), "utf8").catch(() => "");
  if ((await readdir(replace, { recursive: true })).length || /^[0-9a-f]+ refs\/replace\//m.test(packed)) {
    throw new Error(`${commonDir} has replace refs (refs/replace), which make Git, including Paseo's, read other objects ` +
      "than those named. A workspace could have planted them. Review them with git replace -l and delete them with " +
      "git replace -d on the daemon to launch workspaces.");
  }
  // Directories Git reads programs or attributes from: they may be links (dotfile managers make them),
  // but not into workspace-writable storage.
  for (const name of ["hooks", "info", "modules", parkDirectory]) {
    const path = join(commonDir, name);
    const entry = await lstat(path).catch(() => undefined);
    if (entry?.isSymbolicLink() && instanceWritable(await resolved(path))) {
      throw new Error(`${path} links into storage a workspace can write. Restore a real directory on the daemon to launch workspaces.`);
    }
  }
  const hooks = await resolved(join(commonDir, "hooks"));
  for (const hook of await readdir(hooks).catch(() => [] as string[])) {
    const path = join(hooks, hook);
    const entry = await lstat(path);
    if (entry.isSymbolicLink() && instanceWritable(await resolved(path))) {
      throw new Error(`The hook ${path} links into storage a workspace can write. Copy the hook into .git/hooks to launch workspaces.`);
    }
    if (entry.isFile() && entry.nlink > 1) {
      throw new Error(`The hook ${path} has other hard links, through which a workspace could change it. ` +
        "Replace it with a single copy on the daemon to launch workspaces.");
    }
  }
  if (adminDir) {
    await expect(join(root, ".git"), "file");
    await expect(adminDir, "directory");
    for (const file of ["commondir", "gitdir"]) await expect(join(adminDir, file), "file");
    // The pod mounts a pod-local directory over the admin directory's logs; its mount point must exist.
    await mkdir(join(adminDir, "logs"), { recursive: true, mode: 0o700 });
    await expect(join(adminDir, "logs"), "directory");
  }
}

export type Submodule = { module: string; admin: string };

// The workspace's submodule checkouts that are linked worktrees of repositories under
// <commonDir>/modules (as a daemon-side worktree setup such as `asdev worktree adopt` makes them),
// recursively. A workspace can edit .gitmodules and the checkouts, so each one is verified: inside the
// workspace without symlinks, its .git file pointing directly into <commonDir>/modules/<module>/worktrees,
// and that admin directory's gitdir and commondir pointing back. Anything else is left out (not mounted).
export async function discoverSubmodules(root: string, commonDir: string): Promise<(Submodule & { checkout: string })[]> {
  const found: (Submodule & { checkout: string })[] = [];
  const modulesRoot = join(commonDir, "modules");
  const walk = async (checkout: string, parentGit: string, depth: number) => {
    if (depth >= maxSubmoduleDepth) return;
    const moduleFile = join(checkout, ".gitmodules");
    const metadata = await lstat(moduleFile).catch(() => undefined);
    if (!metadata?.isFile() || metadata.size > 256 * 1024) return;
    const listing = await runSafeGit(tmpdir(), ["config", "--no-includes", "--null", "--file", moduleFile, "--get-regexp", "^submodule\\..*\\.path$"],
      { timeoutMs: 10_000 }).catch(() => "");
    for (const record of listing.split("\0").filter(Boolean)) {
      const match = /^submodule\.(.+)\.path\n([^\r\n]+)$/.exec(record);
      if (!match) continue;
      const name = match[1]!;
      const path = match[2]!;
      if (!validModulePath(name) || !validModuleCheckout(path)) continue;
      const directory = join(checkout, path);
      if (await realpath(directory).catch(() => "") !== directory || !inside(root, directory)) continue;
      const pointerFile = await lstat(join(directory, ".git")).catch(() => undefined);
      if (!pointerFile?.isFile()) continue;
      const pointer = /^gitdir:\s*(.+?)\s*$/m.exec(await readFile(join(directory, ".git"), "utf8"))?.[1];
      if (!pointer || !isAbsolute(pointer) || !inside(modulesRoot, pointer) || await realpath(pointer).catch(() => "") !== pointer) continue;
      const admin = basename(pointer);
      const repository = dirname(dirname(pointer));
      if (repository !== join(parentGit, "modules", name) ||
          basename(dirname(pointer)) !== "worktrees" || !validModuleAdmin(admin)) continue;
      const module = relative(modulesRoot, repository);
      if (!validModulePath(module)) continue;
      const back = (await readFile(join(pointer, "gitdir"), "utf8").catch(() => "")).trim();
      const common = (await readFile(join(pointer, "commondir"), "utf8").catch(() => "")).trim();
      if (back !== join(directory, ".git") || !common ||
          await realpath(isAbsolute(common) ? common : join(pointer, common)).catch(() => "") !== await realpath(repository).catch(() => repository)) {
        continue;
      }
      if (found.length >= maxSubmodules) {
        throw new Error(`This workspace has more than ${maxSubmodules} submodule repositories; workspaces support at most ${maxSubmodules}.`);
      }
      found.push({ module, admin, checkout: directory });
      await walk(directory, repository, depth + 1);
    }
  };
  await walk(root, commonDir, 0);
  const names = new Set(found.map(({ module }) => module));
  if (names.size !== found.length || found.some(({ module }) => overlapsModuleMetadata(module, names))) {
    throw new Error("Overlapping submodule repository metadata.");
  }
  return found;
}

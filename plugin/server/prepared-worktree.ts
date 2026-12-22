import { lifecycle, type AdoptionStep, type PreparationStep } from "./lifecycle-log.js";
import type { WorktreeSetupEntry } from "./worktree-setup.js";
import { createHash, randomBytes } from "node:crypto";
import { lstat, mkdir, readFile, readdir, realpath, rename, rm, unlink, writeFile } from "node:fs/promises";
import { basename, dirname, join } from "node:path";
import type { PluginWorktreeCreateInput } from "@getpaseo/plugin/server";
import { knowRepository, runSafeGit } from "./safe-git.js";
import { prepareGitProtection } from "./git.js";
import { UnsupportedCheckoutConversion, verifiedGitlinks, verifyBaseOnOrigin, verifyCheckout } from "./verify-checkout.js";
import {
  checkPreparedChildren, checkPreparedSubmodules, checkWarmSubmoduleOrigins, prepareSubmodules,
  prunePreparedSubmodules, removePreparedSubmodules, UnapprovedSubmoduleDestination,
  warmSubmodulePolicy, type PreparedSubmodule, type WarmSubmodulePolicy,
} from "./warm-checkout.js";

// Prepared checkouts for New workspace.
//
// Each reservation is a detached linked worktree at its final path, P = <worktrees>/<project hash>/<id>,
// the same layout Paseo uses for native worktrees. A warm pod can therefore mount P exactly before any
// workspace exists. While reserved, its Git admin directory is parked outside `<common>/worktrees`, so
// `git worktree list` (and Paseo's pre-creation snapshot) does not report it. The worktree manager
// claims it in place: it restores the admin directory, checks the checkout is untouched, creates the
// requested branch and returns P. Path, inode and index stay the same; Paseo then adopts the worktree
// and runs native setup. Any failed check falls back to Paseo's normal checkout.

const id = /^[0-9a-f]{32}$/;
// Older versions only load, sweep or publish bare hex IDs. Keep this namespace
// distinct for the record, parked admin directory and final worktree path.
const filesId = /^files-[0-9a-f]{32}$/;
const parkDirectory = "paseo-sandbox-reserved";
// Ignored output a project setup script regenerates; anything else (such as .env) may be user data.
const disposable = /^(?:[^/]+\/)*(?:node_modules|\.venv|venv|__pycache__|\.pytest_cache|\.mypy_cache|\.ruff_cache|\.turbo|\.next|\.cache|dist|build|target|coverage)(?:\/|$)/;
const legacyName = /^paseo-prepared-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

export type PoolKey = { connectionId: string; profile: string };
export type Phase = "preparing" | "ready" | "refreshing" | "claiming" | "claimed" | "retiring" | "retained";
export type Reservation = {
  id: string;
  projectId: string;
  repo: string;
  commonDir: string;
  ref: string;
  commit: string;
  path: string;
  pool: PoolKey | null;
  // Binding to the project, Gateway and grant for files-only inventory. Never a Pod lease.
  files?: string;
  phase: Phase;
  created: number;
  claimedAt?: number;
  // Keep the already acknowledged standby while this process validates the claim.
  claimHoldUntil?: number;
  setupKey?: string;
  // A fully verified checkpoint that stayed unpublished while the base moved.
  checkpoint?: boolean;
  // Retain the trusted origin policy witness if a newer base removes all gitlinks.
  checkpointPolicy?: { commit: string; key: string };
  submodules?: PreparedSubmodule[];
  // A base commit the checkout could not move to in place; skipped until the base moves again.
  failedTarget?: string;
  // The commit a persisted refresh is moving to, for recovery after a crash.
  target?: string;
  // Claimed before reaching its base: the branch is moved there in the background, and every
  // launch in the workspace waits for it.
  pending?: { target: string; branch: string };
  // Why that background update failed; launches report it instead of running on the old base.
  pendingError?: string;
  // Claimed by a workspace whose Execution is not this reservation's pool: its warm pod is not wanted.
  released?: boolean;
};

// Every Git call is hardened: these repositories are writable by workspaces (see safe-git.ts).
function git(cwd: string, ...args: string[]) {
  return runSafeGit(cwd, args, { timeoutMs: 10 * 60_000 });
}

const exists = (path: string) => lstat(path).then(() => true, (error: NodeJS.ErrnoException) => {
  if (error.code === "ENOENT") return false;
  throw error;
});

// Paseo 0.18 places a project's worktrees under the first 8 base-36 digits of sha256(repository root).
export function projectHash(repoRoot: string) {
  const digest = createHash("sha256").update(repoRoot).digest();
  let value = 0n;
  for (let index = 0; index < 8; index++) value = (value << 8n) | BigInt(digest[index] ?? 0);
  return value.toString(36).padStart(13, "0").slice(0, 8);
}

// Same resolution as Paseo's base branch lookup, so prepare and claim agree on the ref.
export async function qualifyBaseRef(repo: string, requested: string) {
  const name = requested.trim();
  const exact = name.startsWith("refs/") ? name : name.startsWith("origin/") ? `refs/remotes/${name}` : undefined;
  for (const candidate of exact ? [exact] : [`refs/heads/${name}`, `refs/remotes/origin/${name}`]) {
    if (!/^refs\/(?:heads|remotes)\//.test(candidate)) continue;
    try {
      await git(repo, "check-ref-format", candidate);
      await git(repo, "rev-parse", "--verify", "--quiet", "--end-of-options", `${candidate}^{commit}`);
      return candidate;
    } catch {
      // Try the next candidate.
    }
  }
  return undefined;
}

const resolveCommit = (repo: string, ref: string) =>
  git(repo, "rev-parse", "--verify", "--end-of-options", `${ref}^{commit}`);

// A working directory as given and by real path (reservation paths are real paths).
async function pathsOf(cwd: string) {
  return [...new Set([cwd.replace(/\/+$/, ""), await resolvedPath(cwd)])];
}
const contains = (entry: { path: string }, paths: string[]) =>
  paths.some((path) => path === entry.path || path.startsWith(entry.path + "/"));

export class WorkspaceNotReady extends Error {}
export class CheckoutWaitTimeout extends WorkspaceNotReady {}

// The real path of `path`, resolving the nearest existing ancestor when the path itself does not exist.
async function resolvedPath(path: string): Promise<string> {
  let head = path.replace(/\/+$/, "") || "/";
  const rest: string[] = [];
  for (;;) {
    const real = await realpath(head).catch(() => undefined);
    if (real) return [real, ...rest].join("/").replace(/\/+/g, "/");
    const parent = dirname(head);
    if (parent === head) return path;
    rest.unshift(basename(head));
    head = parent;
  }
}

export function createReservationStore(worktreesBase: string, options: {
  // Claim at the reserved commit and move to the base in the background (default true).
  parallel?: boolean;
  // Test hook: wait this long before starting a background update.
  updateDelayMs?: number;
  // Inspect the base and return its verified-origin policy when it contains gitlinks.
  warmSetup?: (r: Reservation) => Promise<WarmSubmodulePolicy | undefined>;
  verifyOrigin?: typeof verifyBaseOnOrigin;
} = {}) {
  const recordsDirectory = join(worktreesBase, ".sandbox-reservations");
  const reservations = new Map<string, Reservation>();
  const readyUntil = new Map<string, number>();
  const preparingIDs = new Set<string>();
  const readyLeaseMs = 10_000;
  const claimHoldMs = 2 * 60_000;
  const admin = (r: Reservation) => join(r.commonDir, "worktrees", r.id);
  const parked = (r: Reservation) => join(r.commonDir, parkDirectory, r.id);
  // Claim, refresh and retirement of one reservation never overlap.
  const locks = new Map<string, Promise<unknown>>();
  // Background updates of claimed checkouts, by reservation ID.
  const updates = new Map<string, Promise<void>>();
  // Launch gates wait for the records to be loaded after a restart.
  let loading: Promise<unknown> = Promise.resolve();
  function locked<T>(reservationId: string, operation: () => Promise<T>): Promise<T> {
    const previous = locks.get(reservationId) ?? Promise.resolve();
    const current = previous.catch(() => undefined).then(operation);
    locks.set(reservationId, current);
    void current.catch(() => undefined).finally(() => {
      if (locks.get(reservationId) === current) locks.delete(reservationId);
    });
    return current;
  }

  async function save(r: Reservation) {
    await mkdir(recordsDirectory, { recursive: true, mode: 0o700 });
    const file = join(recordsDirectory, `${r.id}.json`);
    const tmp = r.files ? file + "." + randomBytes(8).toString("hex") + ".tmp" : file + ".tmp";
    await writeFile(tmp, JSON.stringify(r), { mode: 0o600, flag: r.files ? "wx" : "w" });
    await rename(tmp, file);
  }

  async function drop(r: Reservation) {
    reservations.delete(r.id);
    readyUntil.delete(r.id);
    await unlink(join(recordsDirectory, `${r.id}.json`)).catch(() => undefined);
  }

  // The checkout still points at this reservation's admin directory and nothing else moved in.
  async function owned(r: Reservation) {
    if (await realpath(r.path).catch(() => undefined) !== r.path) return false;
    const pointer = await readFile(join(r.path, ".git"), "utf8").catch(() => "");
    return pointer.trim() === `gitdir: ${admin(r)}`;
  }

  // Git in the checkout: through its registered metadata, or through the parked metadata so a
  // reserved checkout never appears in `git worktree list` (and Paseo's creation snapshot).
  const inCheckout = (r: Reservation, parkedState: boolean, ...args: string[]) =>
    runSafeGit(r.path, [...(parkedState ? ["--git-dir", parked(r), "--work-tree", r.path] : []), ...args],
      { timeoutMs: 10 * 60_000, noPrograms: Boolean(r.setupKey) });

  async function untouched(r: Reservation, parkedState = false, commit = r.commit) {
    return !await inCheckout(r, parkedState, "symbolic-ref", "-q", "HEAD").catch(() => "") &&
      await inCheckout(r, parkedState, "rev-parse", "HEAD") === commit &&
      (!r.submodules || !await inCheckout(r, parkedState, "diff", "--cached", "--name-only", "--ignore-submodules=none")) &&
      await inCheckout(r, parkedState, "status", "--porcelain", "--untracked-files=all", "--ignored",
        ...(r.submodules ? ["--ignore-submodules=all"] : [])) === "";
  }

  // Check both directions before moving metadata. A parked admin directory has the
  // same depth as its registered location, so its relative commondir still resolves.
  async function filesOwned(r: Reservation, dir: string) {
    if (!await owned(r) || await realpath(dir) !== dir || r.commonDir !== join(r.repo, ".git")) return false;
    for (const path of [join(r.path, ".git"), ...["gitdir", "commondir", "HEAD"].map(name => join(dir, name))]) {
      const file = await lstat(path);
      if (!file.isFile() || file.nlink !== 1) return false;
    }
    const common = (await readFile(join(dir, "commondir"), "utf8")).trim();
    return common === "../.." && (await readFile(join(dir, "gitdir"), "utf8")).trim() === join(r.path, ".git");
  }

  async function parkedOwned(r: Reservation) {
    if (await realpath(r.path).catch(() => undefined) !== r.path || await exists(admin(r))) return false;
    if (r.files) return filesOwned(r, parked(r)).catch(() => false);
    const pointer = await readFile(join(parked(r), "gitdir"), "utf8").catch(() => "");
    return pointer.trim() === join(r.path, ".git") && await owned(r);
  }

  // Only one claimant (or cleaner) can win the rename, even with a second
  // reader of a pre-handoff record. Never take over an already open checkout.
  async function takeParked(r: Reservation) {
    if (!await parkedOwned(r)) return false;
    await mkdir(join(r.commonDir, "worktrees"), { recursive: true });
    return rename(parked(r), admin(r)).then(() => true, () => false);
  }

  async function unpark(r: Reservation) {
    if (!await exists(parked(r))) return await exists(admin(r));
    await mkdir(join(r.commonDir, "worktrees"), { recursive: true });
    // rename(2) refuses to replace a non-empty directory, so another worktree's metadata is never overwritten.
    await rename(parked(r), admin(r));
    return true;
  }

  // Moves an unparked, untouched checkout to another commit of its base, in place: same path,
  // inode and reservation, so a warm pod mounting it stays valid. On failure the checkout is put
  // back on its recorded commit; the caller re-checks it before using or parking it again.
  async function moveTo(r: Reservation, commit: string, parkedState: boolean) {
    try {
      await git(r.repo, "cat-file", "-e", `${commit}^{commit}`);
      await inCheckout(r, parkedState, "checkout", "--detach", "--quiet", commit);
      if (!await untouched(r, parkedState, commit)) throw new Error("The updated checkout is not clean.");
      r.commit = commit;
      delete r.failedTarget;
      return true;
    } catch {
      // Callers verify the checkout is untouched under the reservation lock right before moving it,
      // so any difference now comes from this partial checkout (git can exit 0 after failing to
      // write a file). Restoring the recorded commit by force discards only that; the caller's
      // checks still retain the checkout if it is not clean afterwards.
      await inCheckout(r, parkedState, "checkout", "--detach", "--force", "--quiet", r.commit).catch(() => undefined);
      r.failedTarget = commit;
      return false;
    }
  }

  async function currentWarmSetup(r: Reservation) {
    if (!r.pool || !options.warmSetup) return true;
    const commit = await resolveCommit(r.repo, r.ref);
    if (r.setupKey && commit !== r.commit) return false;
    return (await options.warmSetup({ ...r, commit }))?.key === r.setupKey;
  }

  // Keeps a reserved checkout on the current commit of its base without touching its warm pod.
  // The checkout stays parked throughout, so Paseo never sees it as an existing worktree.
  async function refresh(r: Reservation, surge: boolean, entry?: WorktreeSetupEntry) {
    if (r.phase !== "ready") return;
    if (r.files) {
      // Replace a moved base while detached. Never move an assigned branch asynchronously.
      if (!entry || !await parkedOwned(r)) return;
      // Use this pass's authorized entry. Claims always perform fresh discovery.
      const current = await resolveCommit(r.repo, r.ref).catch(() => undefined);
      if (current !== r.commit || (await warmSubmodulePolicy(entry, r))?.key !== r.setupKey) return retire(r);
      return "files-current" as const;
    }
    if (surge && !await (async () => await parkedOwned(r) && await untouched(r, true))().catch(() => false)) {
      return retire(r);
    }
    if (!await currentWarmSetup(r).catch(() => false)) {
      // A moved verified base needs a new checkout. Hold the old one only
      // while both commits still have the same trusted setup policy.
      const warmSetup = options.warmSetup;
      const canReplace = surge && r.setupKey && warmSetup && await (async () => {
        const commit = await resolveCommit(r.repo, r.ref);
        return commit !== r.commit && (await warmSetup({ ...r, commit }))?.key === r.setupKey &&
          (await warmSetup(r))?.key === r.setupKey;
      })().catch(() => false);
      if (canReplace) {
        readyUntil.delete(r.id);
        return "replacement-needed" as const;
      }
      return retire(r);
    }
    const target = await resolveCommit(r.repo, r.ref).catch(() => "");
    if (!target || target === r.commit || target === r.failedTarget) return;
    let healthy = false;
    try {
      if (!await parkedOwned(r) || !await untouched(r, true)) throw new Error("Reservation changed.");
      r.phase = "refreshing";
      r.target = target;
      if (!await save(r).then(() => true, () => false)) {
        // Without a recovery record, do not move; try again on the next pass.
        r.phase = "ready";
        delete r.target;
        return;
      }
      await moveTo(r, target, true);
      healthy = await untouched(r, true);
    } catch {
      // Checked below.
    }
    r.phase = "ready";
    delete r.target;
    if (!healthy) return retire(r);
    await save(r).catch(() => undefined);
  }

  async function checkpointPolicy(r: Reservation) {
    const current = await options.warmSetup?.(r);
    if (current?.key !== r.setupKey) throw new Error("The warm setup policy changed.");
    if (current) return current;
    const witness = r.checkpointPolicy;
    const previous = witness && await options.warmSetup?.({ ...r, commit: witness.commit });
    if (!previous || previous.key !== witness?.key) throw new Error("The warm setup policy changed.");
    return previous;
  }

  async function verifyParkedCheckout(r: Reservation, commit: string) {
    if (!await unpark(r)) throw new Error("The prepared checkout could not be opened.");
    try {
      return await verifyCheckout({ worktree: r.path, commit, commonDir: r.commonDir, noPrograms: true });
    } finally {
      await rename(admin(r), parked(r));
    }
  }

  async function catchUpWarmBase(r: Reservation) {
    const warmSetup = options.warmSetup;
    if (!warmSetup) throw new Error("Warm preparation policy is unavailable.");
    // Clear the checkpoint before any mutation. A crash while it is cleared
    // leaves a fenced checkout that can never be published or adopted.
    for (let attempt = 0; attempt < 3; attempt++) {
      const currentPolicy = await checkpointPolicy(r);
      const next = await resolveCommit(r.repo, r.ref);
      if (next === r.commit) return true;
      const nextPolicy = await warmSetup({ ...r, commit: next });
      const gitlinks = await verifiedGitlinks(r.repo, next);
      if (gitlinks.length && !nextPolicy) throw new Error("The new base has no trusted submodule policy.");
      const verification = nextPolicy ?? currentPolicy;
      try {
        await (options.verifyOrigin ?? verifyBaseOnOrigin)({ sourceCheckout: r.repo, commit: next,
          expectedOrigin: verification.origin, branches: verification.baseBranches });
      } catch {
        // The last locally verified checkpoint is still intact. Retry origin
        // verification on a later pass without offering either partial plan.
        lifecycle("reservation", "failed", { reservationId: r.id }, { reason: "base-changed" });
        return false;
      }
      const previous = [...(r.submodules ?? [])];
      if (!await parkedOwned(r) || !await untouched(r, true)) throw new Error("The warm checkpoint changed.");
      await checkPreparedSubmodules(r, previous);
      if (previous.length) await checkWarmSubmoduleOrigins(r, previous);

      const since = performance.now();
      lifecycle("reservation", "start", { reservationId: r.id }, { reason: "base-changed" });
      delete r.checkpoint;
      await save(r);
      await prunePreparedSubmodules(r, previous, r.path, undefined, gitlinks);
      await runSafeGit(r.path, ["--git-dir", parked(r), "--work-tree", r.path,
        "checkout", "--detach", "--quiet", "--no-recurse-submodules", next],
      { timeoutMs: 10 * 60_000, noPrograms: true });
      const checked = await verifyParkedCheckout(r, next);
      r.commit = next;
      r.setupKey = nextPolicy?.key;
      if (nextPolicy) r.checkpointPolicy = { commit: next, key: nextPolicy.key };
      r.submodules = nextPolicy ? [] : undefined;
      if (nextPolicy && r.submodules) {
        await prepareSubmodules(r, nextPolicy, checked.gitlinks, r.submodules, previous);
      }
      r.checkpoint = true;
      await save(r);
      lifecycle("reservation", "updated", { reservationId: r.id }, { since, reason: "base-changed" });
    }
    await checkpointPolicy(r);
    if (await resolveCommit(r.repo, r.ref) === r.commit) return true;
    lifecycle("reservation", "deferred", { reservationId: r.id }, { reason: "base-changed" });
    return false;
  }

  async function publishPrepared(r: Reservation, since: number) {
    if (r.files) {
      if (!r.setupKey || !r.submodules || !await parkedOwned(r) || !await currentWarmSetup(r)) {
        throw new Error("The files-only checkout is no longer eligible.");
      }
      await checkWarmSubmoduleOrigins(r, r.submodules);
    } else if (r.checkpoint && !await catchUpWarmBase(r)) return;
    r.phase = "ready";
    delete r.checkpoint;
    delete r.checkpointPolicy;
    await save(r);
    lifecycle("reservation", "ready", { reservationId: r.id,
      ...(r.files && { connectionId: r.pool?.connectionId, profile: r.pool?.profile }) }, { since });
    return { ...r };
  }

  // Git status can hide modified files (e.g. skip-worktree). Use the same byte,
  // mode and recursive gitlink proofs for adoption, recovery and removal.
  async function verifyFilesRoot(r: Reservation) {
    if (!r.setupKey || !Array.isArray(r.submodules) || await exists(parked(r)) ||
        !await filesOwned(r, admin(r)) || (await readFile(join(admin(r), "HEAD"), "utf8")).trim() !== r.commit) {
      throw new Error("Unverified checkout ownership or detached base.");
    }
    await prepareGitProtection({ root: r.path, commonDir: r.commonDir, layout: "linked", admin: r.id });
    const checked = await verifyCheckout({ worktree: r.path, commit: r.commit, commonDir: r.commonDir, noPrograms: true });
    checkPreparedChildren(r.submodules, r.path, undefined, checked.gitlinks);
  }

  async function verifyFilesCheckout(r: Reservation) {
    await verifyFilesRoot(r);
    await checkPreparedSubmodules(r, r.submodules!, true, { parallel: true, verifyFiles: true });
    if (!await untouched(r) || !await filesOwned(r, admin(r))) throw new Error("The checkout changed.");
  }

  async function retain(r: Reservation) {
    r.phase = "retained";
    await save(r).catch(() => undefined);
    lifecycle("cleanup", "retained", { reservationId: r.id });
  }

  // With the sole publisher quiesced on restart, either side of the admin
  // rename is recoverable. Older receipts can still say ready after the move.
  async function recoverFiles(r: Reservation, startup = false) {
    try {
      if (await exists(parked(r))) {
        if (!await parkedOwned(r)) return retain(r);
        if (r.phase === "ready") return;
      } else {
        if (!await filesOwned(r, admin(r))) return retain(r);
        if (await git(r.path, "symbolic-ref", "-q", "HEAD").catch(() => "")) {
          r.phase = "claimed";
          r.claimedAt = Date.now();
          await save(r);
          return;
        }
        // A persisted claim may have been interrupted during verification.
        // On startup replace a proven clean detached copy through normal refill.
        if (startup && r.phase === "claiming") return retire(r);
        await verifyFilesCheckout(r);
        await rename(admin(r), parked(r));
      }
      r.phase = "ready";
      await save(r);
    } catch {
      await retain(r);
    }
  }

  // Removes an unclaimed checkout only while it is still exactly what was prepared.
  async function retire(r: Reservation) {
    // A claimed record is kept while its workspace still waits on, or failed, its base update.
    if (r.phase === "claimed") return r.pending ? undefined : drop(r);
    // One retirement at a time, and claims skip a reservation being retired.
    if (r.phase === "retiring" || (r.files && r.phase === "retained")) return;
    const preparing = r.phase === "preparing";
    if (r.files && r.phase === "ready" && !await takeParked(r)) {
      // Another owner may already have claimed it. Leave their journal intact.
      r.phase = "retained";
      return;
    }
    r.phase = "retiring";
    const since = performance.now();
    readyUntil.delete(r.id);
    try {
      if (!await exists(r.path)) {
        if (r.files) {
          // A failure before worktree add leaves only our intent. Never prune
          // an orphaned admin directory on the strength of a missing path.
          if (preparing && !await exists(parked(r)) && !await exists(admin(r))) return drop(r);
          return retain(r);
        }
        await rm(parked(r), { recursive: true, force: true });
        // Remove only this reservation's own metadata, never a repository-wide prune.
        const pointer = await readFile(join(admin(r), "gitdir"), "utf8").catch(() => "");
        if (pointer.trim() === join(r.path, ".git")) await rm(admin(r), { recursive: true, force: true });
        await drop(r);
        lifecycle("cleanup", "removed", { reservationId: r.id }, { since });
        return;
      }
      if (r.files && await exists(parked(r)) && !await takeParked(r)) return retain(r);
      if (await owned(r) && await unpark(r) && await untouched(r)) {
        if (r.files) await verifyFilesCheckout(r);
        if (r.submodules?.length) {
          if (!r.setupKey) throw new Error("The submodule preparation did not finish.");
          if (!r.files) await checkPreparedSubmodules(r, r.submodules);
          await removePreparedSubmodules(r, r.submodules);
        }
        await runSafeGit(r.repo, ["worktree", "remove", ...(r.submodules?.length ? ["--force"] : []), r.path],
          { timeoutMs: 10 * 60_000, noPrograms: Boolean(r.setupKey) });
        await drop(r);
        lifecycle("cleanup", "removed", { reservationId: r.id }, { since });
        return;
      }
    } catch {
      // Keep anything whose state is uncertain.
    }
    await retain(r);
  }

  // Parked admin directories without a record (a crash before the record was saved, or a lost record):
  // restore and remove them only if their checkout is still in this store's layout and untouched.
  async function sweepOrphans(commonDir: string, repo: string) {
    const names = await readdir(join(commonDir, parkDirectory)).catch(() => [] as string[]);
    for (const name of names) {
      if (!id.test(name) || reservations.has(name)) continue;
      try {
        const pointer = (await readFile(join(commonDir, parkDirectory, name, "gitdir"), "utf8")).trim();
        const path = join(worktreesBase, projectHash(dirname(commonDir)), name);
        if (pointer !== join(path, ".git")) continue;
        const commit = await git(commonDir, "--git-dir", join(commonDir, parkDirectory, name), "rev-parse", "HEAD").catch(() => "");
        const orphan: Reservation = {
          id: name, projectId: "", repo, commonDir, ref: "", commit, path, pool: null, phase: "ready", created: 0,
        };
        reservations.set(name, orphan);
        await retire(orphan);
      } catch {
        // Leave anything unexpected in place.
      }
    }
  }

  // v0.6 kept one record per checkout under <PASEO_HOME>/.prepared-worktree-<hash>/: ready.json,
  // retired-<branch>.json and failed-<branch>.json for unclaimed checkouts, claimed-<key>.json once
  // a workspace adopted one (its branch was never renamed).
  async function legacyRecords(stateRoot: string) {
    const claimed = new Set<string>();
    const unclaimed = new Set<string>();
    for (const directory of await readdir(stateRoot).catch(() => [] as string[])) {
      if (!directory.startsWith(".prepared-worktree-")) continue;
      for (const name of await readdir(join(stateRoot, directory)).catch(() => [] as string[])) {
        if (!name.endsWith(".json")) continue;
        const branch = await readFile(join(stateRoot, directory, name), "utf8")
          .then((text) => (JSON.parse(text) as { branch?: unknown }).branch, () => undefined);
        if (typeof branch !== "string" || !legacyName.test(branch)) continue;
        (name.startsWith("claimed-") ? claimed : unclaimed).add(branch);
      }
    }
    return { claimed, unclaimed };
  }

  // Checkouts prepared by v0.6.x (`<worktrees>/<project>/paseo-prepared-<uuid>` on a branch of the
  // same name). A claimed one became its workspace's directory, so the name alone proves nothing.
  // Remove one only with positive evidence it was never claimed (a v0.6 unclaimed record and no
  // claim receipt), when no workspace uses it, it is still on its own branch, it has no changes,
  // its ignored files are only dependency or build output, and its commit is on a remote branch.
  async function sweepLegacy(repo: string, workspaceDirectories: readonly string[], stateRoots: readonly string[]) {
    const result = { removed: [] as string[], kept: [] as { path: string; reason: string }[] };
    const records = { claimed: new Set<string>(), unclaimed: new Set<string>() };
    for (const root of new Set(stateRoots)) {
      const found = await legacyRecords(root);
      for (const branch of found.claimed) records.claimed.add(branch);
      for (const branch of found.unclaimed) records.unclaimed.add(branch);
    }
    const used = new Set<string>();
    for (const directory of workspaceDirectories) {
      used.add(directory);
      used.add(await realpath(directory).catch(() => directory));
    }
    const commonDir = await realpath(await git(repo, "rev-parse", "--path-format=absolute", "--git-common-dir"));
    const projectDirectory = join(worktreesBase, projectHash(dirname(commonDir)));
    const names = (await readdir(projectDirectory).catch(() => [] as string[])).filter((name) => legacyName.test(name));
    const entries = new Map<string, { head: string; branch: string; locked: boolean }>();
    let current: { path: string; head: string; branch: string; locked: boolean } | undefined;
    for (const line of (await git(repo, "worktree", "list", "--porcelain")).split("\n")) {
      if (line.startsWith("worktree ")) {
        current = { path: line.slice(9), head: "", branch: "", locked: false };
        entries.set(current.path, current);
      } else if (current && line.startsWith("HEAD ")) current.head = line.slice(5);
      else if (current && line.startsWith("branch ")) current.branch = line.slice(7);
      else if (current && (line === "locked" || line.startsWith("locked "))) current.locked = true;
    }
    for (const name of names) {
      const path = join(projectDirectory, name);
      const keep = (reason: string) => result.kept.push({ path, reason });
      try {
        if ([...used].some((directory) => directory === path || directory.startsWith(path + "/"))) {
          keep("used by a workspace");
          continue;
        }
        if (records.claimed.has(name)) { keep("claimed by a v0.6 workspace"); continue; }
        if (!records.unclaimed.has(name)) { keep("no v0.6 record shows it was never claimed"); continue; }
        if (await realpath(path) !== path) { keep("not a plain directory"); continue; }
        const entry = entries.get(path);
        if (!entry) { keep("not a registered Git worktree"); continue; }
        if (entry.locked) { keep("locked worktree"); continue; }
        if (entry.branch !== `refs/heads/${name}`) { keep("not on its own prepared branch"); continue; }
        if (await git(path, "status", "--porcelain", "--untracked-files=all") !== "") { keep("has changes"); continue; }
        const ignored = (await git(path, "status", "--porcelain", "--ignored=matching", "--untracked-files=all"))
          .split("\n").filter((line) => line.startsWith("!! ")).map((line) => line.slice(3));
        if (ignored.some((file) => !disposable.test(file))) { keep("has ignored files other than dependencies or build output"); continue; }
        if (!await git(repo, "branch", "-r", "--contains", entry.head)) { keep("has commits on no remote branch"); continue; }
        await git(repo, "worktree", "remove", "--force", path);
        await git(repo, "branch", "-D", name);
        result.removed.push(path);
      } catch {
        keep("could not be checked");
      }
    }
    // Metadata of prepared checkouts whose directory is gone; never a repository-wide prune.
    for (const entry of await readdir(join(commonDir, "worktrees")).catch(() => [] as string[])) {
      const metadata = join(commonDir, "worktrees", entry);
      const pointer = (await readFile(join(metadata, "gitdir"), "utf8").catch(() => "")).trim();
      const checkout = dirname(pointer);
      if (dirname(checkout) !== projectDirectory || basename(pointer) !== ".git") continue;
      const leaf = basename(checkout);
      if (!legacyName.test(leaf) && !(id.test(leaf) && !reservations.has(leaf))) continue;
      if (await exists(checkout) || await exists(join(metadata, "locked"))) continue;
      await rm(metadata, { recursive: true, force: true });
    }
    return result;
  }

  async function configUnchanged(r: Reservation, target: string) {
    return git(r.repo, "diff", "--quiet", r.commit, target, "--", "paseo.json", ".paseo").then(() => true, () => false);
  }

  function startUpdate(r: Reservation) {
    const run: Promise<void> = locked(r.id, () => completeUpdate(r)).catch(() => undefined)
      .finally(() => { if (updates.get(r.id) === run) updates.delete(r.id); });
    updates.set(r.id, run);
    return run;
  }

  // Moves a claimed workspace's branch from the reserved commit to its base. Nothing has run in the
  // workspace yet (every launch waits for this), so the tree must still be exactly the reserved
  // commit: a change made meanwhile through Paseo (an edit or a commit) fails the update instead
  // of being moved or overwritten.
  async function completeUpdate(r: Reservation) {
    const pending = r.pending;
    if (!pending || r.pendingError) return;
    const since = performance.now();
    lifecycle("checkout", "start", { reservationId: r.id });
    if (options.updateDelayMs) await new Promise((resolve) => setTimeout(resolve, options.updateDelayMs));
    let reason = "";
    // Transient failures (a lock held by Paseo's own Git) are retried with backoff, about 4 s in all,
    // so a launch waiting at the gate sees the real error rather than a timeout.
    const attempts = 5;
    for (let attempt = 0; attempt < attempts; attempt++) {
      reason = "";
      try {
        const branch = await git(r.path, "symbolic-ref", "--short", "-q", "HEAD").catch(() => "");
        const head = await git(r.path, "rev-parse", "HEAD");
        if (head === pending.target && branch === pending.branch) break;
        if (branch !== pending.branch || head !== r.commit) {
          reason = "its branch changed before it reached its base";
          throw new WorkspaceNotReady(reason);
        }
        if (await git(r.path, "status", "--porcelain", "--untracked-files=all") !== "") {
          reason = "files were changed in it before it reached its base";
          throw new WorkspaceNotReady(reason);
        }
        await git(r.path, "reset", "--keep", "--quiet", pending.target);
        if (await git(r.path, "rev-parse", "HEAD") !== pending.target) throw new Error("The branch did not move.");
        reason = "";
        break;
      } catch (error) {
        if (error instanceof WorkspaceNotReady) break;
        reason = error instanceof Error ? error.message.split("\n")[0]! : String(error);
        if (attempt < attempts - 1) await new Promise((resolve) => setTimeout(resolve, 250 * 2 ** attempt));
      }
    }
    if (reason) {
      r.pendingError = reason;
    } else {
      r.commit = pending.target;
      delete r.pending;
    }
    await save(r).catch(() => undefined);
    lifecycle("checkout", reason ? "failed" : "ready", { reservationId: r.id }, { since });
  }

  async function measureAdoption<T>(reservationId: string, step: AdoptionStep, operation: () => Promise<T>) {
    const since = performance.now();
    try {
      const result = await operation();
      lifecycle("checkout-adoption", "ready", { reservationId }, { since, step });
      return result;
    } catch (error) {
      lifecycle("checkout-adoption", "failed", { reservationId }, { since, step });
      throw error;
    }
  }

  // One claim attempt. Returns the adopted path, "fallback" when Paseo should check out normally
  // while the reservation and its warm pod are kept, or undefined to try the next candidate.
  async function claimOne(
    r: Reservation, request: PluginWorktreeCreateInput & { kind: "branch-off" }, prefer?: PoolKey | null, signal?: AbortSignal,
  ) {
    signal?.throwIfAborted();
    if (r.phase !== "ready" || !reservations.has(r.id)) return;
    if (r.files && (!r.setupKey || !r.submodules || !options.warmSetup || !await parkedOwned(r))) return;
    if (r.pool && options.warmSetup) {
      const policyMatches = await measureAdoption(r.id, "policy", async () => {
        if (!await currentWarmSetup(r)) throw new Error("The verified warm setup changed.");
        return true;
      }).catch(() => false);
      signal?.throwIfAborted();
      if (!policyMatches) {
        readyUntil.delete(r.id);
        return;
      }
      if (JSON.stringify(r.pool) !== JSON.stringify(prefer) || (!r.files && (readyUntil.get(r.id) ?? 0) <= Date.now())) return;
    }
    const now = Date.now();
    const holdUntil = r.pool && JSON.stringify(r.pool) === JSON.stringify(prefer) &&
      (readyUntil.get(r.id) ?? 0) > now ? now + claimHoldMs : undefined;
    readyUntil.delete(r.id);
    if (r.files && !await parkedOwned(r)) return;
    r.phase = "claiming";
    r.claimHoldUntil = holdUntil;
    let verified = false;
    let opened = false;
    try {
      await measureAdoption(r.id, "root-checkout", async () => {
        // The journal must describe the handoff before Git can see the worktree.
        await save(r);
        if (r.files) {
          opened = await takeParked(r);
          if (!opened) throw new Error("Reservation no longer parked.");
          await verifyFilesRoot(r);
        }
        if (!await owned(r) || !await unpark(r) || !await untouched(r)) throw new Error("Reservation changed.");
      });
      const modules = r.submodules;
      if (modules) {
        const remaining = holdUntil === undefined ? undefined : holdUntil - Date.now();
        if (remaining !== undefined && remaining <= 0) throw new Error("The warm claim hold expired.");
        const holdSignal = remaining === undefined ? undefined : AbortSignal.timeout(remaining);
        const verification = {
          parallel: true,
          verifyFiles: Boolean(r.files),
          signal: signal && holdSignal ? AbortSignal.any([signal, holdSignal]) : signal ?? holdSignal,
        };
        await measureAdoption(r.id, "submodule-checkouts", () => checkPreparedSubmodules(r, modules, true, verification));
        await measureAdoption(r.id, "submodule-origins", () => checkWarmSubmoduleOrigins(r, modules, verification));
      }
      verified = true;
      signal?.throwIfAborted();
      const parallel = await measureAdoption(r.id, "base", async () => {
        // Recheck the live grant, settings and trust after potentially slow module checks.
        if (r.files && !await currentWarmSetup(r)) throw new Error("The files-only policy changed.");
        // Paseo fetches the base just before creating the worktree.
        const target = await resolveCommit(r.repo, r.ref);
        if (r.pool && target !== r.commit && (r.setupKey || await options.warmSetup?.({ ...r, commit: target }))) {
          if (!r.files) verified = false;
          throw new Error("The verified warm base changed.");
        }
        const moveInBackground = target !== r.commit && options.parallel !== false && await configUnchanged(r, target);
        if (target !== r.commit && !moveInBackground && !await moveTo(r, target, false)) {
          throw new Error("The base could not be updated in place.");
        }
        // Persist the gate before the branch exists so restart recovery cannot miss it.
        if (moveInBackground) {
          r.pending = { target, branch: request.branch };
          await save(r);
        }
        return moveInBackground;
      });
      try {
        await measureAdoption(r.id, "branch", async () => {
          const remaining = holdUntil === undefined ? 10 * 60_000 : holdUntil - Date.now();
          if (remaining <= 0) throw new Error("The warm claim hold expired.");
          signal?.throwIfAborted();
          await runSafeGit(r.path, ["switch", "--quiet", "--no-track", "-c", request.branch],
            { timeoutMs: remaining, noPrograms: Boolean(r.setupKey) });
        });
      } catch (error) {
        delete r.pending;
        throw error;
      }
      delete r.claimHoldUntil;
      r.phase = "claimed";
      r.claimedAt = Date.now();
      r.released = prefer !== undefined && JSON.stringify(prefer) !== JSON.stringify(r.pool);
      await save(r).catch(() => undefined);
      if (parallel) startUpdate(r);
      return { type: "created" as const, path: r.path };
    } catch {
      delete r.claimHoldUntil;
      if (r.files) {
        // A refusal never authorizes removal. Don't write through a lost rename.
        if (!opened) r.phase = "ready";
        else if (verified || signal?.aborted) await recoverFiles(r);
        else await retain(r);
        return "fallback" as const;
      }
      if (verified && (holdUntil === undefined || holdUntil > Date.now())) {
        // Keep the reservation (and its warm pod) when it is still untouched; Paseo checks out normally.
        try {
          if (!await git(r.path, "symbolic-ref", "-q", "HEAD").catch(() => "") && await untouched(r)) {
            await rename(admin(r), parked(r));
            r.phase = "ready";
            await save(r).catch(() => undefined);
            return "fallback" as const;
          }
        } catch {
          // Fall through to retirement, which keeps anything that changed.
        }
      }
      // We still own the open checkout. Retirement checks detached HEAD and cleanliness.
      r.phase = "ready";
      await retire(r);
    }
  }

  // A file receipt may be the only evidence of a retained checkout. Scan
  // the complete namespace before recovering even the first detached spare.
  // An unreadable binding blocks all file slots until a later complete scan.
  let inventoryPending: "all" | "files" | undefined;
  async function inventory(signal?: AbortSignal) {
    const ordinary: Reservation[] = [];
    let files: Reservation[] | undefined = [];
    // Ensure an empty first start is distinguishable from a failed listing.
    await mkdir(recordsDirectory, { recursive: true, mode: 0o700 });
    for (const name of await readdir(recordsDirectory)) {
      if (signal?.aborted) return;
      const key = name.slice(0, -5);
      const file = filesId.test(key);
      if (!name.endsWith(".json") || !(file ? files : inventoryPending === "all" && id.test(key))) continue;
      try {
        const r = JSON.parse(await readFile(join(recordsDirectory, name), "utf8")) as Reservation;
        if (r.id !== key || r.path !== join(worktreesBase, projectHash(dirname(r.commonDir)), key)) {
          if (file) files = undefined;
          continue;
        }
        if (!file) {
          if (r.files === undefined) ordinary.push(r);
          continue;
        }
        if (!r.pool?.connectionId || !r.pool.profile || !/^[0-9a-f]{64}$/.test(r.files ?? "") ||
            r.commonDir !== join(r.repo, ".git") || r.pending || r.phase === "refreshing") {
          files = undefined;
          continue;
        }
        if ((r.phase === "ready" || r.checkpoint) && (!r.setupKey || !Array.isArray(r.submodules))) r.phase = "retained";
        files?.push(r);
      } catch {
        if (file) files = undefined;
        else return;
      }
    }
    return { records: files ? ordinary.concat(files) : ordinary, complete: !!files };
  }

  return {
    list: () => [...reservations.values()].map((r) => ({ ...r })),

    setPodReady(id: string, ready: boolean) {
      if (ready && !filesId.test(id) && reservations.get(id)?.phase === "ready") readyUntil.set(id, Date.now() + readyLeaseMs);
      else readyUntil.delete(id);
    },

    refresh: (reservationId: string, surge = false, entry?: WorktreeSetupEntry) => {
      const r = reservations.get(reservationId);
      // A claim owns the checkout until verification finishes. Keep the planner
      // free to publish the existing standby instead of waiting behind that claim.
      return r && !locks.has(r.id) ? locked(r.id, () => refresh(r, surge, entry)) : Promise.resolve();
    },

    sweepLegacy: (repo: string, workspaceDirectories: readonly string[], stateRoots: readonly string[]) =>
      sweepLegacy(repo, workspaceDirectories, stateRoots),

    needsRecovery: () => inventoryPending,
    load(signal?: AbortSignal) {
      inventoryPending ??= "all";
      loading = (async () => {
      const snapshot = await inventory(signal).catch(() => undefined);
      if (!snapshot || signal?.aborted) return;
      for (const r of snapshot.records) {
        if (signal?.aborted) return;
        try {
          delete r.claimHoldUntil;
          reservations.set(r.id, r);
          if (r.commonDir === join(r.repo, ".git")) {
            knowRepository(r.repo, r.commonDir);
            knowRepository(r.path, r.commonDir);
          }
          if (r.files && (r.phase === "ready" || r.phase === "claiming")) {
            await recoverFiles(r, true);
            continue;
          }
          if (r.phase === "preparing" && !r.checkpoint) await retire(r);
          // A refresh interrupted by a crash: keep the checkout if it is on either commit, untouched.
          if (r.phase === "refreshing") {
            const target = r.target;
            r.phase = "ready";
            delete r.target;
            if (target && await parkedOwned(r).catch(() => false) && await untouched(r, true, target).catch(() => false)) {
              r.commit = target;
            }
            if (await parkedOwned(r).catch(() => false) && await untouched(r, true).catch(() => false)) await save(r);
            else await retire(r);
          }
          // A claim interrupted after the branch was created belongs to its workspace.
          if (r.phase === "claiming") {
            const branch = await git(r.path, "symbolic-ref", "-q", "HEAD").catch(() => "");
            if (branch) {
              r.phase = "claimed";
              r.claimedAt = Date.now();
              await save(r);
            } else {
              await retire(r);
            }
          }
        } catch {
          // Leave unreadable records and their checkouts alone.
        }
      }
      if (signal?.aborted) return;
      const firstPass = inventoryPending === "all";
      inventoryPending = snapshot.complete ? undefined : "files";
      if (!firstPass) return;
      for (const [commonDir, repo] of new Map([...reservations.values()].map((r) => [r.commonDir, r.repo]))) {
        await sweepOrphans(commonDir, repo);
      }
      // Resume background updates of claimed workspaces interrupted by a restart.
      for (const r of reservations.values()) {
        if (r.phase === "claimed" && r.pending && !r.pendingError) startUpdate(r);
      }
      })();
      return loading;
    },

    // Launch gate: waits until the workspace containing `cwd` reached its base, if it is a claimed
    // checkout still being moved. Throws instead of letting anything run on the old commit.
    async awaitReady(cwd: string, timeoutMs: number) {
      const deadline = Date.now() + timeoutMs;
      let timer: ReturnType<typeof setTimeout> | undefined;
      const expired = new Promise<"timeout">((resolve) => { timer = setTimeout(() => resolve("timeout"), timeoutMs); });
      try {
        // Records still loading after a restart: refuse rather than miss a pending update.
        if (await Promise.race([loading.then(() => "loaded" as const), expired]) === "timeout") {
          throw new CheckoutWaitTimeout("KubePools is still loading prepared workspaces. Retry in a moment.");
        }
        if (inventoryPending === "all") throw new WorkspaceNotReady("Could not read the checkout inventory. Retry in a moment.");
        const paths = await pathsOf(cwd);
        const r = [...reservations.values()].find((entry) => entry.phase === "claimed" && entry.pending && contains(entry, paths));
        if (!r) return;
        if (r.pendingError) {
          const target = r.pending!.target;
          const head = await git(r.path, "rev-parse", "HEAD").catch(() => "");
          const branch = await git(r.path, "symbolic-ref", "--short", "-q", "HEAD").catch(() => "");
          const untouched = head === r.commit && branch === r.pending!.branch &&
            await git(r.path, "status", "--porcelain", "--untracked-files=all").then((out) => out === "", () => false);
          if (head === target && branch === r.pending!.branch) {
            // Fixed by hand (or by a later success): the branch is on its base, so clear the failure.
            await locked(r.id, async () => {
              r.commit = target;
              delete r.pending;
              delete r.pendingError;
              await save(r).catch(() => undefined);
            });
            return;
          }
          if (untouched) {
            // Still exactly as claimed (the failure was transient, such as a held lock): try again.
            await locked(r.id, async () => { delete r.pendingError; });
            lifecycle("checkout", "retry", { reservationId: r.id });
          } else {
            throw new WorkspaceNotReady(`This workspace could not be moved to its base commit (${r.pendingError}). ` +
              `Move its branch with git reset --keep ${target} (or recreate the workspace), then retry.`);
          }
        }
        const run = updates.get(r.id) ?? startUpdate(r);
        if (await Promise.race([run.then(() => "done" as const), expired]) === "timeout" || Date.now() > deadline) {
          throw new CheckoutWaitTimeout("KubePools is still moving this workspace to its base commit. Retry in a moment.");
        }
        if (r.pendingError) {
          throw new WorkspaceNotReady(`This workspace could not be moved to its base commit (${r.pendingError}). ` +
            `Move its branch with git reset --keep ${r.pending!.target} (or recreate the workspace), then retry.`);
        }
      } finally {
        clearTimeout(timer);
      }
    },

    // Resolves once the workspace containing `cwd` is no longer moving to its base (at once for cold
    // workspaces and synchronous moves), without a cap; rejects with the move's failure. Daemon-side
    // worktree setup waits for it, since it must run on the final checkout.
    async whenMoved(cwd: string) {
      await loading;
      if (inventoryPending === "all") throw new WorkspaceNotReady("Could not read the checkout inventory. Retry in a moment.");
      const paths = await pathsOf(cwd);
      const r = [...reservations.values()].find((entry) => entry.phase === "claimed" && entry.pending && contains(entry, paths));
      if (!r) return;
      if (!r.pendingError) await (updates.get(r.id) ?? startUpdate(r));
      if (r.pendingError) throw new Error(`This workspace could not be moved to its base commit (${r.pendingError}).`);
    },

    async reservationFor(cwd: string) {
      const paths = await pathsOf(cwd);
      return [...reservations.values()].find((r) => r.phase === "claimed" && contains(r, paths))?.id;
    },

    // Observe the recorded checkout without starting a move or retry.
    async checkoutStatus(cwd: string) {
      await loading;
      const paths = await pathsOf(cwd);
      const entry = [...reservations.values()].find((r) => r.phase === "claimed" && r.pending && contains(r, paths));
      if (entry) return entry.pendingError ? "failed" as const : "moving" as const;
    },

    // True while the workspace containing `cwd` is a claimed checkout still being moved to its base.
    async pendingFor(cwd: string) {
      const paths = await pathsOf(cwd);
      return [...reservations.values()].some((entry) => entry.phase === "claimed" && entry.pending && !entry.pendingError &&
        contains(entry, paths));
    },

    // The workspace was archived: its record is no longer needed.
    forget: async (cwd: string) => {
      const paths = await pathsOf(cwd);
      for (const r of [...reservations.values()]) {
        if (r.phase === "claimed" && contains(r, paths)) {
          await locked(r.id, () => drop(r));
        }
      }
    },


    async prepare(projectId: string, repo: string, ref: string, pool: PoolKey | null, files?: string) {
      if (inventoryPending) await loading;
      if (inventoryPending === "all") return;
      if (files) {
        if (inventoryPending || !pool || !/^[0-9a-f]{64}$/.test(files)) return;
      }
      if (await realpath(repo) !== repo) {
        console.error(`KubePools does not prepare checkouts for ${repo}: register the project by its real path (${await realpath(repo).catch(() => "unresolved")}).`);
        return;
      }
      if (await git(repo, "rev-parse", "--show-toplevel") !== repo) return;
      const commonDir = await realpath(await git(repo, "rev-parse", "--path-format=absolute", "--git-common-dir"));
      // Only a plain checkout whose .git directory is its own common directory.
      if (commonDir !== join(repo, ".git")) return;
      knowRepository(repo, commonDir);
      await sweepOrphans(commonDir, repo);
      const qualified = await qualifyBaseRef(repo, ref);
      if (!qualified) return;
      const checkpoint = [...reservations.values()].find((r) => r.repo === repo && r.ref === qualified &&
        r.files === files && r.projectId === projectId && r.phase === "preparing" && r.checkpoint && r.pool?.profile === pool?.profile &&
        r.pool?.connectionId === pool?.connectionId && !preparingIDs.has(r.id));
      if (checkpoint) {
        preparingIDs.add(checkpoint.id);
        try {
          if (!await parkedOwned(checkpoint) || !await untouched(checkpoint, true)) throw new Error("The warm checkpoint changed.");
          await verifyParkedCheckout(checkpoint, checkpoint.commit);
          await checkPreparedSubmodules(checkpoint, checkpoint.submodules ?? []);
          if (checkpoint.submodules?.length) {
            await checkWarmSubmoduleOrigins(checkpoint, checkpoint.submodules);
            for (const module of checkpoint.submodules) {
              await verifyCheckout({ worktree: module.checkout, commit: module.commit, noPrograms: true });
            }
          }
          return await publishPrepared(checkpoint, performance.now());
        } catch {
          lifecycle("reservation", "failed", { reservationId: checkpoint.id }, { reason: "base-changed" });
          await retire(checkpoint);
          return;
        } finally {
          preparingIDs.delete(checkpoint.id);
        }
      }
      const commit = await resolveCommit(repo, qualified);
      const projectDirectory = join(worktreesBase, projectHash(dirname(commonDir)));
      await mkdir(projectDirectory, { recursive: true, mode: 0o700 });
      if (await realpath(projectDirectory) !== projectDirectory) return;
      // Compare and reserve without an await in between, including concurrent refill requests.
      if (files && [...reservations.values()].some(r => r.files && r.phase !== "claimed" &&
          r.pool?.connectionId === pool?.connectionId && r.pool?.profile === pool?.profile)) return;
      const reservationId = (files ? "files-" : "") + randomBytes(16).toString("hex");
      const r: Reservation = {
        id: reservationId, projectId, repo, commonDir, ref: qualified, commit, pool, ...(files && { files }),
        path: join(projectDirectory, reservationId), phase: "preparing", created: Date.now(),
      };
      const since = performance.now();
      lifecycle("reservation", "start", { reservationId });
      reservations.set(r.id, r);
      preparingIDs.add(r.id);
      knowRepository(r.path, commonDir);
      let step: PreparationStep = "policy";
      try {
        const setup = pool ? await options.warmSetup?.(r) : undefined;
        if (files && !setup) throw new Error("Files-only preparation requires a verified setup.");
        step = "record";
        await save(r);
        if (setup) {
          r.setupKey = setup.key;
          step = "origin";
          await (options.verifyOrigin ?? verifyBaseOnOrigin)({ sourceCheckout: repo, commit,
            expectedOrigin: setup.origin, branches: setup.baseBranches });
          step = "source-git";
          await prepareGitProtection({ root: repo, commonDir, layout: "standalone" });
        }
        step = "worktree";
        await runSafeGit(repo, ["worktree", "add", "--detach", "--quiet", r.path, commit], { timeoutMs: 10 * 60_000, noPrograms: Boolean(setup) });
        if (!await owned(r)) throw new Error("Git chose another admin directory.");
        let gitlinks: Awaited<ReturnType<typeof verifyCheckout>>["gitlinks"] = [];
        if (setup) {
          step = "root-checkout";
          await prepareGitProtection({ root: r.path, commonDir, layout: "linked", admin: r.id });
          ({ gitlinks } = await verifyCheckout({ worktree: r.path, commit, commonDir, noPrograms: true }));
        }
        step = "park-metadata";
        await mkdir(join(commonDir, parkDirectory), { recursive: true, mode: 0o700 });
        await rename(admin(r), parked(r));
        if (setup) {
          step = "submodules";
          r.submodules = [];
          await prepareSubmodules(r, setup, gitlinks, r.submodules);
          step = "checkpoint";
          r.checkpoint = true;
          r.checkpointPolicy = { commit, key: setup.key };
          await save(r);
        }
        step = "publish";
        return await publishPrepared(r, since);
      } catch (error) {
        const identity = { reservationId, connectionId: pool?.connectionId, profile: pool?.profile };
        if (error instanceof UnsupportedCheckoutConversion) {
          lifecycle("reservation", "ineligible", identity, { since, step, reason: "checkout-conversion" });
        } else {
          lifecycle("reservation", "failed", identity, { since, step,
            reason: error instanceof UnapprovedSubmoduleDestination ? "submodule-destination-unapproved" : "other" });
        }
        await retire(r);
      } finally {
        preparingIDs.delete(r.id);
      }
    },

    // Worktree manager create: adopt a reserved checkout for this project and base in place.
    async claim(request: PluginWorktreeCreateInput, prefer?: PoolKey | null, signal?: AbortSignal, files?: string) {
      await loading;
      signal?.throwIfAborted();
      if (inventoryPending === "all" || files && inventoryPending || request.kind !== "branch-off" || request.untrusted || request.startPoint) return;
      // An invalid or existing branch is Paseo's to report; leave the reservations untouched.
      try {
        await git(request.sourceCheckout, "check-ref-format", "--branch", request.branch);
      } catch {
        return;
      }
      if (await git(request.sourceCheckout, "show-ref", "--verify", "--quiet", `refs/heads/${request.branch}`)
        .then(() => true, () => false)) return;
      const candidates = [...reservations.values()].filter((r) =>
        r.files === files && (!files || r.repo === request.repoRoot) &&
        (r.phase === "ready" || r.phase === "refreshing") && r.repo === request.sourceCheckout && r.ref === request.baseRef);
      const rank = (r: Reservation) => prefer === undefined ? 0 :
        JSON.stringify(r.pool) === JSON.stringify(prefer) ? 0 : r.pool === null ? 1 : 2;
      candidates.sort((a, b) => Number(!!b.files) - Number(!!a.files) || rank(a) - rank(b) || a.created - b.created);
      const since = performance.now();
      for (const candidate of candidates) {
        const queuedAt = performance.now();
        const result = await locked(candidate.id, () => {
          lifecycle("checkout-adoption", "ready", { reservationId: candidate.id }, { since: queuedAt, step: "lock" });
          return claimOne(candidate, request, prefer, signal);
        });
        // Once branch creation succeeds, finish the handoff so the host can track its checkout.
        if (typeof result !== "object") signal?.throwIfAborted();
        if (result === "fallback") {
          lifecycle("checkout", "miss", { reservationId: candidate.id }, { since, reason: "incompatible" });
          return;
        }
        if (result) {
          lifecycle("checkout", "hit", { reservationId: candidate.id }, { since });
          return result;
        }
      }
      signal?.throwIfAborted();
      lifecycle("checkout", "miss", {}, { since, reason: candidates.length ? "unavailable" : "empty" });
    },

    retire: async (reservationId: string) => {
      if (inventoryPending === "all" || inventoryPending && filesId.test(reservationId)) return;
      const r = reservations.get(reservationId);
      if (r) await locked(r.id, async () => {
        if (!preparingIDs.has(r.id) && r.phase !== "claiming") await retire(r);
      });
    },
  };
}

export type ReservationStore = ReturnType<typeof createReservationStore>;

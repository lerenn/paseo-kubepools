import { lifecycle } from "./lifecycle-log.js";
import { spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { mkdir, readFile, rename, rm, writeFile } from "node:fs/promises";
import { homedir } from "node:os";
import { dirname, isAbsolute, join } from "node:path";
import { runSafeGit } from "./safe-git.js";

// Daemon-side worktree setup: a command the user configured in the plugin's settings for a repository,
// such as `asdev worktree adopt`, run once in a new workspace's worktree before any workspace process runs
// there. It does on the daemon what a workspace can't: create submodule worktrees in the read-only
// .git/modules. It runs repository code on the daemon, with the daemon's own Git and credentials, like
// Paseo's setup on a local workspace. That is only safe while the worktree holds nothing but committed
// content: once any workspace process has run against it, setup never runs again automatically.
//
// The command comes only from the user's plugin settings, never from a backend or from committed files.

export type WorktreeSetupEntry = {
  repository: string;
  pools?: readonly string[];
  command: readonly string[];
  timeoutSeconds: number;
  baseBranches?: readonly string[];
};
export type SetupState = {
  state: "pending" | "done" | "failed";
  startedAt: string;
  finishedAt?: string;
  message?: string;
  // A workspace process has run against the worktree: its content is no longer only committed content.
  touched?: boolean;
  // The command succeeded (or was unnecessary); only workspace provisioning remains.
  provisioning?: boolean;
  // How long terminals, commands and Claude wait for it in the launcher.
  timeoutSeconds?: number;
  // No setup applied after all; recorded only to release a launch that started waiting before that was known.
  skipped?: boolean;
};

// "github.com/org/repo" from https, ssh and scp-style Git URLs.
export function repositorySlug(url: string): string | undefined {
  const trimmed = url.trim().replace(/\.git$/, "").replace(/\/+$/, "");
  const scp = /^[^@/\s]+@([^:/\s]+):(.+)$/.exec(trimmed);
  if (scp) return `${scp[1]!.toLowerCase()}/${scp[2]}`;
  try {
    const parsed = new URL(trimmed);
    if (!["https:", "http:", "ssh:", "git:"].includes(parsed.protocol)) return undefined;
    return `${parsed.hostname.toLowerCase()}${parsed.pathname}`.replace(/\/+$/, "");
  } catch {
    return undefined;
  }
}

// The configured setup for a repository and pool, matched on the source checkout's origin (from its
// Git config, which workspaces can't write) or on the checkout path itself.
export async function setupFor(entries: readonly WorktreeSetupEntry[], { sourceCheckout, pool }:
  { sourceCheckout: string; pool: string }): Promise<WorktreeSetupEntry | undefined> {
  if (!entries.length) return undefined;
  const origin = await runSafeGit(sourceCheckout, ["config", "--get", "remote.origin.url"], { timeoutMs: 10_000 }).catch(() => "");
  const slug = origin ? repositorySlug(origin) : undefined;
  return entries.find((entry) => (entry.pools === undefined || entry.pools.includes(pool)) &&
    (isAbsolute(entry.repository) ? entry.repository === sourceCheckout
      : slug !== undefined && repositorySlug(`https://${entry.repository}`) === slug));
}

export function setupStateFile(workspaceId: string, home = homedir()) {
  return join(home, ".paseo-sandbox", "worktree-setup", `${createHash("sha256").update(workspaceId).digest("hex")}.json`);
}

export async function readSetupState(file: string): Promise<SetupState | undefined> {
  try { return JSON.parse(await readFile(file, "utf8")) as SetupState; } catch { return undefined; }
}

export async function writeSetupState(file: string, state: SetupState) {
  await mkdir(dirname(file), { recursive: true, mode: 0o700 });
  await writeFile(`${file}.tmp`, JSON.stringify(state), { mode: 0o600 });
  await rename(`${file}.tmp`, file);
}

export async function markTouched(file: string) {
  const current = await readSetupState(file);
  if (current && !current.touched) await writeSetupState(file, { ...current, touched: true });
}

export const forgetSetup = (file: string) => rm(file, { force: true });

// The last lines of the command's error output, with values that look like credentials masked.
export function errorTail(stderr: string, lines = 20) {
  return stderr.split("\n").map((line) => line.trimEnd()).filter(Boolean).slice(-lines)
    .map((line) => line.replace(/((?:token|password|passwd|secret|authorization|api[_-]?key)\s*[=:]\s*)\S+/gi, "$1***")
      .replace(/(https?:\/\/)[^/@\s]+@/g, "$1***@"))
    .join("\n");
}

const running = new Map<string, Promise<SetupState>>();

async function executeSetup({ file, worktree, sourceCheckout, entry, before, signal }: {
  file: string;
  worktree: string;
  sourceCheckout: string;
  entry: WorktreeSetupEntry;
  before?: () => Promise<void>;
  signal?: AbortSignal;
}): Promise<SetupState> {
  const startedAt = new Date().toISOString();
  const timeoutSeconds = entry.timeoutSeconds;
  await writeSetupState(file, { state: "pending", startedAt, timeoutSeconds });
  const refused = before && await before().then(() => undefined, (error: unknown) =>
    `${error instanceof Error ? error.message : "Workspace setup could not verify the worktree."} Retry from KubePools → Workspaces.`);
  return refused !== undefined
    ? { state: "failed" as const, startedAt, timeoutSeconds, finishedAt: new Date().toISOString(), message: refused }
    : await new Promise<SetupState>((resolve) => {
    const [executable, ...args] = entry.command;
    const child = spawn(executable!, args, {
      cwd: worktree, detached: true, stdio: ["ignore", "ignore", "pipe"],
      // Its Git ignores replace refs workspaces could have written, and never fetches
      // objects lazily from a promisor remote a repository names.
      env: { ...process.env, PASEO_SOURCE_CHECKOUT_PATH: sourceCheckout, PASEO_WORKTREE_PATH: worktree,
        GIT_NO_REPLACE_OBJECTS: "1", GIT_NO_LAZY_FETCH: "1" },
    });
    let stderr = "";
    child.stderr.on("data", (chunk) => { stderr = (stderr + chunk).slice(-64 * 1024); });
    let timedOut = false;
    const kill = () => { try { process.kill(-child.pid!, "SIGKILL"); } catch { /* already gone */ } };
    const timer = setTimeout(() => {
      timedOut = true;
      kill();
    }, entry.timeoutSeconds * 1000);
    signal?.addEventListener("abort", kill, { once: true });
    if (signal?.aborted) kill();
    const finish = (message?: string) => {
      clearTimeout(timer);
      signal?.removeEventListener("abort", kill);
      resolve({ state: message === undefined ? "done" : "failed", startedAt, timeoutSeconds, finishedAt: new Date().toISOString(),
        ...(message !== undefined && { message }) });
    };
    child.on("error", (error) => finish(`Workspace setup could not start ${executable}: ${error.message}`));
    child.on("close", (code, signal) => {
      if (code === 0 && !timedOut) return finish();
      const tail = errorTail(stderr);
      finish(`${timedOut ? `Workspace setup timed out after ${entry.timeoutSeconds} s` : `Workspace setup failed (${signal ?? `exit ${code}`})`}` +
        `${tail ? `:\n${tail}` : "."} Fix it, then retry from KubePools → Workspaces.`);
    });
  });
}

// Runs the setup once for a workspace, or returns its recorded or in-flight result. A failure stays
// failed until `retry`; a workspace any workspace process has touched is never set up automatically.
export function runWorktreeSetup(
  { workspaceId, worktree, sourceCheckout, entry, retry = false, home = homedir(), before, after, signal }:
  { workspaceId: string; worktree: string; sourceCheckout: string; entry: WorktreeSetupEntry; retry?: boolean; home?: string;
    // Runs before the command (verifying the worktree's base and content); a failure fails setup.
    before?: () => Promise<void>;
    // Runs after the command succeeded, before setup is recorded done (and launches proceed).
    after?: () => Promise<void>;
    // The workspace was archived: stop the command and record nothing more.
    signal?: AbortSignal },
): Promise<SetupState> {
  const file = setupStateFile(workspaceId, home);
  const inFlight = running.get(file);
  if (inFlight) return inFlight;
  const run = (async (): Promise<SetupState> => {
    const recorded = await readSetupState(file);
    if (recorded?.state === "done") return recorded;
    if (recorded?.state === "failed" && !retry) return recorded;
    if (recorded?.touched) {
      const state: SetupState = { ...recorded, state: "failed", finishedAt: new Date().toISOString(),
        message: "Workspace setup did not finish before a workspace used this worktree, so it can't run again automatically. " +
          "Run it on the daemon yourself, or create a new workspace." };
      await writeSetupState(file, state);
      return state;
    }
    const identity = { workspaceId };
    const since = performance.now();
    const result = recorded?.provisioning
      ? { ...recorded, state: "done" as const, message: undefined }
      : await (async () => {
        lifecycle("setup", "start", identity);
        try {
          const result = await executeSetup({ file, worktree, sourceCheckout, entry, before, signal });
          const outcome = result.state === "done" ? "ready" : result.message?.startsWith("Workspace setup timed out") ? "timeout" : "failed";
          lifecycle("setup", outcome, identity, { since });
          return result;
        } catch (error) {
          lifecycle("setup", "failed", identity, { since });
          throw error;
        }
      })();
    if (signal?.aborted) return result;
    let outcome = result;
    if (result.state === "done" && after) {
      await writeSetupState(file, { ...result, state: "pending", provisioning: true });
      try {
        await after();
        outcome = { ...result, provisioning: undefined, finishedAt: new Date().toISOString() };
      } catch {
        outcome = { ...result, state: "failed", provisioning: true, finishedAt: new Date().toISOString(),
          message: "Worktree setup finished, but the workspace could not start. Retry from KubePools → Workspaces." };
      }
    }
    if (signal?.aborted) return outcome;
    // A launch may have marked the worktree touched meanwhile; keep that.
    const latest = await readSetupState(file);
    const state = latest?.touched ? { ...outcome, touched: true } : outcome;
    await writeSetupState(file, state);
    return state;
  })();
  running.set(file, run);
  void run.finally(() => running.delete(file)).catch(() => undefined);
  return run;
}

// After a daemon restart, a workspace whose setup was in flight has no process any more: fail it closed.
export async function settleInterrupted(file: string) {
  const recorded = await readSetupState(file);
  if (recorded?.state === "pending" && !running.has(file)) {
    await writeSetupState(file, { ...recorded, state: "failed", finishedAt: new Date().toISOString(),
      message: "Workspace setup was interrupted (the daemon restarted). Retry it from KubePools → Workspaces." });
  }
}

export type SetupJob = { worktree: string; sourceCheckout: string; entry: WorktreeSetupEntry; before?: () => Promise<void> };
// Launchers of agents whose provider gives up on a slow start by itself (Codex: 3 attempts of 30 s)
// wait less, so the user sees why instead of the provider's timeout.
export const shortWaitSeconds = 25;

// The launcher waits for setup, then for the workspace started after it (up to 5 minutes).
const startAllowanceSeconds = 330;

type Scheduled = {
  // Known once the checkout is in place: whether setup applies ("setup"), doesn't ("none"), or couldn't be told ("failed").
  decision?: "setup" | "none" | "failed";
  decided: Promise<void>;
  run: Promise<SetupState | undefined>;
  // A launch started waiting before the decision; with no setup, its workspace must still be started.
  handedOut: boolean;
  controller: AbortController;
};

// Schedules setup for new workspaces and holds launches until it is done.
//
// Paseo sends workspace.create.after before it returns the new workspace, over the same ordered channel
// as later launch hooks, and calls the handler without awaiting anything first; `schedule` registers the
// workspace synchronously. So a launch of a new workspace always finds it scheduled or recorded.
export function createSetupGate({ home = homedir() }: { home?: string } = {}) {
  const scheduled = new Map<string, Scheduled>();
  const sleep = (ms: number) => new Promise<undefined>((resolve) => setTimeout(() => resolve(undefined), Math.max(0, ms)));
  function track(workspaceId: string, entry: Scheduled) {
    scheduled.set(workspaceId, entry);
    void entry.run.catch(() => undefined).finally(() => { if (scheduled.get(workspaceId) === entry) scheduled.delete(workspaceId); });
    return entry.run;
  }
  const failure = (message: string): SetupState =>
    ({ state: "failed", startedAt: new Date().toISOString(), finishedAt: new Date().toISOString(), message });
  return {
    stateFile: (workspaceId: string) => setupStateFile(workspaceId, home),
    // A new workspace: once `ready` (its checkout is in place) resolves, `determine` finds its configured
    // setup, if any, which then runs, followed by `after`. Not awaited by the hook.
    schedule(workspaceId: string, determine: () => Promise<SetupJob | undefined>, ready: () => Promise<void>, after?: () => Promise<void>) {
      const existing = scheduled.get(workspaceId);
      if (existing) return existing.run;
      const file = setupStateFile(workspaceId, home);
      let markDecided!: () => void;
      const entry: Scheduled = { decided: new Promise<void>((resolve) => { markDecided = resolve; }), handedOut: false,
        controller: new AbortController(), run: Promise.resolve(undefined) };
      const decide = (decision: Scheduled["decision"]) => { entry.decision = decision; markDecided(); };
      const { signal } = entry.controller;
      entry.run = (async () => {
        try {
          await ready();
        } catch {
          const state = failure("The checkout could not reach its base. Retry setup after the checkout is available.");
          if (!signal.aborted) await writeSetupState(file, state);
          decide("failed");
          return state;
        }
        let job: SetupJob | undefined;
        try {
          job = await determine();
        } catch (error) {
          const state = failure("KubePools could not tell whether this workspace needs its worktree setup: " +
            `${error instanceof Error ? error.message : "unknown error"}. Retry from KubePools → Workspaces.`);
          if (!signal.aborted) await writeSetupState(file, state);
          decide("failed");
          return state;
        }
        if (signal.aborted) { decide("none"); return undefined; }
        if (!job) {
          decide("none");
          if (!entry.handedOut) return undefined;
          // A launch is waiting in its launcher for a workspace this would have started after setup.
          const startedAt = new Date().toISOString();
          await writeSetupState(file, { state: "pending", startedAt, skipped: true, provisioning: true });
          let state: SetupState = { state: "done", startedAt, finishedAt: new Date().toISOString(), skipped: true };
          try { await after?.(); } catch {
            state = { ...failure("The workspace could not start. Launch again."), skipped: true, provisioning: true };
          }
          if (!signal.aborted) await writeSetupState(file, state);
          return state;
        }
        await writeSetupState(file, { state: "pending", startedAt: new Date().toISOString(), timeoutSeconds: job.entry.timeoutSeconds });
        decide("setup");
        return runWorktreeSetup({ workspaceId, home, ...job, ...(after && { after }), signal });
      })();
      return track(workspaceId, entry);
    },
    retry(workspaceId: string, job: SetupJob, after?: () => Promise<void>) {
      const existing = scheduled.get(workspaceId);
      if (existing) return existing.run;
      const controller = new AbortController();
      return track(workspaceId, { decision: "setup", decided: Promise.resolve(), handedOut: false, controller,
        run: runWorktreeSetup({ workspaceId, home, retry: true, ...job, ...(after && { after }), signal: controller.signal }) });
    },
    // The workspace was archived: stop its setup and drop the record.
    forget(workspaceId: string) {
      scheduled.get(workspaceId)?.controller.abort();
      scheduled.delete(workspaceId);
      return forgetSetup(setupStateFile(workspaceId, home));
    },
    status: async (workspaceId: string) => {
      const file = setupStateFile(workspaceId, home);
      const state = await readSetupState(file);
      if (state?.state === "pending" && !scheduled.has(workspaceId) && !running.has(file)) {
        return { ...state, state: "failed" as const };
      }
      return state?.skipped && state.state === "done" ? undefined : state;
    },
    // Before a launch: nothing to wait for (undefined), a failure (throws), or the launcher options to
    // wait for a setup still running after `budgetMs`.
    async check(workspaceId: string, { budgetMs, waitSeconds }: { budgetMs: number; waitSeconds?: number }) {
      const deadline = Date.now() + budgetMs;
      const file = setupStateFile(workspaceId, home);
      const entry = scheduled.get(workspaceId);
      const wait = (state?: SetupState) =>
        ({ stateFile: file, timeoutSeconds: waitSeconds ?? (state?.timeoutSeconds ?? 600) + startAllowanceSeconds });
      let state = await readSetupState(file);
      // No record and nothing scheduled: a workspace without setup, or one from before setup existed.
      if (!state && !entry) return undefined;
      if (!state && entry) {
        await Promise.race([entry.decided, sleep(deadline - Date.now())]);
        if (entry.decision === undefined) {
          // Still undecided: the launcher waits for the record this guarantees.
          entry.handedOut = true;
          return wait();
        }
        if (entry.decision === "none") return undefined;
        state = await readSetupState(file);
      }
      if (state?.state === "pending") {
        if (!entry) {
          await settleInterrupted(file);
          state = await readSetupState(file);
        } else {
          state = await Promise.race([entry.run, sleep(deadline - Date.now())]) ?? await readSetupState(file);
        }
      }
      if (!state || state.state === "pending") return wait(state);
      if (state.state === "failed") throw new Error(state.provisioning
        ? "Workspace provisioning failed. Retry from KubePools → Workspaces."
        : "Workspace setup failed. Retry from KubePools → Workspaces.");
      return undefined;
    },
  };
}
export type SetupGate = ReturnType<typeof createSetupGate>;

import { mkdir, readFile, rename, writeFile } from "node:fs/promises";
import { dirname } from "node:path";
import { localGitConfig, runSafeGit } from "./safe-git.js";

// Keeps the base refs of reserved checkouts current, so the checkout a workspace claims is
// already on the latest base and the claim-time update is usually a no-op.
//
// Only a remote-tracking base (refs/remotes/<remote>/<branch>) is fetched, with an explicit
// one-ref refspec, so nothing else in the repository changes: no local branch, no tag, no other
// remote ref, no FETCH_HEAD and no worktree. The daemon user's own Git configuration and
// credential helpers are used; nothing interactive can prompt. Failures back off and are never
// fatal; the reserved checkout is then moved by the planner's locked, parked refresh.


export type FetchTarget = { repo: string; ref: string };
type RunGit = (repo: string, args: string[], timeoutMs: number, allowProtocols?: readonly string[]) => Promise<string>;

// Hardened against configuration a workspace may have planted in the repository (see safe-git.ts).
const runGit: RunGit = (repo, args, timeoutMs, allowProtocols) =>
  runSafeGit(repo, args, { timeoutMs, maxBuffer: 4 * 1024 * 1024, allowProtocols });

// A remote URL that names a path on the daemon rather than a network location.
// Anything that is neither `scheme://…` nor scp-like `host:path`.
const localUrl = (url: string) => url.startsWith("file://") || (!/^[a-z][a-z0-9+.-]*:\/\//i.test(url) && !/^[^/]+:/.test(url));

export function createBaseFetcher(options: {
  intervalMs?: number;
  jitterMs?: number;
  maxBackoffMs?: number;
  timeoutMs?: number;
  now?: () => number;
  random?: () => number;
  git?: RunGit;
  // The repository's local configuration; the default reads it through the hardened helper.
  localConfig?: (repo: string) => Promise<{ lower: string; value: string }[]>;
  // Remote URLs as first seen, persisted so a URL a workspace rewrites later is never fetched.
  urlFile?: string;
  log?: (message: string) => void;
  onMoved?: (target: FetchTarget) => void;
} = {}) {
  const intervalMs = options.intervalMs ?? 3 * 60_000;
  const jitterMs = options.jitterMs ?? 60_000;
  const maxBackoffMs = options.maxBackoffMs ?? 30 * 60_000;
  const timeoutMs = options.timeoutMs ?? 60_000;
  const now = options.now ?? Date.now;
  const random = options.random ?? Math.random;
  const git = options.git ?? runGit;
  const log = options.log ?? ((message) => console.error(message));
  const state = new Map<string, { next: number; failures: number }>();
  const localConfig = options.localConfig ?? localGitConfig;
  let urls: Promise<Record<string, string>> | undefined;
  async function firstSeenUrl(repo: string, remote: string, current: string) {
    urls ??= options.urlFile ? readFile(options.urlFile, "utf8").then((text) => JSON.parse(text), () => ({})) : Promise.resolve({});
    const known = await urls;
    const id = JSON.stringify([repo, remote]);
    if (known[id] === undefined) {
      known[id] = current;
      if (options.urlFile) {
        await mkdir(dirname(options.urlFile), { recursive: true, mode: 0o700 });
        await writeFile(options.urlFile + ".tmp", JSON.stringify(known), { mode: 0o600 });
        await rename(options.urlFile + ".tmp", options.urlFile);
      }
    }
    return known[id]!;
  }
  // `--no-write-fetch-head` needs Git 2.29; older Git rejects it, and then writes FETCH_HEAD.
  let noWriteFetchHead = true;
  const repos = new Map<string, Promise<unknown>>();
  let stopped = false;

  const key = ({ repo, ref }: FetchTarget) => JSON.stringify([repo, ref]);
  const jittered = (base: number) => base + (random() * 2 - 1) * jitterMs;

  // The remote and branch of a remote-tracking ref, using the repository's configured remotes.
  async function split(target: FetchTarget) {
    if (!target.ref.startsWith("refs/remotes/")) return;
    const remotes = (await git(target.repo, ["remote"], timeoutMs)).split("\n").filter(Boolean)
      .sort((a, b) => b.length - a.length);
    const rest = target.ref.slice("refs/remotes/".length);
    const remote = remotes.find((name) => rest.startsWith(name + "/"));
    const branch = remote && rest.slice(remote.length + 1);
    if (!remote || remote.startsWith("-") || !branch || branch === "HEAD") return;
    await git(target.repo, ["check-ref-format", `refs/heads/${branch}`], timeoutMs);
    // A symbolic ref would let the fetch write through to whatever it points at, such as a local branch.
    if (await git(target.repo, ["symbolic-ref", "-q", target.ref], timeoutMs).then(() => true, () => false)) return;
    // Fetch the remote's URL as first seen, never a rewritten one: the repository's configuration is
    // writable by workspaces, and a changed URL or a local `url.*` rewrite could send the daemon (and
    // its credentials) elsewhere, or copy other local repositories into it.
    const config = await localConfig(target.repo);
    if (config.some(({ lower }) => lower.startsWith("url."))) throw new Error("The repository rewrites remote URLs (url.*); not fetching.");
    const current = config.find(({ lower }) => lower === `remote.${remote.toLowerCase()}.url`)?.value;
    if (!current || current.startsWith("-")) return;
    const url = await firstSeenUrl(target.repo, remote, current);
    if (url !== current) throw new Error(`The remote URL changed since it was first seen (${url}); not fetching.`);
    return { remote, branch, url };
  }

  async function fetchOne(target: FetchTarget) {
    const entry = state.get(key(target)) ?? { next: 0, failures: 0 };
    state.set(key(target), entry);
    try {
      const parts = await split(target);
      if (!parts) {
        // Not a remote-tracking base: never fetched.
        entry.next = Number.POSITIVE_INFINITY;
        return;
      }
      const before = await git(target.repo, ["rev-parse", "--verify", "--quiet", target.ref], timeoutMs).catch(() => "");
      // `--refmap=` stops the remote's configured fetch mappings (or mirror setting) from also
      // updating other refs from the fetched branch.
      // `--upload-pack` beats a planted (multi-valued) remote.<name>.uploadpack.
      const fetch = () => git(target.repo, ["fetch", "--quiet", "--no-tags", "--no-recurse-submodules", "--refmap=",
        "--upload-pack=git-upload-pack",
        ...(noWriteFetchHead ? ["--no-write-fetch-head"] : []), parts.url, `+refs/heads/${parts.branch}:${target.ref}`],
        timeoutMs, localUrl(parts.url) ? ["file"] : []);
      await fetch().catch(async (error) => {
        if (!noWriteFetchHead || !/unknown option|no-write-fetch-head/i.test(String(error))) throw error;
        noWriteFetchHead = false;
        await fetch();
      });
      const after = await git(target.repo, ["rev-parse", "--verify", "--quiet", target.ref], timeoutMs).catch(() => "");
      if (entry.failures) log(`KubePools can fetch ${target.ref} in ${target.repo} again.`);
      entry.failures = 0;
      entry.next = now() + jittered(intervalMs);
      if (after && after !== before) options.onMoved?.(target);
    } catch (error) {
      const message = error instanceof Error ? error.message : String(error);
      if (/\.lock'?: File exists/i.test(message)) {
        // Someone else is updating the ref right now; try again at the normal interval.
        entry.next = now() + jittered(intervalMs);
        return;
      }
      if (!entry.failures) {
        log(`KubePools could not fetch ${target.ref} in ${target.repo}; prepared checkouts keep the last fetched base: ${message}`);
      }
      entry.failures++;
      entry.next = now() + Math.min(maxBackoffMs, intervalMs * 2 ** entry.failures);
    }
  }

  return {
    // Starts the fetches that are due for the given targets; at most one at a time per repository.
    tick(targets: readonly FetchTarget[]) {
      if (stopped) return Promise.resolve();
      const wanted = new Map(targets.map((target) => [key(target), target]));
      for (const id of state.keys()) if (!wanted.has(id)) state.delete(id);
      const started: Promise<unknown>[] = [];
      for (const target of wanted.values()) {
        const entry = state.get(key(target));
        if (entry && entry.next > now()) continue;
        if (!entry) state.set(key(target), { next: now(), failures: 0 });
        state.get(key(target))!.next = Number.POSITIVE_INFINITY; // running
        const previous = repos.get(target.repo) ?? Promise.resolve();
        const current = previous.then(() => stopped ? undefined : fetchOne(target));
        repos.set(target.repo, current);
        void current.finally(() => { if (repos.get(target.repo) === current) repos.delete(target.repo); });
        started.push(current);
      }
      return Promise.all(started).then(() => undefined);
    },
    status: (target: FetchTarget) => ({ ...state.get(key(target)) }),
    stop() {
      stopped = true;
    },
  };
}

export type BaseFetcher = ReturnType<typeof createBaseFetcher>;

import { createHash } from "node:crypto";
import { lstat, mkdir, mkdtemp, readdir, readlink, realpath, rm } from "node:fs/promises";
import { homedir, tmpdir } from "node:os";
import { join } from "node:path";
import { runSafeGit } from "./safe-git.js";

// Before daemon-side setup runs repository code in a new worktree, prove that the worktree holds exactly
// the content of `commit`. Workspaces of the same repository can write its objects (and commit-graph), so
// nothing Git reads from the object store is trusted: the commit and every tree under it are read once,
// re-hashed here and parsed here, and the worktree's files are then hashed directly and compared with
// those verified tree entries. Blobs are never read from the object store at all. Replace refs are
// ignored by runSafeGit. Submodule checkouts (gitlinks) are other repositories and aren't covered.

export type VerifyResult = { objects: number; files: number; bytes: number; ms: number; gitlinks: { path: string; commit: string }[] };
type Entry = { mode: string; oid: string };

const fullId = /^[0-9a-f]{40}([0-9a-f]{24})?$/;

// Reads objects with `git cat-file --batch`, checking each one's ID against its content.
async function readVerified(git: VerifyGit, ids: string[], algorithm: "sha1" | "sha256") {
  const objects = new Map<string, { type: string; body: Buffer }>();
  let buffer: Buffer = Buffer.alloc(0);
  let current: { oid: string; type: string; size: number; parts: Buffer[]; left: number } | undefined;
  const failures: string[] = [];
  const feed = (chunk: Buffer) => {
    buffer = buffer.length ? Buffer.concat([buffer, chunk]) : chunk;
    for (;;) {
      if (!current) {
        const end = buffer.indexOf(0x0a);
        if (end < 0) return;
        const [oid, type, size] = buffer.subarray(0, end).toString("latin1").split(" ");
        buffer = buffer.subarray(end + 1);
        if (!oid || !type || size === undefined || !/^\d+$/.test(size) || type === "missing") {
          failures.push(`${oid ?? "?"}: ${type === "missing" ? "missing" : "unreadable"}`);
          continue;
        }
        current = { oid, type, size: Number(size), parts: [], left: Number(size) };
      }
      if (current.left > 0) {
        const take = Math.min(current.left, buffer.length);
        current.parts.push(buffer.subarray(0, take));
        buffer = buffer.subarray(take);
        current.left -= take;
        if (current.left > 0) return;
      }
      if (buffer.length < 1) return;
      buffer = buffer.subarray(1);
      const body = Buffer.concat(current.parts);
      const hash = createHash(algorithm).update(`${current.type} ${current.size}\0`, "latin1").update(body).digest("hex");
      if (hash !== current.oid) failures.push(`${current.oid}: content doesn't match its ID`);
      else objects.set(current.oid, { type: current.type, body });
      current = undefined;
    }
  };
  await git(["cat-file", "--batch"], { input: ids.join("\n") + "\n", onData: feed });
  if (failures.length || current || ids.some((id) => !objects.has(id))) {
    throw new Error(`Objects of the workspace's base don't match their IDs (${failures.slice(0, 3).join("; ") || "incomplete read"}). ` +
      "A workspace may have tampered with the repository's objects; setup did not run.");
  }
  return objects;
}

const utf8 = new TextDecoder("utf-8", { fatal: true });
// A tree object's entries: "<mode> <name>\0<raw id>".
function parseTree(body: Buffer, idBytes: number) {
  const entries: { mode: string; name: string; oid: string }[] = [];
  let at = 0;
  while (at < body.length) {
    const space = body.indexOf(0x20, at);
    const nul = body.indexOf(0, space + 1);
    if (space < 0 || nul < 0 || nul + 1 + idBytes > body.length) throw new Error("A tree of the workspace's base is malformed; setup did not run.");
    const mode = body.subarray(at, space).toString("latin1");
    let name: string;
    try { name = utf8.decode(body.subarray(space + 1, nul)); } catch { name = ""; }
    if (!name || name === "." || name === ".." || name.includes("/") || name.includes("\n") || name === ".git") {
      throw new Error(`The workspace's base names a path Git refuses (${JSON.stringify(name)}); setup did not run.`);
    }
    entries.push({ mode, name, oid: body.subarray(nul + 1, nul + 1 + idBytes).toString("hex") });
    at = nul + 1 + idBytes;
  }
  return entries;
}

type VerifyGit = (args: string[], options?: Parameters<typeof runSafeGit>[2]) => Promise<string>;

async function verifiedTree(commit: string, git: VerifyGit) {
  if (!fullId.test(commit)) throw new Error("Expected a full Git commit ID.");
  const format = await git(["rev-parse", "--show-object-format"]);
  if (format !== "sha1" && format !== "sha256") throw new Error(`Unsupported object format ${format}.`);
  const idBytes = format === "sha1" ? 20 : 32;
  // The commit, then its trees level by level, each read and verified here.
  const [commitObject] = (await readVerified(git, [commit], format)).values();
  const tree = commitObject?.type === "commit" ? /^tree ([0-9a-f]+)$/m.exec(commitObject.body.toString("latin1"))?.[1] : undefined;
  if (!tree) throw new Error(`${commit} isn't a commit with a tree; setup did not run.`);
  const expected = new Map<string, Entry>();
  let objects = 1;
  let level: { path: string; oid: string }[] = [{ path: "", oid: tree }];
  while (level.length) {
    const read = await readVerified(git, [...new Set(level.map(({ oid }) => oid))], format);
    objects += read.size;
    const next: { path: string; oid: string }[] = [];
    for (const { path, oid } of level) {
      const object = read.get(oid)!;
      if (object.type !== "tree") throw new Error(`${path || "/"} in ${commit} isn't a tree; setup did not run.`);
      for (const entry of parseTree(object.body, idBytes)) {
        const child = path ? `${path}/${entry.name}` : entry.name;
        if (entry.mode === "40000") next.push({ path: child, oid: entry.oid });
        else if (["100644", "100755", "120000", "160000"].includes(entry.mode)) expected.set(child, { mode: entry.mode, oid: entry.oid });
        else throw new Error(`${child} in ${commit} has an unknown mode ${entry.mode}; setup did not run.`);
      }
    }
    level = next;
  }
  return { expected, format, objects };
}

export async function verifiedGitlinks(repo: string, commit: string): Promise<VerifyResult["gitlinks"]> {
  const { expected } = await verifiedTree(commit,
    (args, options) => runSafeGit(repo, args, { timeoutMs: 30_000, noPrograms: true, ...options }));
  return [...expected].filter(([, entry]) => entry.mode === "160000")
    .map(([path, entry]) => ({ path, commit: entry.oid }));
}

export async function hasVerifiedGitlinks(repo: string, commit: string) {
  return (await verifiedGitlinks(repo, commit)).length > 0;
}

export class UnsupportedCheckoutConversion extends Error {}

export async function verifyCheckout({ worktree, commit, commonDir, noPrograms, materialize, timeoutMs = 10 * 60_000 }:
  { worktree: string; commit: string; commonDir?: string; noPrograms?: boolean; timeoutMs?: number;
    // A reserved worktree can populate files from the verified tree before we check them on disk.
    materialize?: (paths: Iterable<string>) => Promise<void> }): Promise<VerifyResult> {
  const started = Date.now();
  if (!fullId.test(commit)) throw new Error(`${commit} is not a full commit ID.`);
  const git = (args: string[], options: Parameters<typeof runSafeGit>[2] = {}) =>
    runSafeGit(worktree, args, { timeoutMs, noPrograms, ...(commonDir && { commonDir }), ...options });
  const head = await git(["rev-parse", "--verify", "HEAD^{commit}"]);
  if (head !== commit) throw new Error(`The worktree is at ${head}, not at the verified base ${commit}; setup did not run.`);
  const { expected, format, objects } = await verifiedTree(commit, git);
  await materialize?.(expected.keys());
  // The worktree, read directly: every file and link must be an entry with the same content and mode.
  const hashBlob = (body: Buffer) => createHash(format).update(`blob ${body.length}\0`, "latin1").update(body).digest("hex");
  const differs: string[] = [];
  const filtered: string[] = [];
  // Files that differ from their blob in a way only ident or end-of-line conversion explains, or tampering.
  const converted: string[] = [];
  const seen = new Set<string>();
  let bytes = 0;
  // Many files at once: the worktree is usually large and the disk fast.
  const pending: Promise<void>[] = [];
  const files: { path: string; name: string; entry: Entry }[] = [];
  let active = 0;
  const queue: (() => Promise<void>)[] = [];
  const schedule = (task: () => Promise<void>) => new Promise<void>((resolve, reject) => {
    const run = () => { active++; task().then(resolve, reject).finally(() => { active--; queue.shift()?.(); }); };
    if (active < 64) run(); else queue.push(async () => run());
  });
  const check = async (full: string, path: string, name: string, entry: Entry) => {
    const stats = await lstat(full);
    if (stats.isSymbolicLink()) {
      if (entry.mode !== "120000" || hashBlob(Buffer.from(await readlink(full), "utf8")) !== entry.oid) differs.push(path);
      return;
    }
    if (!stats.isFile() || entry.mode === "120000" || (entry.mode === "100755") !== ((stats.mode & 0o100) !== 0)) {
      differs.push(path);
      return;
    }
    bytes += stats.size;
    files.push({ path, name, entry });
  };
  const walk = async (dir: string, prefix: string): Promise<void> => {
    for (const dirent of await readdir(dir, { withFileTypes: true })) {
      const name = dirent.name;
      const path = prefix ? `${prefix}/${name}` : name;
      if (!prefix && name === ".git") continue;
      const full = join(dir, name);
      const entry = expected.get(path);
      if (entry?.mode === "160000") { seen.add(path); continue; }
      if (dirent.isDirectory()) { await walk(full, path); continue; }
      if (!entry) { differs.push(path); continue; }
      seen.add(path);
      pending.push(schedule(() => check(full, path, name, entry)));
    }
  };
  await walk(worktree, "");
  await Promise.all(pending);
  // Raw content hashes by Git's own hasher, without filters (they read only these worktree files).
  if (files.length) {
    const raw = (await git(["hash-object", "--no-filters", "--stdin-paths"],
      { input: files.map(({ path }) => path).join("\n") + "\n", maxBuffer: (files.length + 1) * 70 })).split("\n");
    files.forEach(({ path, name, entry }, index) => {
      if (raw[index] === entry.oid) return;
      // Content a trusted clean filter or end-of-line conversion maps to the blob (Git LFS, git-crypt).
      // Attribute files themselves must match exactly, so a planted one can't change the others' check.
      if (name === ".gitattributes") differs.push(path);
      else filtered.push(path);
    });
  }
  if (filtered.length && !differs.length) {
    // Only Git LFS and git-crypt files: their clean filter maps exactly one content to the blob. ident
    // and end-of-line conversion map many (a "$Id: …$" or CRLF variant of a script), so those are refused.
    const attributes = await git(["check-attr", "-z", "--stdin", "filter", "ident", "text", "eol"],
      { input: filtered.join("\0") + "\0", maxBuffer: 64 * 1024 * 1024 }).catch(() => "");
    const values = new Map<string, Record<string, string>>();
    const fields = attributes.split("\0");
    for (let i = 0; i + 2 < fields.length; i += 3) {
      const [path, name, value] = [fields[i]!, fields[i + 1]!, fields[i + 2]!];
      values.set(path, { ...values.get(path), [name]: value });
    }
    const trusted = filtered.filter((path) => {
      const attrs = values.get(path) ?? {};
      return ["lfs", "git-crypt"].includes(attrs.filter ?? "") && ["unspecified", "unset"].includes(attrs.ident ?? "unspecified") &&
        ["unspecified", "unset"].includes(attrs.text ?? "unspecified") && (attrs.eol ?? "unspecified") === "unspecified";
    });
    const converts = (path: string) => {
      const attrs = values.get(path) ?? {};
      return !["unspecified", "unset"].includes(attrs.ident ?? "unspecified") || !["unspecified", "unset"].includes(attrs.text ?? "unspecified") ||
        (attrs.eol ?? "unspecified") !== "unspecified";
    };
    for (const path of filtered) if (!trusted.includes(path)) (converts(path) ? converted : differs).push(path);
    if (trusted.length) {
      const hashes = (await git(["hash-object", "--stdin-paths"], { input: trusted.join("\n") + "\n", maxBuffer: (trusted.length + 1) * 70 }))
        .split("\n");
      trusted.forEach((path, index) => { if (hashes[index] !== expected.get(path)!.oid) differs.push(path); });
    }
  }
  for (const path of expected.keys()) if (!seen.has(path)) differs.push(path);
  if (converted.length && !differs.length) {
    throw new UnsupportedCheckoutConversion(`Files in the worktree differ from their blobs in ${commit} (${converted.slice(0, 5).join(", ")}` +
      `${converted.length > 5 ? ", …" : ""}). Setup can't tell ident or end-of-line conversion (.gitattributes text, eol, ident, ` +
      "core.autocrlf) from tampering, so it doesn't run on such files: drop the conversion for them, or run setup yourself.");
  }
  differs.push(...converted);
  if (differs.length) {
    throw new Error(`The worktree differs from ${commit} (${differs.slice(0, 5).join(", ")}${differs.length > 5 ? ", …" : ""}); setup did not run.`);
  }
  const gitlinks = [...expected].filter(([, entry]) => entry.mode === "160000")
    .map(([path, entry]) => ({ path, commit: entry.oid }));
  return { objects, files: seen.size, bytes, ms: Date.now() - started, gitlinks };
}

// The worktree's base must be a commit its origin publishes: refs and objects in the shared repository
// are writable by workspaces, the remote isn't. The commit is fetched by ID into a throwaway repository,
// without trees or blobs (one small object), with the daemon's credentials; a remote that doesn't have
// it, or doesn't let it be fetched, fails. Its content is then proven by verifyCheckout's re-hashing.
export async function pinToOrigin({ sourceCheckout, commit, timeoutMs = 120_000, allowProtocols, expectedOrigin }:
  { sourceCheckout: string; commit: string; timeoutMs?: number; allowProtocols?: readonly string[]; expectedOrigin?: string }) {
  if (!/^[0-9a-f]{40}([0-9a-f]{24})?$/.test(commit)) throw new Error(`${commit} is not a full commit ID.`);
  const origin = await runSafeGit(sourceCheckout, ["config", "--get", "remote.origin.url"], { timeoutMs: 10_000 }).catch(() => "");
  if (expectedOrigin && origin !== expectedOrigin) throw new Error("The verified origin changed.");
  if (!origin) throw new Error(`${sourceCheckout} has no origin remote, so the workspace's base can't be verified; setup did not run.`);
  const scratch = await mkdtemp(join(tmpdir(), "paseo-pin-"));
  try {
    await runSafeGit(scratch, ["init", "-q"], { timeoutMs: 10_000 });
    // A named remote, so the filtered fetch makes the scratch repository a partial clone of it.
    await runSafeGit(scratch, ["remote", "add", "origin", origin], { timeoutMs: 10_000 });
    if (expectedOrigin && await runSafeGit(scratch, ["remote", "get-url", "origin"]) !== expectedOrigin) throw new Error("Origin URL rewrite refused.");
    await runSafeGit(scratch, ["fetch", "-q", "--no-tags", "--no-write-fetch-head", "--depth=1", "--filter=tree:0", "origin", commit],
      { timeoutMs, ...(allowProtocols && { allowProtocols }), isolatedConfig: Boolean(expectedOrigin) });
    await runSafeGit(scratch, ["cat-file", "-e", `${commit}^{commit}`], { timeoutMs: 10_000 });
  } catch (error) {
    throw new Error(`The workspace's base ${commit} could not be fetched from origin (${error instanceof Error ? error.message : "unknown error"}). ` +
      "Either it isn't published there, or origin is unreachable; setup only runs on published commits. Retry once origin is reachable.");
  } finally {
    await rm(scratch, { recursive: true, force: true });
  }
}

// Stronger than pinToOrigin: anyone who can push (a workspace holding a push-capable key, or a fork on
// GitHub) can make a commit fetchable from origin. Here the base must be in the history of one of
// `branches` on origin (default: origin's default branch), whose protection is then the trust anchor.
// The history comes from a daemon-private, commit-only mirror (no trees or blobs), fetched only from
// origin and never mounted in workspaces; "*" in `branches` accepts any commit origin serves.
const mirrorLocks = new Map<string, Promise<unknown>>();
export async function verifyBaseOnOrigin({ sourceCheckout, commit, branches, home = homedir(), timeoutMs = 300_000, allowProtocols, expectedOrigin }:
  { sourceCheckout: string; commit: string; branches?: readonly string[]; home?: string; timeoutMs?: number; allowProtocols?: readonly string[]; expectedOrigin?: string }) {
  if (!/^[0-9a-f]{40}([0-9a-f]{24})?$/.test(commit)) throw new Error(`${commit} is not a full commit ID.`);
  if (branches?.includes("*")) return pinToOrigin({ sourceCheckout, commit, timeoutMs, expectedOrigin, ...(allowProtocols && { allowProtocols }) });
  const origin = await runSafeGit(sourceCheckout, ["config", "--get", "remote.origin.url"], { timeoutMs: 10_000 }).catch(() => "");
  if (expectedOrigin && origin !== expectedOrigin) throw new Error("The verified origin changed.");
  if (!origin) throw new Error(`${sourceCheckout} has no origin remote, so the workspace's base can't be verified; setup did not run.`);
  const mirror = join(home, ".paseo-sandbox", "verified", createHash("sha256").update(origin).digest("hex"));
  const options = { timeoutMs, ...(allowProtocols && { allowProtocols }), isolatedConfig: Boolean(expectedOrigin) };
  const previous = mirrorLocks.get(mirror) ?? Promise.resolve();
  const run = previous.catch(() => undefined).then(async () => {
    await mkdir(mirror, { recursive: true, mode: 0o700 });
    // Its own repository, not one enclosing it (a home directory under version control).
    if (await runSafeGit(mirror, ["rev-parse", "--absolute-git-dir"], { timeoutMs: 10_000 }).catch(() => "") !== join(await realpath(mirror), ".git") ||
        await runSafeGit(mirror, ["config", "--get", "remote.origin.url"], { timeoutMs: 10_000 }).catch(() => "") !== origin) {
      await rm(mirror, { recursive: true, force: true });
      await mkdir(mirror, { recursive: true, mode: 0o700 });
      await runSafeGit(mirror, ["init", "-q"], { timeoutMs: 10_000 });
      await runSafeGit(mirror, ["remote", "add", "origin", origin], { timeoutMs: 10_000 });
    }
    if (expectedOrigin && await runSafeGit(mirror, ["remote", "get-url", "origin"]) !== expectedOrigin) throw new Error("Origin URL rewrite refused.");
    let names = branches ?? [];
    if (!names.length) {
      const symref = await runSafeGit(mirror, ["ls-remote", "--symref", "origin", "HEAD"], options).catch((error: unknown) => {
        throw new Error(`origin's default branch could not be read (${error instanceof Error ? error.message : "unknown error"}); setup did not run.`);
      });
      const match = /^ref: refs\/heads\/(\S+)\tHEAD$/m.exec(symref);
      if (!match) throw new Error("origin doesn't name a default branch; list the trusted branches in the setup's baseBranches.");
      names = [match[1]!];
    }
    for (const name of names) {
      if (!/^[A-Za-z0-9._/-]+$/.test(name) || name.split("/").some((part) => !part || part.startsWith(".") || part.endsWith(".lock"))) {
        throw new Error(`${name} is not a branch name.`);
      }
    }
    try {
      await runSafeGit(mirror, ["fetch", "-q", "--no-tags", "--no-write-fetch-head", "--filter=tree:0", "origin",
        ...names.map((name) => `+refs/heads/${name}:refs/remotes/origin/${name}`)], options);
    } catch (error) {
      throw new Error(`origin's ${names.join(", ")} could not be fetched (${error instanceof Error ? error.message : "unknown error"}); ` +
        "setup did not run. Retry once origin is reachable.");
    }
    for (const name of names) {
      const onBranch = await runSafeGit(mirror, ["merge-base", "--is-ancestor", commit, `refs/remotes/origin/${name}`], { timeoutMs: 60_000 })
        .then(() => true, () => false);
      if (onBranch) return name;
    }
    throw new Error(`The workspace's base ${commit} isn't in the history of origin's ${names.join(", ")}, so setup did not run ` +
      "(a workspace can push other commits). Base the workspace on that branch, or add its branch to the setup's base branches.");
  });
  mirrorLocks.set(mirror, run);
  try { return await run; } finally { if (mirrorLocks.get(mirror) === run) mirrorLocks.delete(mirror); }
}

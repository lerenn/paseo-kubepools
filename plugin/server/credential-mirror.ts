import { constants } from "node:fs";
import { lstat, mkdir, open, readdir, readFile, realpath, rmdir, stat } from "node:fs/promises";
import { homedir } from "node:os";
import { dirname, join } from "node:path";
import { providerFiles } from "./provider-files.js";

// Workspaces never mount the daemon's provider files directly. The plugin keeps a mirror of them under
// the daemon's home, on the same shared-home volume, and the chart mounts each mirror file read-only
// into the workspace's main container. The daemon stays the only process that refreshes credentials:
// mapped files lose their refresh tokens, so a workspace can use the current access token but can never
// rotate the shared refresh token and revoke the daemon's credentials.
export const mirrorRoot = ".paseo-sandbox/credentials";

type Json = Record<string, unknown>;
const isObject = (value: unknown): value is Json => typeof value === "object" && value !== null && !Array.isArray(value);

// Any key that holds or describes a refresh token, at any depth: the main login and every other
// OAuth login a harness keeps in the same file, such as Claude's MCP server logins.
const refreshKey = /refresh[_-]?token/i;

// Removes refresh-token keys at every depth, or empties them where the harness requires the field.
function redact(value: unknown, mode: "remove" | "empty"): unknown {
  if (Array.isArray(value)) return value.map((item) => redact(item, mode));
  if (!isObject(value)) return value;
  const result: Json = {};
  for (const [key, item] of Object.entries(value)) {
    if (refreshKey.test(key)) {
      if (mode === "empty" && typeof item === "string") result[key] = "";
      continue;
    }
    result[key] = redact(item, mode);
  }
  return result;
}

// Per-harness redaction, applied to the parsed file. Files without an entry are copied verbatim.
// Each entry must leave a file the harness still loads:
// - Claude treats credentials without a refresh token as inference-only and never refreshes them.
// - Codex requires the refresh_token field, so it is emptied; a refresh attempt is rejected without
//   touching the daemon's token.
export const redactions: Readonly<Record<string, (value: Json) => Json>> = Object.freeze({
  ".claude/.credentials.json": (value) => redact(value, "remove") as Json,
  ".codex/auth.json": (value) => redact(value, "empty") as Json,
});

export type MirrorResult = { file: string; state: "written" | "unchanged" | "absent" | "refused" };

async function entry(path: string) {
  try { return await lstat(path); } catch { return undefined; }
}

// The mirror content for one provider file, or undefined when it must not be written. The redacted
// content is built in memory: a mapped file that fails to parse is never copied verbatim.
export function mirrorContent(file: string, source: Buffer, log: (message: string) => void): Buffer | undefined {
  const redact = redactions[file];
  if (!redact) return source;
  let parsed: unknown;
  try { parsed = JSON.parse(source.toString("utf8")); } catch {
    log(`KubePools did not mirror ${file}: it is not valid JSON, and a mapped credentials file is never copied with its refresh token.`);
    return undefined;
  }
  if (!isObject(parsed)) {
    log(`KubePools did not mirror ${file}: expected a JSON object.`);
    return undefined;
  }
  return Buffer.from(JSON.stringify(redact(parsed)));
}

// Creates each directory of the mirror path one level at a time, and checks that every level is a
// real directory owned by this user, so a planted symlink can never redirect the daemon's writes.
async function mirrorDirectory(home: string, file: string) {
  let path = home;
  for (const part of join(mirrorRoot, dirname(file)).split("/")) {
    path = join(path, part);
    try { await mkdir(path, { mode: 0o700 }); } catch (error) {
      if ((error as NodeJS.ErrnoException).code !== "EEXIST") throw error;
    }
    const level = await lstat(path);
    if (!level.isDirectory() || level.uid !== process.getuid?.()) {
      throw new Error(`${path} must be a directory owned by the daemon user, not a link or another user's directory.`);
    }
  }
}

// A logged-out file for a mapped provider whose daemon file is gone, so workspaces stop using it.
const loggedOut = Buffer.from("{}");
const codexMcpCredentials = ".codex/.credentials.json";

async function mirrorFile(home: string, file: string, log: (message: string) => void): Promise<MirrorResult> {
  const source = join(home, file);
  // Follow a symlinked source, as dotfile managers create, to the daemon's real file.
  let sourceEntry;
  try { sourceEntry = await stat(source); } catch (error) {
    // Only a missing file means logged out; a transient error such as EIO or ESTALE leaves the mirror as it is.
    if ((error as NodeJS.ErrnoException).code !== "ENOENT") throw error;
  }
  const target = join(home, mirrorRoot, file);
  let content: Buffer | undefined;
  if (sourceEntry?.isFile()) {
    content = mirrorContent(file, await readFile(source), log);
    if (!content) return { file, state: "refused" };
  } else if ((!sourceEntry && file === codexMcpCredentials) || (redactions[file] && (await entry(target))?.isFile())) {
    content = loggedOut;
  } else {
    return { file, state: "absent" };
  }
  await mirrorDirectory(home, file);
  const existing = await entry(target);
  if (existing?.isSymbolicLink()) {
    log(`KubePools did not mirror ${file}: ${target} is a symlink.`);
    return { file, state: "refused" };
  }
  if (existing?.isDirectory()) {
    // kubelet creates a directory for a missing subPath. Replace that empty placeholder.
    if ((await readdir(target)).length) {
      log(`KubePools did not mirror ${file}: ${target} is a non-empty directory.`);
      return { file, state: "refused" };
    }
    await rmdir(target);
  } else if (existing?.isFile() && content.equals(await readFile(target))) {
    return { file, state: "unchanged" };
  }
  // In place, so the inode that running workspaces have mounted stays the same, and in one write.
  const handle = await open(target, constants.O_WRONLY | constants.O_CREAT | constants.O_TRUNC | constants.O_NOFOLLOW,
    file === codexMcpCredentials ? 0o600 : (sourceEntry?.mode ?? 0o600) & 0o777);
  try {
    await handle.writeFile(content);
  } finally {
    await handle.close();
  }
  return { file, state: "written" };
}

let pending: Promise<unknown> = Promise.resolve();

// Brings every provider file's mirror up to date. Calls are serialized.
export function syncCredentialMirror(home = homedir(), log: (message: string) => void = console.error): Promise<MirrorResult[]> {
  const run = pending.then(async () => {
    let root: string;
    try { root = await realpath(home); } catch { return []; }
    const results: MirrorResult[] = [];
    for (const file of providerFiles) {
      try {
        results.push(await mirrorFile(root, file, log));
      } catch (error) {
        log(`KubePools could not mirror ${file}: ${error instanceof Error ? error.message : String(error)}`);
        results.push({ file, state: "refused" });
      }
    }
    return results;
  });
  pending = run.catch(() => undefined);
  return run;
}

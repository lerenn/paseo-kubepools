import { createHash } from "node:crypto";
import { realpath, stat } from "node:fs/promises";
import { homedir } from "node:os";
import { join, posix } from "node:path";
import { z } from "zod";

// The provider files the chart's sharedHome.providers mounts into workspaces, relative to the
// daemon's home directory. Mirrors the provider list in charts/paseo-workspaces/templates/_helpers.tpl.
export const providerFiles = Object.freeze([
  ".claude/.credentials.json", ".claude/settings.json",
  ".codex/auth.json", ".codex/config.toml", ".codex/.credentials.json",
]);

// The real path of a regular file, following symlinks such as those a dotfile manager creates.
async function regularFile(path: string) {
  try {
    return (await stat(path)).isFile() ? await realpath(path) : undefined;
  } catch {
    return undefined;
  }
}

// The daemon-side files whose changes must replace warm pods: every provider file that exists in the
// daemon's home, plus any extra paths in PASEO_SANDBOX_PROVIDER_FILES and per-pool Git credentials.
export async function trackedProviderFiles(connectionId: string, pool: string, home = homedir()) {
  const extra = z.array(z.string().startsWith("/")).parse(JSON.parse(process.env.PASEO_SANDBOX_PROVIDER_FILES ?? "[]"));
  const gitByConnection = z.record(z.string(), z.record(z.string(), z.array(z.string().startsWith("/"))))
    .parse(JSON.parse(process.env.PASEO_SANDBOX_GIT_CREDENTIAL_FILES ?? "{}"));
  const defaults = [];
  // Resolve the home directory itself, which may be a symlink such as /home -> /var/home.
  let root: string;
  try { root = await realpath(home); } catch { root = home; }
  for (const file of providerFiles) {
    const path = await regularFile(join(root, file));
    if (path) defaults.push(path);
  }
  return [...new Set([...defaults, ...extra, ...(gitByConnection[connectionId]?.[pool] ?? [])])].sort();
}

// A digest of the tracked files' identity and timestamps. It changes whenever a file is rewritten,
// in place or by rename, so warm pods built from older credentials are replaced and never claimed.
export async function credentialRevision(connectionId: string, pool: string, home = homedir()) {
  const tracked = await trackedProviderFiles(connectionId, pool, home);
  const changed = await Promise.all(tracked.map(async (path) => {
    if (posix.normalize(path) !== path || await realpath(path) !== path) throw new Error("Invalid provider path.");
    const info = await stat(path, { bigint: true });
    if (!info.isFile()) throw new Error("Invalid provider file.");
    return [path, info.dev, info.ino, info.size, info.mtimeNs, info.ctimeNs].map(String);
  }));
  return createHash("sha256").update(JSON.stringify(changed)).digest("hex");
}

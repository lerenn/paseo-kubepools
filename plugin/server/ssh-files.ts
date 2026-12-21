import { execFile } from "node:child_process";
import { lstat, readdir } from "node:fs/promises";
import { homedir } from "node:os";
import { join } from "node:path";

// SSH files a workspace mounts read-only (internal/podspec), discovered in the daemon's home on the shared
// home: private keys named id_* that have a matching .pub, those .pub files, known_hosts and config.
// Only names and file metadata are read here, never contents: no key material is copied, logged or sent.
// Agent sockets, authorized_keys and anything else in the directory are never offered.
export const sshFileName = /^(id_[A-Za-z0-9_-]{1,64}(\.pub)?|known_hosts|config)$/;
const maxFiles = 16;

export type SshSetting = { path: string; hosts: readonly string[] };

// Whether a host has an entry in known_hosts, answered by ssh-keygen. Its output, which holds the host's
// keys, is discarded.
function knownHost(file: string, host: string) {
  return new Promise<boolean>((resolve) => {
    execFile("ssh-keygen", ["-F", host, "-f", file], { timeout: 10_000 }, (error) => resolve(!error));
  });
}

// A warning repeats at most every 10 minutes: the warm planner runs discovery every few seconds.
const warned = new Map<string, number>();
function once(warn: (message: string) => void, message: string) {
  if ((warned.get(message) ?? 0) > Date.now() - 10 * 60_000) return;
  warned.set(message, Date.now());
  warn(message);
}

export async function discoverSshFiles(
  { path, hosts }: SshSetting,
  { home = homedir(), warn = console.error }: { home?: string; warn?: (message: string) => void } = {},
): Promise<string[]> {
  if (!/^[A-Za-z0-9._-]+(\/[A-Za-z0-9._-]+)*$/.test(path) || path.split("/").some((part) => part === "." || part === "..")) {
    throw new Error(`The backend's poolDefaults.ssh.path "${path}" is not a relative path inside the daemon's home.`);
  }
  const directory = join(home, path);
  const entry = await lstat(directory).catch(() => undefined);
  if (!entry) return [];
  if (entry.isSymbolicLink() || !entry.isDirectory()) {
    throw new Error(`${directory} must be a real directory for workspaces to mount SSH keys from it. ` +
      "Point poolDefaults.ssh.path at one, or set poolDefaults.ssh.enabled: false.");
  }
  const names = (await readdir(directory)).filter((name) => sshFileName.test(name)).sort();
  const uid = process.getuid?.();
  const usable = new Set<string>();
  for (const name of names) {
    const file = join(directory, name);
    const stats = await lstat(file);
    const isPrivate = name.startsWith("id_") && !name.endsWith(".pub");
    // A file the mount could not safely expose is left out, with a warning, so one unusual file (a
    // dotfile manager's symlink, a group-writable known_hosts, a backup's hard link) doesn't block launches.
    const skip = (reason: string) => once(warn, `KubePools does not mount ${file} in workspaces: ${reason}`);
    if (stats.isSymbolicLink() || !stats.isFile()) { skip("it is not a regular file."); continue; }
    if (uid !== undefined && stats.uid !== uid) { skip("it is not owned by the daemon user."); continue; }
    // A hard link from elsewhere would let whoever writes that other name change what workspaces read here.
    if (stats.nlink > 1) { skip("it has other hard links."); continue; }
    // A key that would be offered (it has a public half) but that others can read is exposed already;
    // refuse rather than spread it further. A stray key without one is never offered.
    if (isPrivate && !names.includes(`${name}.pub`)) continue;
    if (isPrivate && (stats.mode & 0o077) !== 0) {
      throw new Error(`The SSH key ${file} is readable or writable by other users. Run chmod 600 on it before workspaces mount it.`);
    }
    if (!isPrivate && (stats.mode & 0o022) !== 0) { skip("it is writable by other users (chmod go-w)."); continue; }
    usable.add(name);
  }
  // Keys only with their public half, and public halves only with their key.
  const offered = [...usable].filter((name) => !name.startsWith("id_") ||
    (name.endsWith(".pub") ? usable.has(name.slice(0, -4)) : usable.has(`${name}.pub`)));
  if (!offered.some((name) => name.startsWith("id_") && !name.endsWith(".pub"))) return [];
  if (offered.length > maxFiles) {
    throw new Error(`${directory} holds more than ${maxFiles} SSH files to mount. Point poolDefaults.ssh.path at a directory with only the keys workspaces need.`);
  }
  // With strict host key checking, Git over SSH fails for a host missing from known_hosts. Name the host only.
  for (const host of new Set(hosts.map((scope) => scope.split("/")[0]!))) {
    if (!offered.includes("known_hosts") || !await knownHost(join(directory, "known_hosts"), host)) {
      once(warn, `KubePools: ${host} is not in ${join(directory, "known_hosts")}, so Git over SSH to it fails in workspaces.`);
    }
  }
  return offered;
}

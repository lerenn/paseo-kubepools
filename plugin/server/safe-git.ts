import { spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync } from "node:fs";
import { lstat, mkdir, readdir, readFile, realpath, rename, writeFile } from "node:fs/promises";
import { dirname, join } from "node:path";

// Git run by the daemon in repositories a workspace can write.
//
// A workspace pod can write the repository's Git directory, so it can plant configuration that makes
// the daemon's Git execute commands or leak credentials: hooks (files or `hook.*` config),
// fsmonitor, credential helpers, SSH/askpass/proxy commands, filter, merge, diff and LFS programs,
// upload-pack overrides, extra transports, TLS and proxy settings. Before every command, the
// effective configuration is read once (includes followed), and command-line overrides, which Git
// reads after every file, pin each such key: to a harmless value, or to the daemon's own global or
// system value. Filter, diff, merge and LFS programs a repository legitimately uses (git-crypt,
// nbstripout, LFS) are kept only if they match what the repository had the first time the plugin
// saw it. This is defence in depth: the configuration can change between the read and the run, so
// the workspace's read-only view of .git (config, hooks, refs) remains the primary protection.

type Options = { timeoutMs?: number; maxBuffer?: number; env?: NodeJS.ProcessEnv;
  // Written to Git's stdin, which is otherwise closed.
  input?: string;
  // Receives stdout as it comes instead of buffering it (the result is then empty).
  onData?: (chunk: Buffer) => void };
type Entry = { scope: string; key: string; lower: string; value: string };

// Keys a repository may set that make Git (or git-lfs) execute something.
const executing = [
  /^core\.(hookspath|fsmonitor|sshcommand|askpass|gitproxy|editor|pager|alternaterefscommand)$/,
  /^hook\..+\.(command|event|enabled)$/,
  /^credential\..*helper$/,
  /^remote\..+\.(uploadpack|receivepack|vcs|proxy)$/,
  /^(sequence\.editor|diff\.external|gpg\..*program|gpg\.ssh\.defaultkeycommand|uploadpack\.packobjectshook)$/,
  // LFS endpoints: an LFS smudge must not contact (or read files from) a location the repository chooses.
  /^lfs\.(url|pushurl|.+\.access|.+\.url)$/, /^remote\..+\.(lfsurl|lfspushurl)$/,
];
// Programs a repository's own tooling installs locally; trusted on first use.
const toolPrograms = [
  /^filter\..+\.(clean|smudge|process)$/,
  /^diff\..+\.(command|textconv)$/,
  /^merge\..+\.driver$/,
  /^lfs\.(customtransfer\..+\.path|extension\..+\.(clean|smudge)|standalonetransferagent)$/,
];
// HTTP settings that could redirect or intercept the daemon's authenticated requests.
const httpPins: Record<string, string> = {
  sslverify: "true", proxy: "", sslcert: "", sslkey: "", cookiefile: "", extraheader: "", curloptresolve: "",
};

function run(cwd: string, args: string[], { timeoutMs = 60_000, maxBuffer = 16 * 1024 * 1024, env, input, onData }: Options = {}) {
  return new Promise<string>((resolve, reject) => {
    // Its own session, so no prompt can reach the daemon's terminal; a timeout ends the group.
    const child = spawn("git", ["-C", cwd, ...args], {
      detached: true,
      stdio: [input === undefined ? "ignore" : "pipe", "pipe", "pipe"],
      env: { ...baseEnv(), ...env },
    });
    if (input !== undefined) {
      child.stdin!.on("error", () => { /* Git exited early; its status says why */ });
      child.stdin!.end(input);
    }
    const stdout: Buffer[] = [];
    let received = 0;
    let stderr = "";
    child.stdout!.on("data", (chunk: Buffer) => {
      if (onData) onData(chunk);
      else {
        received += chunk.length;
        if (received <= maxBuffer) stdout.push(chunk);
      }
    });
    child.stderr!.on("data", (chunk) => { if (stderr.length < 64 * 1024) stderr += chunk; });
    let timedOut = false;
    const timer = setTimeout(() => {
      timedOut = true;
      try { process.kill(-child.pid!, "SIGKILL"); } catch { /* already gone */ }
    }, timeoutMs);
    child.on("error", (error) => { clearTimeout(timer); reject(error); });
    child.on("close", (code) => {
      clearTimeout(timer);
      if (received > maxBuffer) return reject(new Error("Git output exceeded its buffer limit."));
      if (code === 0) return resolve(Buffer.concat(stdout).toString().trim());
      // Keep Git's own reason: its fatal or error lines, else its first line.
      const lines = stderr.split("\n").map((line) => line.trim()).filter(Boolean);
      const reason = lines.filter((line) => /^(fatal|error):/.test(line)).join(" ") || lines[0];
      reject(new Error(timedOut ? `git ${args.find((arg) => !arg.startsWith("-")) ?? ""} timed out after ${timeoutMs / 1000} s`
        : reason || `git exited with ${code}`));
    });
  });
}

const systemBundle = ["/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt", "/etc/ssl/cert.pem",
  "/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem"].find((path) => existsSync(path));

function baseEnv(): NodeJS.ProcessEnv {
  const env: NodeJS.ProcessEnv = {
    ...process.env, GIT_TERMINAL_PROMPT: "0", GIT_ASKPASS: "", SSH_ASKPASS: "", SSH_ASKPASS_REQUIRE: "never",
    GCM_INTERACTIVE: "never", GIT_PROTOCOL_FROM_USER: "0", GIT_OPTIONAL_LOCKS: "0",
    // Wins over every core.gitProxy value, which is multi-valued (first match wins).
    GIT_PROXY_COMMAND: "",
    // No on-demand fetch from a partial-clone promisor remote the repository names.
    GIT_NO_LAZY_FETCH: "1",
    // refs/replace is under the refs a workspace can write: a replace ref would swap any commit, tree or
    // blob the daemon's Git reads.
    GIT_NO_REPLACE_OBJECTS: "1",
  };
  delete env.GIT_SSL_NO_VERIFY;
  // Variables that pick another repository, object store, index or ref namespace than the one each
  // call names: inherited from the daemon's environment, they would redirect the plugin's Git.
  for (const name of ["GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
    "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE", "GIT_SHALLOW_FILE", "GIT_GRAFT_FILE", "GIT_REPLACE_REF_BASE",
    "GIT_QUARANTINE_PATH", "GIT_CEILING_DIRECTORIES", "GIT_DISCOVERY_ACROSS_FILESYSTEM", "GIT_PREFIX", "GIT_EXEC_PATH",
    "GIT_TEMPLATE_DIR", "GIT_EXTERNAL_DIFF", "GIT_DIFF_OPTS", "GIT_PAGER", "GIT_EDITOR", "GIT_SEQUENCE_EDITOR", "GIT_TRACE"]) {
    delete env[name];
  }
  return env;
}

const fixed = [
  "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "core.askPass=",
  "-c", "core.alternateRefsCommand=", "-c", "credential.interactive=false",
  "-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "protocol.ssh.allow=always",
  "-c", "protocol.git.allow=never", "-c", "protocol.ext.allow=never", "-c", "protocol.fd.allow=never",
  "-c", "fetch.recurseSubmodules=false", "-c", "submodule.recurse=false", "-c", "safe.bareRepository=explicit",
  "-c", "maintenance.auto=false", "-c", "gc.auto=0", "-c", "http.sslVerify=true",
  // Workspaces can write objects/info/commit-graph, which Git trusts for a commit's tree and parents.
  "-c", "core.commitGraph=false",
  "-c", "fetch.bundleURI=", "-c", "transfer.bundleURI=false",
];

const systemCaPath = ["/etc/ssl/certs", "/etc/pki/tls/certs"].find((path) => existsSync(path));

// Programs recorded the first time the plugin saw a repository, by common Git directory.
let trustFile: string | undefined;
let trustCache: Promise<Record<string, Record<string, string[]>>> | undefined;
export function configureSafeGit(options: { trustFile?: string }) {
  trustFile = options.trustFile;
  trustCache = undefined;
}
async function trustedPrograms(commonDir: string, local: Entry[]) {
  if (!trustFile) return {};
  const file = trustFile;
  trustCache ??= readFile(file, "utf8").then((text) => JSON.parse(text), () => ({}));
  const all = await trustCache;
  const id = createHash("sha256").update(commonDir).digest("hex");
  if (!all[id]) {
    const programs: Record<string, string[]> = {};
    for (const { lower, value } of local) if (toolPrograms.some((pattern) => pattern.test(lower))) (programs[lower] ??= []).push(value);
    all[id] = programs;
    await mkdir(dirname(file), { recursive: true, mode: 0o700 });
    await writeFile(file + ".tmp", JSON.stringify(all), { mode: 0o600 });
    await rename(file + ".tmp", file);
  }
  return all[id]!;
}

// Git writes some files in place, following symlinks: reflogs (appended), FETCH_HEAD, COMMIT_EDITMSG,
// MERGE_MSG and the sequencer's files (truncated), and it creates ref and object files inside linked
// directories. A workspace can write a worktree's admin directory, refs and objects, so a symlink there
// would make the daemon's Git write into any file the daemon can write. Refuse to run Git while one is
// present; Git itself never creates them.
async function plantedLink(gitDir: string, commonDir: string): Promise<string | undefined> {
  const entries = async (directory: string) => (await readdir(directory).catch(() => [] as string[])).map((name) => join(directory, name));
  const isLink = async (path: string) => (await lstat(path).catch(() => undefined))?.isSymbolicLink() ?? false;
  // Directories Git never writes through in place (hooks, attributes, submodule and other worktrees'
  // metadata) may legitimately be links, as dotfile managers make them.
  const skipped = new Set(["hooks", "info", "modules", "worktrees"].map((name) => join(gitDir, name)));
  const flat = [
    ...(await entries(gitDir)).filter((path) => !skipped.has(path)),
    ...(await Promise.all(["rebase-merge", "rebase-apply", "sequencer"].map((name) => entries(join(gitDir, name))))).flat(),
    ...await entries(join(commonDir, "objects")),
    ...await entries(join(commonDir, "objects", "pack")),
    ...await entries(join(commonDir, "objects", "info")),
  ];
  for (const path of flat) if (await isLink(path)) return path;
  // Every level of the reflog and ref trees.
  const walk = async (directory: string): Promise<string | undefined> => {
    for (const path of await entries(directory)) {
      const entry = await lstat(path).catch(() => undefined);
      if (entry?.isSymbolicLink()) return path;
      if (entry?.isDirectory()) {
        const found = await walk(path);
        if (found) return found;
      }
    }
    return undefined;
  };
  for (const directory of new Set([join(gitDir, "logs"), join(commonDir, "logs"), join(commonDir, "refs")])) {
    if (await isLink(directory)) return directory;
    const found = await walk(directory);
    if (found) return found;
  }
  return undefined;
}

// Command-line overrides for this repository, from one read of its effective configuration.
async function overrides(cwd: string, location: string[], allowProtocols: readonly string[], expectedCommonDir?: string, noPrograms = false, isolatedConfig = false) {
  const listing = await run(cwd, [...fixed, ...location, "config", "--list", "--show-scope", "--includes", "-z"], { timeoutMs: 10_000 });
  // With -z, each entry is "<scope>\0<key>\n<value>\0" (no newline and value for a bare boolean).
  const tokens = listing.split("\0");
  const entries: Entry[] = [];
  for (let index = 0; index + 1 < tokens.length; index += 2) {
    const record = tokens[index + 1]!;
    const newline = record.indexOf("\n");
    const key = newline < 0 ? record : record.slice(0, newline);
    entries.push({ scope: tokens[index]!, key, lower: key.toLowerCase(), value: newline < 0 ? "" : record.slice(newline + 1) });
  }
  const local = entries.filter(({ scope }) => scope === "local" || scope === "worktree");
  const trusted = entries.filter(({ scope }) => scope === "global" || scope === "system");
  // Programs are trusted only for a repository the caller identified itself: Git's own answer comes
  // from metadata files (commondir, .git) a workspace can rewrite to point at a repository it planted.
  let known: Record<string, string[]> = {};
  // Without an explicit --git-dir a failed lookup means no repository, and the Git command fails too.
  const dirs = await run(cwd, [...fixed, ...location, "rev-parse", "--absolute-git-dir", "--path-format=absolute", "--git-common-dir"],
    { timeoutMs: 10_000 }).catch((error) => { if (location.length) throw error; return ""; });
  const [gitDir, commonDirectory] = dirs.split("\n");
  if (gitDir && commonDirectory) {
    const planted = await plantedLink(gitDir, commonDirectory);
    if (planted) throw new Error(`${planted} is a symlink in Git metadata a workspace can write; not running Git there. Check it and remove it on the daemon.`);
  }
  if (expectedCommonDir) {
    const commonDir = await run(cwd, [...fixed, ...location, "rev-parse", "--path-format=absolute", "--git-common-dir"], { timeoutMs: 10_000 });
    if (await realpath(commonDir).catch(() => commonDir) !== expectedCommonDir) {
      throw new Error(`The Git metadata of ${cwd} points at another repository; not running Git there.`);
    }
    if (!noPrograms) known = await trustedPrograms(expectedCommonDir, local);
  }
  const out: string[] = [];
  const pinned = new Set<string>();
  for (const { key, lower } of noPrograms ? [...local, ...trusted.filter(({ lower }) => toolPrograms.some((pattern) => pattern.test(lower)))] : local) {
    if (pinned.has(lower)) continue;
    if (toolPrograms.some((pattern) => pattern.test(lower))) {
      const values = local.filter((entry) => entry.lower === lower).map((entry) => entry.value);
      if (JSON.stringify(values) === JSON.stringify(known[lower] ?? null)) continue;
      out.push("-c", `${key}=`);
      if (lower.startsWith("filter.")) out.push("-c", `${key.slice(0, key.lastIndexOf("."))}.required=false`);
    } else if (/^hook\./.test(lower)) {
      const name = key.slice(0, key.lastIndexOf("."));
      out.push("-c", `${name}.command=`, "-c", `${name}.event=`, "-c", `${name}.enabled=false`);
    } else if (/^credential\..*helper$/.test(lower)) {
      out.push("-c", `${key}=`);
    } else if (/^protocol\..+\.allow$/.test(lower)) {
      const name = lower.slice("protocol.".length, -".allow".length);
      out.push("-c", `${key}=${allowProtocols.includes(name) ? "always" : "never"}`);
    } else if (/^http\./.test(lower)) {
      const pin = httpPins[lower.slice(lower.lastIndexOf(".") + 1)];
      if (pin !== undefined) out.push("-c", `${key}=${pin}`);
    } else if (executing.some((pattern) => pattern.test(lower))) {
      if (/\.uploadpack$/.test(lower)) out.push("-c", `${key}=git-upload-pack`);
      else if (/\.receivepack$/.test(lower)) out.push("-c", `${key}=git-receive-pack`);
      else if (lower !== "core.sshcommand") out.push("-c", `${key}=`);
    } else {
      continue;
    }
    pinned.add(lower);
  }
  // The daemon's SSH command, only when the repository sets one (otherwise Git's own choice stands).
  if (isolatedConfig || local.some(({ lower }) => lower === "core.sshcommand")) {
    const own = trusted.filter(({ lower }) => lower === "core.sshcommand").at(-1)?.value;
    out.push("-c", `core.sshCommand=${own ?? "ssh"}`);
  }
  // The generic reset clears scoped helpers too. Replay trusted entries in Git's original order,
  // including empty values that reset the helper list for matching URLs.
  out.push("-c", "credential.helper=", ...trusted.filter(({ lower }) => /^credential\.(?:.+\.)?helper$/.test(lower))
    .flatMap(({ key, value }) => ["-c", `${key}=${value}`]));
  if (isolatedConfig) {
    // Path-aware daemon helpers need the same lookup context after system/global config is hidden.
    // Preserve trusted URL scopes and their order without importing the rest of the config.
    out.push(...trusted.filter(({ lower }) => /^credential\.(?:.+\.)?usehttppath$/.test(lower))
      .flatMap(({ key, value }) => ["-c", `${key}=${value}`]));
    out.push("-c", "http.followRedirects=false");
  }
  for (const name of allowProtocols) out.push("-c", `protocol.${name}.allow=always`);
  // TLS trust from the daemon's own configuration, else the system bundle; environment beats any file.
  const caInfo = trusted.filter(({ lower }) => lower === "http.sslcainfo").at(-1)?.value ?? systemBundle;
  const caPath = trusted.filter(({ lower }) => lower === "http.sslcapath").at(-1)?.value ?? systemCaPath;
  // The environment beats every file, but also the daemon's own per-host CA settings; when it has
  // some, pin each CA key on the command line instead.
  const perHostCa = trusted.filter(({ lower }) => /^http\..+\.sslca(info|path)$/.test(lower));
  let env: NodeJS.ProcessEnv = {};
  if (!perHostCa.length) {
    env = { ...(caInfo && { GIT_SSL_CAINFO: caInfo }), ...(caPath && { GIT_SSL_CAPATH: caPath }) };
  } else {
    if (caInfo) out.push("-c", `http.sslCAInfo=${caInfo}`);
    if (caPath) out.push("-c", `http.sslCAPath=${caPath}`);
    for (const { key, lower } of local.filter(({ lower }) => /^http\..+\.sslca(info|path)$/.test(lower))) {
      const generic = lower.endsWith("info") ? caInfo : caPath;
      if (generic && !perHostCa.some((entry) => entry.lower === lower)) out.push("-c", `${key}=${generic}`);
    }
    for (const { key, value } of perHostCa) out.push("-c", `${key}=${value}`);
  }
  const proxy = trusted.filter(({ lower }) => lower === "http.proxy").at(-1)?.value ?? "";
  out.push("-c", `http.proxy=${proxy}`);
  return { args: out, env, local, trusted };
}

export type SafeGitOptions = Options & {
  // Transports allowed beyond https and ssh (file:// only where the caller fixed the URL itself).
  allowProtocols?: readonly string[];
  // The repository's common Git directory as the daemon knows it. Required to trust the
  // repository's own filter, diff, merge and LFS programs; the call fails if Git resolves another.
  commonDir?: string;
  noPrograms?: boolean;
  // New private repositories use only the daemon transport pins, including its credential helpers.
  isolatedConfig?: boolean;
};

// Paths whose common Git directory the daemon established itself (a project's checkout and the
// reservations prepared from it), so calls there are verified and may trust its tool programs.
const known = new Map<string, string>();
export function knowRepository(path: string, commonDir: string) {
  known.set(path, commonDir);
}

export async function runSafeGit(cwd: string, args: string[], options: SafeGitOptions = {}) {
  // Leading --git-dir/--work-tree options select the repository; the configuration read uses them too.
  let split = 0;
  while (["--git-dir", "--work-tree"].includes(args[split] ?? "")) split += 2;
  const location = args.slice(0, split);
  const allowProtocols = options.allowProtocols ?? [];
  const { args: pins, env } = await overrides(cwd, location, allowProtocols, options.commonDir ?? known.get(cwd), options.noPrograms, options.isolatedConfig);
  // Git checks this list after URL rewrites and ahead of per-protocol settings at every config scope.
  const transports = ["https", "ssh", ...allowProtocols].join(":");
  return run(cwd, [...fixed, ...pins, ...location, ...args.slice(split)], {
    ...options,
    env: { ...env, ...options.env, GIT_ALLOW_PROTOCOL: transports,
      ...(options.isolatedConfig && { GIT_CONFIG_NOSYSTEM: "1", GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_COUNT: "0", GIT_CONFIG_PARAMETERS: "" }) },
  });
}

// The repository's local configuration, read the same hardened way (used to refuse unsafe fetches).
export async function localGitConfig(cwd: string, location: string[] = []) {
  return (await overrides(cwd, location, [])).local;
}

// The caller can read daemon-only policy without accepting repository or command-scope entries.
export async function daemonGitConfigValues(cwd: string, key: string) {
  return (await overrides(cwd, [], [])).trusted.filter((entry) => entry.key === key).map(({ value }) => value);
}

export const trustFileName = (paseoHome: string) => join(paseoHome, "worktrees", ".sandbox-reservations", "git-trust.json");

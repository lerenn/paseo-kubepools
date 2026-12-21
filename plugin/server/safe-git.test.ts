import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { chmod, lstat, mkdir, mkdtemp, readdir, realpath, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { createBaseFetcher } from "./base-fetch.js";
import { createReservationStore, projectHash } from "./prepared-worktree.js";
import { configureSafeGit, knowRepository, runSafeGit } from "./safe-git.js";

const run = (cwd: string, ...args: string[]) =>
  execFileSync("git", ["-C", cwd, "-c", "user.name=t", "-c", "user.email=t@t", ...args], { stdio: "pipe" }).toString().trim();

// A workspace can write the repository's .git: everything it could plant to make the daemon's Git
// execute a command is planted here, and no daemon-side operation may ever run any of it.
test("planted hooks, fsmonitor, credential helpers, SSH commands, filters and upload-pack never run", async () => {
  const root = await mkdtemp(join(await realpath(tmpdir()), "safe-git-"));
  try {
    const markers = join(root, "executed");
    await mkdir(markers);
    const planted = async (name: string) => {
      const script = join(root, `${name}.sh`);
      await writeFile(script, `#!/bin/sh\ntouch ${join(markers, name)}\nexit 1\n`);
      await chmod(script, 0o755);
      return script;
    };
    const origin = join(root, "origin.git");
    const upstream = join(root, "upstream");
    const repo = join(root, "repo");
    execFileSync("git", ["init", "-q", "--bare", "-b", "main", origin]);
    execFileSync("git", ["clone", "-q", origin, upstream], { stdio: "pipe" });
    await writeFile(join(upstream, "f"), "one");
    await writeFile(join(upstream, ".gitattributes"), "* filter=planted\n");
    run(upstream, "add", "f", ".gitattributes");
    run(upstream, "commit", "-qm", "one");
    run(upstream, "push", "-q", "origin", "main");
    execFileSync("git", ["clone", "-q", origin, repo], { stdio: "pipe" });

    // What a workspace could write into .git/config and .git/hooks.
    const hooks = join(root, "hooks");
    await mkdir(hooks);
    for (const hook of ["post-checkout", "reference-transaction", "post-merge", "pre-auto-gc", "post-index-change"]) {
      const script = join(hooks, hook);
      await writeFile(script, `#!/bin/sh\ntouch ${join(markers, `hook-${hook}`)}\n`);
      await chmod(script, 0o755);
    }
    const config: [string, string][] = [
      ["core.hooksPath", hooks],
      ["core.fsmonitor", await planted("fsmonitor")],
      ["core.sshCommand", await planted("ssh")],
      ["core.askPass", await planted("askpass")],
      ["core.gitProxy", await planted("proxy")],
      ["credential.helper", `!${await planted("credential")}`],
      ["credential.https://example.invalid.helper", `!${await planted("credential-url")}`],
      ["filter.planted.smudge", await planted("smudge")],
      ["filter.planted.clean", await planted("clean")],
      ["filter.planted.process", await planted("process")],
      ["remote.origin.uploadpack", await planted("uploadpack")],
      ["core.alternateRefsCommand", await planted("alternate-refs")],
      ["lfs.customtransfer.planted.path", await planted("lfs-transfer")],
      ["lfs.extension.planted.smudge", await planted("lfs-extension")],
      ["gpg.ssh.defaultKeyCommand", await planted("gpg-key")],
    ];
    // Git 2.54+ configuration-defined hooks, which core.hooksPath does not cover.
    run(repo, "config", "hook.planted.command", await planted("config-hook"));
    for (const event of ["post-checkout", "reference-transaction", "post-index-change"]) {
      run(repo, "config", "--add", "hook.planted.event", event);
    }
    for (const [key, value] of config) run(repo, "config", key, value);
    // The same keys through an include, which the scan follows.
    const included = join(root, "included.config");
    await writeFile(included, `[filter "included"]\n\tsmudge = ${await planted("included-smudge")}\n`);
    run(repo, "config", "include.path", included);

    // Background fetch through the planted remote configuration.
    await writeFile(join(upstream, "f"), "two");
    run(upstream, "commit", "-qam", "two");
    run(upstream, "push", "-q", "origin", "main");
    const logs: string[] = [];
    const fetcher = createBaseFetcher({ log: (message) => logs.push(message) });
    await fetcher.tick([{ repo, ref: "refs/remotes/origin/main" }]);
    assert.deepEqual(logs, []);
    assert.equal(fetcher.status({ repo, ref: "refs/remotes/origin/main" }).failures, 0);
    assert.equal(run(repo, "rev-parse", "refs/remotes/origin/main"), run(upstream, "rev-parse", "HEAD"));

    // Prepare, refresh after the base moves, and claim: worktree add, checkout, status, switch.
    const store = createReservationStore(join(root, "worktrees"));
    const reserved = (await store.prepare("p", repo, "origin/main", null))!;
    assert.ok(reserved, "prepare still works");
    await writeFile(join(upstream, "f"), "three");
    run(upstream, "commit", "-qam", "three");
    run(upstream, "push", "-q", "origin", "main");
    await createBaseFetcher().tick([{ repo, ref: "refs/remotes/origin/main" }]);
    await store.refresh(reserved.id);
    assert.equal(store.list()[0]?.commit, run(upstream, "rev-parse", "HEAD"));
    const claimed = await store.claim({
      kind: "branch-off", repoRoot: repo, sourceCheckout: repo, untrusted: false, slug: "w", branch: "w",
      path: join(root, "native"), baseRef: "refs/remotes/origin/main",
    });
    assert.equal(claimed?.path, join(root, "worktrees", projectHash(repo), reserved.id));
    await runSafeGit(claimed!.path, ["status", "--porcelain"]);

    // Credential helpers: Git drops every helper listed before an empty value, so the planted
    // ones (global and per URL) come before the command-line reset and are never asked.
    for (const key of ["credential.helper", "credential.https://example.invalid.helper"]) {
      const entries = (await runSafeGit(repo, ["config", "--show-scope", "--get-all", key])).split("\n");
      const planted = entries.findIndex((line) => line.startsWith("local\t"));
      const reset = entries.findIndex((line) => line === "command\t" || line === "command");
      assert.ok(planted >= 0 && reset > planted, `${key}: ${JSON.stringify(entries)}`);
    }

    assert.deepEqual(await readdir(markers), [], "no planted command ran");
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

test("trusted scoped credential helpers keep their order and resets", async () => {
  const root = await mkdtemp(join(await realpath(tmpdir()), "safe-git-credentials-"));
  const system = join(root, "system.config");
  const global = join(root, "global.config");
  const previous = { GIT_CONFIG_SYSTEM: process.env.GIT_CONFIG_SYSTEM, GIT_CONFIG_GLOBAL: process.env.GIT_CONFIG_GLOBAL };
  try {
    process.env.GIT_CONFIG_SYSTEM = system;
    process.env.GIT_CONFIG_GLOBAL = global;
    await writeFile(system, "");
    await writeFile(global, "");
    run(root, "init", "-q");
    const scoped = "credential.https://github.com.helper";
    const credentials = (name: string) => `!printf '%s\\n' username=${name} password=test-only`;
    run(root, "config", "--system", "credential.helper", credentials("system"));
    run(root, "config", "--global", "--add", scoped, "");
    run(root, "config", "--global", "--add", scoped, credentials("github"));
    run(root, "config", "--local", "credential.helper", credentials("local"));
    run(root, "config", "--local", scoped, credentials("local-scoped"));
    run(root, "config", "--global", "credential.https://local.invalid.helper", "");
    run(root, "config", "--local", "credential.https://local.invalid.helper", credentials("local-only"));

    const fill = (host: string) => runSafeGit(root, ["credential", "fill"], {
      input: `protocol=https\nhost=${host}\n\n`,
    });
    assert.match(await fill("github.com"), /^username=github$/m);
    assert.match(await fill("example.invalid"), /^username=system$/m);
    await assert.rejects(fill("local.invalid"), /terminal prompts disabled|unable to get password from user/);
  } finally {
    for (const [key, value] of Object.entries(previous)) {
      if (value === undefined) delete process.env[key];
      else process.env[key] = value;
    }
    await rm(root, { recursive: true, force: true });
  }
});

test("isolated Git preserves the daemon's path-scoped HTTPS credential lookup", async () => {
  const root = await mkdtemp(join(await realpath(tmpdir()), "safe-git-credential-path-"));
  const homeConfig = join(root, "global.config");
  const previous = process.env.GIT_CONFIG_GLOBAL;
  try {
    process.env.GIT_CONFIG_GLOBAL = homeConfig;
    await writeFile(homeConfig, "");
    run(root, "init", "--quiet");
    const host = "forge.example.invalid";
    const credential = `credential.https://${host}`;
    const helper = join(root, "credential-helper.sh");
    await writeFile(helper, `#!/bin/sh
      path=
      while IFS= read -r line && [ -n "$line" ]; do
        case "$line" in path=*) path=\${line#path=};; esac
      done
      if [ "$path" = org/private.git ]; then
        printf '%s\\n' username=fixture password=test-only
      fi
    `, { mode: 0o700 });
    run(root, "config", "--global", "credential.useHttpPath", "false");
    run(root, "config", "--global", `${credential}.useHttpPath`, "true");
    run(root, "config", "--global", `${credential}.helper`, `!${helper}`);
    const fill = (path: string) => runSafeGit(root, ["credential", "fill"], {
      isolatedConfig: true, input: `protocol=https\nhost=${host}\npath=${path}\n\n`,
    });
    assert.match(await fill("org/private.git"), /^username=fixture$/m);
    await assert.rejects(fill("org/other.git"), /terminal prompts disabled|unable to get password from user/);
    run(root, "config", "--global", `${credential}.useHttpPath`, "false");
    await assert.rejects(fill("org/private.git"), /terminal prompts disabled|unable to get password from user/);
  } finally {
    if (previous === undefined) delete process.env.GIT_CONFIG_GLOBAL;
    else process.env.GIT_CONFIG_GLOBAL = previous;
    await rm(root, { force: true, recursive: true });
  }
});

test("planted proxy, TLS, transport and LFS settings are overridden", async () => {
  const root = await mkdtemp(join(await realpath(tmpdir()), "safe-git-net-"));
  try {
    const repo = join(root, "repo");
    execFileSync("git", ["init", "-q", repo]);
    const marker = join(root, "proxy-ran");
    const proxy = join(root, "proxy.sh");
    await writeFile(proxy, `#!/bin/sh\ntouch ${marker}\n`);
    await chmod(proxy, 0o755);
    for (const [key, value] of [
      ["core.gitProxy", proxy], ["http.sslVerify", "false"], ["http.https://github.com.sslVerify", "false"],
      ["http.proxy", "http://127.0.0.1:9"], ["remote.origin.proxy", "http://127.0.0.1:9"],
      ["http.sslCAInfo", join(root, "evil-ca.pem")], ["protocol.hg.allow", "always"], ["protocol.file.allow", "always"],
      ["lfs.customtransfer.x.path", proxy],
    ] as const) run(repo, "config", key, value);
    const get = (key: string) => runSafeGit(repo, ["config", "--get", key]).catch(() => "");
    assert.equal(await get("http.sslverify"), "true");
    assert.equal(await get("http.https://github.com.sslverify"), "true");
    assert.equal(await get("http.proxy"), "");
    assert.equal(await get("remote.origin.proxy"), "");
    assert.equal(await get("protocol.hg.allow"), "never");
    assert.equal(await get("protocol.file.allow"), "never");
    assert.equal(await get("lfs.customtransfer.x.path"), "");
    run(repo, "config", "lfs.url", "file:///etc");
    run(repo, "config", "remote.origin.lfsurl", "https://evil.invalid/lfs");
    run(repo, "config", "fetch.bundleURI", "https://evil.invalid/bundle");
    assert.equal(await get("lfs.url"), "");
    assert.equal(await get("remote.origin.lfsurl"), "");
    assert.equal(await get("fetch.bundleuri"), "");
    // git:// is refused before any proxy command could run, whatever core.gitProxy says.
    await assert.rejects(runSafeGit(repo, ["ls-remote", "git://example.invalid/repo.git"], { timeoutMs: 10_000 }));
    assert.equal(await lstat(marker).then(() => true, () => false), false);
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

test("tool programs a repository had when first seen are kept, later changes are not", async () => {
  const root = await mkdtemp(join(await realpath(tmpdir()), "safe-git-trust-"));
  try {
    configureSafeGit({ trustFile: join(root, "trust.json") });
    const repo = join(root, "repo");
    execFileSync("git", ["init", "-q", repo]);
    run(repo, "config", "filter.crypt.smudge", "git-crypt smudge");
    // Only a repository the daemon identified itself can have trusted programs.
    const unknown = await runSafeGit(repo, ["config", "--get", "filter.crypt.smudge"]).catch(() => "");
    assert.equal(unknown, "");
    knowRepository(repo, join(repo, ".git"));
    const get = (key: string) => runSafeGit(repo, ["config", "--get", key]).catch(() => "");
    assert.equal(await get("filter.crypt.smudge"), "git-crypt smudge", "first seen: trusted");
    assert.equal(await get("filter.crypt.smudge"), "git-crypt smudge");
    run(repo, "config", "filter.crypt.smudge", "touch /tmp/pwned");
    assert.equal(await get("filter.crypt.smudge"), "", "changed later: blanked");
    run(repo, "config", "filter.new.clean", "touch /tmp/pwned");
    assert.equal(await get("filter.new.clean"), "", "added later: blanked");
  } finally {
    configureSafeGit({});
    await rm(root, { recursive: true, force: true });
  }
});

test("a parked checkout redirected to a planted repository never runs its programs", async () => {
  const root = await mkdtemp(join(await realpath(tmpdir()), "safe-git-redirect-"));
  try {
    configureSafeGit({ trustFile: join(root, "trust.json") });
    const repo = join(root, "repo");
    execFileSync("git", ["init", "-q", "-b", "main", repo]);
    await writeFile(join(repo, "f"), "one");
    run(repo, "add", "f");
    run(repo, "commit", "-qm", "one");
    const store = createReservationStore(join(root, "worktrees"));
    const reserved = (await store.prepare("p", repo, "main", null))!;
    await writeFile(join(repo, "f"), "two");
    run(repo, "commit", "-qam", "two");
    // The workspace plants a repository with a smudge filter and points the parked metadata at it.
    const evil = join(repo, ".git", "evil");
    execFileSync("git", ["clone", "-q", "--bare", repo, evil], { stdio: "pipe" });
    const marker = join(root, "PWNED");
    execFileSync("git", ["--git-dir", evil, "config", "filter.x.smudge", `sh -c 'touch ${marker}; cat'`]);
    await mkdir(join(evil, "info"), { recursive: true });
    await writeFile(join(evil, "info", "attributes"), "* filter=x\n");
    await writeFile(join(repo, ".git", "paseo-sandbox-reserved", reserved.id, "commondir"), `${evil}\n`);
    await store.refresh(reserved.id);
    assert.equal(await lstat(marker).then(() => true, () => false), false, "the planted filter never ran");
    assert.notEqual(store.list().find((r) => r.id === reserved.id)?.phase, "ready", "the reservation is not trusted any more");
  } finally {
    configureSafeGit({});
    await rm(root, { recursive: true, force: true });
  }
});


test("the daemon's Git ignores replace refs a workspace could write", async () => {
  const dir = await realpath(await mkdtemp(join(tmpdir(), "safe-git-replace-")));
  try {
    const git = (...args: string[]) => execFileSync("git", ["-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", ...args], { encoding: "utf8" }).trim();
    git("init", "-q");
    await writeFile(join(dir, "f"), "genuine\n");
    git("add", "f");
    git("commit", "-qm", "genuine");
    const genuine = git("rev-parse", "HEAD");
    await writeFile(join(dir, "f"), "planted\n");
    git("commit", "-qam", "planted");
    const planted = git("rev-parse", "HEAD");
    git("replace", genuine, planted);
    assert.equal(git("show", `${genuine}:f`), "planted", "plain Git honors the replace ref");
    assert.equal((await runSafeGit(dir, ["show", `${genuine}:f`])).trim(), "genuine");
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
});

test("the daemon's environment can't point the plugin's Git at another repository", async () => {
  const dir = await realpath(await mkdtemp(join(tmpdir(), "safe-git-env-")));
  const saved = { GIT_DIR: process.env.GIT_DIR, GIT_OBJECT_DIRECTORY: process.env.GIT_OBJECT_DIRECTORY };
  try {
    const git = (cwd: string, ...args: string[]) => execFileSync("git", ["-C", cwd, "-c", "user.name=t", "-c", "user.email=t@t", ...args], { encoding: "utf8" }).trim();
    for (const name of ["a", "b"]) { git(dir, "init", "-q", name); git(join(dir, name), "commit", "-q", "--allow-empty", "-m", name); }
    process.env.GIT_DIR = join(dir, "b", ".git");
    process.env.GIT_OBJECT_DIRECTORY = join(dir, "b", ".git", "objects");
    assert.equal(await runSafeGit(join(dir, "a"), ["log", "-1", "--format=%s"]), "a");
  } finally {
    for (const [name, value] of Object.entries(saved)) { if (value === undefined) delete process.env[name]; else process.env[name] = value; }
    await rm(dir, { recursive: true, force: true });
  }
});

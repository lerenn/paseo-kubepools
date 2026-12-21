import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { lstat, mkdtemp, realpath, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { createBaseFetcher } from "./base-fetch.js";

const run = (cwd: string, ...args: string[]) =>
  execFileSync("git", ["-C", cwd, "-c", "user.name=t", "-c", "user.email=t@t", ...args], { stdio: "pipe" }).toString().trim();
const exists = (path: string) => lstat(path).then(() => true, () => false);

async function fixture() {
  const root = await mkdtemp(join(await realpath(tmpdir()), "base-fetch-"));
  const origin = join(root, "origin.git");
  const upstream = join(root, "upstream");
  const repo = join(root, "repo");
  execFileSync("git", ["init", "-q", "--bare", "-b", "main", origin]);
  execFileSync("git", ["clone", "-q", origin, upstream], { stdio: "pipe" });
  const push = async (branch: string, content: string) => {
    run(upstream, "checkout", "-q", "-B", branch);
    await writeFile(join(upstream, "f"), content);
    run(upstream, "add", "f");
    run(upstream, "commit", "-qm", content);
    run(upstream, "push", "-q", "origin", branch);
    return run(upstream, "rev-parse", "HEAD");
  };
  await push("other", "other-1");
  await push("main", "one");
  execFileSync("git", ["clone", "-q", origin, repo], { stdio: "pipe" });
  run(repo, "fetch", "-q", "origin", "other");
  return { root, origin, upstream, repo, push, cleanup: () => rm(root, { recursive: true, force: true }) };
}

test("fetches only the reserved base's remote-tracking ref, and nothing into any worktree", async () => {
  const f = await fixture();
  try {
    const moved: string[] = [];
    const fetcher = createBaseFetcher({ onMoved: ({ ref }) => moved.push(ref) });
    const before = {
      main: run(f.repo, "rev-parse", "main"), other: run(f.repo, "rev-parse", "refs/remotes/origin/other"),
      head: run(f.repo, "rev-parse", "HEAD"), status: run(f.repo, "status", "--porcelain"),
    };
    const newMain = await f.push("main", "two");
    await f.push("other", "other-2");
    run(f.upstream, "tag", "v1");
    run(f.upstream, "push", "-q", "origin", "v1");

    await rm(join(f.repo, ".git", "FETCH_HEAD"), { force: true });
    await fetcher.tick([{ repo: f.repo, ref: "refs/remotes/origin/main" }]);
    assert.equal(run(f.repo, "rev-parse", "refs/remotes/origin/main"), newMain);
    assert.deepEqual(moved, ["refs/remotes/origin/main"]);
    // Nothing else moved: local branch, checkout, other remote refs, tags, FETCH_HEAD.
    assert.equal(run(f.repo, "rev-parse", "main"), before.main);
    assert.equal(run(f.repo, "rev-parse", "HEAD"), before.head);
    assert.equal(run(f.repo, "status", "--porcelain"), before.status);
    assert.equal(run(f.repo, "rev-parse", "refs/remotes/origin/other"), before.other);
    assert.equal(run(f.repo, "tag", "--list"), "");
    assert.equal(await exists(join(f.repo, ".git", "FETCH_HEAD")), false);

    // Not due again until the interval passes; nothing new means no callback.
    await fetcher.tick([{ repo: f.repo, ref: "refs/remotes/origin/main" }]);
    assert.deepEqual(moved, ["refs/remotes/origin/main"]);
  } finally {
    await f.cleanup();
  }
});

test("a local-branch base is never fetched", async () => {
  const f = await fixture();
  try {
    const calls: string[][] = [];
    const fetcher = createBaseFetcher({
      git: async (_repo, args) => { calls.push(args); return args[0] === "remote" ? "origin" : ""; },
    });
    await fetcher.tick([{ repo: f.repo, ref: "refs/heads/main" }]);
    assert.deepEqual(calls, [], "a local-branch base runs no Git command at all");
    assert.equal(fetcher.status({ repo: f.repo, ref: "refs/heads/main" }).next, Number.POSITIVE_INFINITY);
  } finally {
    await f.cleanup();
  }
});

test("an unreachable remote backs off, logs once and recovers", async () => {
  const f = await fixture();
  try {
    let clock = 1_000_000;
    const logs: string[] = [];
    const fetcher = createBaseFetcher({
      now: () => clock, random: () => 0.5, intervalMs: 1_000, jitterMs: 0, maxBackoffMs: 5_000, log: (m) => logs.push(m),
    });
    const target = { repo: f.repo, ref: "refs/remotes/origin/main" };
    // The remote becomes unreachable (same URL).
    execFileSync("mv", [f.origin, f.origin + ".away"]);
    await fetcher.tick([target]);
    assert.equal(fetcher.status(target).failures, 1);
    assert.equal(fetcher.status(target).next, clock + 2_000);
    clock += 2_000;
    await fetcher.tick([target]);
    assert.equal(fetcher.status(target).next, clock + 4_000);
    clock += 4_000;
    await fetcher.tick([target]);
    assert.equal(fetcher.status(target).next, clock + 5_000, "capped");
    assert.equal(logs.length, 1, "logged once per state change");
    // Back online.
    execFileSync("mv", [f.origin + ".away", f.origin]);
    const newMain = await f.push("main", "two");
    clock += 5_000;
    await fetcher.tick([target]);
    assert.equal(fetcher.status(target).failures, 0);
    assert.equal(run(f.repo, "rev-parse", "refs/remotes/origin/main"), newMain);
    assert.equal(logs.length, 2);
  } finally {
    await f.cleanup();
  }
});

test("a reserved checkout follows a fetched base through the planner's refresh", async () => {
  const f = await fixture();
  try {
    const { createReservationStore } = await import("./prepared-worktree.js");
    const store = createReservationStore(join(f.root, "worktrees"));
    const reserved = (await store.prepare("p", f.repo, "origin/main", null))!;
    assert.equal(reserved.ref, "refs/remotes/origin/main");
    const newMain = await f.push("main", "two");
    let movedRef = "";
    const fetcher = createBaseFetcher({ onMoved: ({ ref }) => { movedRef = ref; } });
    await fetcher.tick([{ repo: f.repo, ref: reserved.ref }]);
    assert.equal(movedRef, reserved.ref);
    await store.refresh(reserved.id);
    assert.deepEqual(store.list().map((r) => [r.id, r.phase, r.commit]), [[reserved.id, "ready", newMain]]);
  } finally {
    await f.cleanup();
  }
});

test("never writes through a symbolic remote-tracking ref or a configured refmap, even with a mirror remote", async () => {
  const f = await fixture();
  try {
    const target = { repo: f.repo, ref: "refs/remotes/origin/main" };
    const main = run(f.repo, "rev-parse", "main");
    await f.push("main", "two");
    // A symbolic remote-tracking ref pointing at the checked-out branch is skipped.
    run(f.repo, "symbolic-ref", "refs/remotes/origin/main", "refs/heads/main");
    await createBaseFetcher().tick([target]);
    assert.equal(run(f.repo, "rev-parse", "main"), main);
    assert.equal(run(f.repo, "symbolic-ref", "refs/remotes/origin/main"), "refs/heads/main");
    run(f.repo, "symbolic-ref", "--delete", "refs/remotes/origin/main");
    run(f.repo, "update-ref", "refs/remotes/origin/main", main);
    // A configured mapping onto local branches (including the checked-out one) and mirror mode.
    run(f.repo, "branch", "keep", main);
    run(f.repo, "config", "--add", "remote.origin.fetch", "+refs/heads/main:refs/heads/keep");
    run(f.repo, "config", "--add", "remote.origin.fetch", "+refs/heads/main:refs/heads/main");
    run(f.repo, "config", "remote.origin.mirror", "true");
    const fetcher = createBaseFetcher();
    await fetcher.tick([target]);
    assert.equal(fetcher.status(target).failures, 0);
    assert.equal(run(f.repo, "rev-parse", "refs/remotes/origin/main"), run(f.upstream, "rev-parse", "main"));
    assert.equal(run(f.repo, "rev-parse", "keep"), main);
    assert.equal(run(f.repo, "rev-parse", "main"), main);
  } finally {
    await f.cleanup();
  }
});

test("uses the daemon's own SSH command, never a repository one, and logs Git's reason", async () => {
  const f = await fixture();
  const previous = process.env.GIT_CONFIG_GLOBAL;
  try {
    const script = async (name: string) => {
      const path = join(f.root, `${name}.sh`);
      await writeFile(path, `#!/bin/sh\ntouch ${join(f.root, name)}\necho "Permission denied (publickey)." >&2\nexit 255\n`, { mode: 0o755 });
      return path;
    };
    const global = join(f.root, "global.gitconfig");
    await writeFile(global, `[core]\n\tsshCommand = ${await script("daemon-ssh")}\n`);
    process.env.GIT_CONFIG_GLOBAL = global;
    run(f.repo, "config", "core.sshCommand", await script("repository-ssh"));
    run(f.repo, "remote", "set-url", "origin", "ssh://git@example.invalid/repo.git");
    const logs: string[] = [];
    await createBaseFetcher({ log: (m) => logs.push(m) }).tick([{ repo: f.repo, ref: "refs/remotes/origin/main" }]);
    assert.equal(await exists(join(f.root, "daemon-ssh")), true, "the daemon's core.sshCommand was used");
    assert.equal(await exists(join(f.root, "repository-ssh")), false, "a repository core.sshCommand never runs");
    assert.equal(logs.length, 1);
    assert.match(logs[0]!, /Could not read from remote repository/);
  } finally {
    if (previous === undefined) delete process.env.GIT_CONFIG_GLOBAL;
    else process.env.GIT_CONFIG_GLOBAL = previous;
    await f.cleanup();
  }
});

test("older Git without --no-write-fetch-head still fetches", async () => {
  const calls: string[][] = [];
  const fetcher = createBaseFetcher({
    localConfig: async () => [{ lower: "remote.origin.url", value: "https://example.invalid/r.git" }],
    git: async (_repo, args) => {
      calls.push(args);
      if (args[0] === "remote") return "origin";
      if (args[0] === "fetch" && args.includes("--no-write-fetch-head")) throw new Error("error: unknown option `no-write-fetch-head'");
      if (args[0] === "symbolic-ref") throw new Error("not symbolic");
      return args[0] === "rev-parse" ? String(calls.length) : "";
    },
  });
  const target = { repo: "/r", ref: "refs/remotes/origin/main" };
  await fetcher.tick([target]);
  const fetches = calls.filter((args) => args[0] === "fetch");
  assert.equal(fetches.length, 2);
  assert.ok(!fetches[1]!.includes("--no-write-fetch-head"));
  assert.equal(fetcher.status(target).failures, 0);
});

test("a remote URL changed after it was first seen, or rewritten with url.*, is never fetched", async () => {
  const f = await fixture();
  try {
    const target = { repo: f.repo, ref: "refs/remotes/origin/main" };
    const urlFile = join(f.root, "urls.json");
    const logs: string[] = [];
    await createBaseFetcher({ urlFile, log: (m: string) => logs.push(m) }).tick([target]);
    assert.equal(logs.length, 0, logs.join("\n"));
    // A workspace points the remote at another local repository.
    const other = join(f.root, "other.git");
    execFileSync("git", ["init", "-q", "--bare", other]);
    run(f.repo, "remote", "set-url", "origin", other);
    await createBaseFetcher({ urlFile, log: (m: string) => logs.push(m) }).tick([target]);
    assert.match(logs.at(-1)!, /remote URL changed since it was first seen/);
    run(f.repo, "remote", "set-url", "origin", f.origin);
    run(f.repo, "config", `url.${other}.insteadOf`, f.origin);
    await createBaseFetcher({ urlFile, log: (m: string) => logs.push(m) }).tick([target]);
    assert.match(logs.at(-1)!, /rewrites remote URLs/);
  } finally {
    await f.cleanup();
  }
});


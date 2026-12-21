import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { discoverSubmodules } from "./git.js";
import { resolveRepo } from "./repo.js";
import { createReservationStore } from "./prepared-worktree.js";

// A superproject with a submodule that has its own nested submodule, checked out in a linked worktree
// whose submodules are linked worktrees of the shared repositories in .git/modules, as
// `asdev worktree adopt` lays them out.
function superproject() {
  const dir = realpathSync(mkdtempSync(join(tmpdir(), "submodules-")));
  const env = { ...process.env, GIT_CONFIG_NOSYSTEM: "1", HOME: dir };
  const git = (cwd: string, ...args: string[]) => execFileSync("git", ["-C", cwd, "-c", "user.email=t@t", "-c", "user.name=t",
    "-c", "protocol.file.allow=always", ...args], { stdio: "pipe", env }).toString().trim();
  for (const name of ["nest", "sub", "main"]) git(dir, "init", "-q", "-b", "main", name);
  git(join(dir, "nest"), "commit", "-q", "--allow-empty", "-m", "n");
  git(join(dir, "sub"), "submodule", "add", "-q", join(dir, "nest"), "nest");
  git(join(dir, "sub"), "commit", "-q", "-m", "s");
  const main = join(dir, "main");
  git(main, "submodule", "add", "-q", join(dir, "sub"), "sub");
  git(main, "commit", "-q", "-m", "m");
  git(main, "submodule", "update", "-q", "--init", "--recursive");
  const wt = join(dir, "wt");
  git(main, "worktree", "add", "-q", "-b", "feat", wt);
  // Adopt: each submodule path becomes a worktree of the shared repository.
  const modules = join(main, ".git", "modules");
  git(dir, "--git-dir", join(modules, "sub"), "worktree", "add", "-q", "--detach", join(wt, "sub"), git(wt, "rev-parse", "HEAD:sub"));
  git(dir, "--git-dir", join(modules, "sub", "modules", "nest"), "worktree", "add", "-q", "--detach", join(wt, "sub", "nest"),
    git(join(wt, "sub"), "rev-parse", "HEAD:nest"));
  return { dir, main, wt, git };
}

test("submodule worktrees of the shared repositories are found recursively and verified", async () => {
  const { dir, main, wt, git } = superproject();
  const home = process.env.HOME;
  process.env.HOME = dir;
  try {
    const common = join(main, ".git");
    assert.deepEqual(await discoverSubmodules(wt, common), [
      { module: "sub", admin: "sub", checkout: join(wt, "sub") },
      { module: "sub/modules/nest", admin: "nest", checkout: join(wt, "sub", "nest") },
    ]);
    const repo = await resolveRepo(wt);
    assert.deepEqual(repo.git, { layout: "linked", admin: "wt", submodules: [
      { module: "sub", admin: "sub" }, { module: "sub/modules/nest", admin: "nest" },
    ] });
    // A checkout whose .git points at another workspace's admin directory, or outside .git/modules, is left out.
    const other = join(dir, "other");
    git(main, "worktree", "add", "-q", "--detach", other);
    git(dir, "--git-dir", join(common, "modules", "sub"), "worktree", "add", "-q", "--detach", join(other, "sub"), "HEAD");
    writeFileSync(join(wt, "sub", ".git"), `gitdir: ${join(common, "modules", "sub", "worktrees", "sub1")}\n`);
    assert.deepEqual(await discoverSubmodules(wt, common), []);
    writeFileSync(join(wt, "sub", ".git"), `gitdir: ${join(dir, "elsewhere", "worktrees", "sub")}\n`);
    assert.deepEqual(await discoverSubmodules(wt, common), []);
    // A .gitmodules path outside the workspace is ignored.
    writeFileSync(join(wt, ".gitmodules"), `[submodule "x"]\n\tpath = ../other/sub\n\turl = x\n`);
    assert.deepEqual(await discoverSubmodules(wt, common), []);
  } finally {
    process.env.HOME = home;
    rmSync(dir, { recursive: true, force: true });
  }
});

test("a reserved checkout prepares and retires nested submodule worktrees without touching the source", async () => {
  const { dir, main, git } = superproject();
  const home = process.env.HOME;
  process.env.HOME = dir;
  try {
    const origin = "git@example.test:demo/main";
    const sub = "git@example.test:demo/sub";
    const nest = "git@example.test:demo/nest";
    git(main, "config", "-f", ".gitmodules", "submodule.sub.url", sub);
    git(main, "config", "submodule.sub.url", sub);
    git(join(main, "sub"), "remote", "set-url", "origin", sub);
    git(join(main, "sub"), "config", "-f", ".gitmodules", "submodule.nest.url", nest);
    git(join(main, "sub"), "config", "submodule.nest.url", nest);
    git(join(main, "sub", "nest"), "remote", "set-url", "origin", nest);
    git(join(main, "sub"), "commit", "-qam", "network module URL");
    git(main, "commit", "-qam", "network module URLs");
    const store = createReservationStore(join(dir, "reservations"), {
      warmSetup: async () => ({ key: "fixture", origin, destinations: new Map() }),
      verifyOrigin: async () => "main",
    });
    const reservation = await store.prepare("project", main, "main", { connectionId: "demo", profile: "docker" });
    assert.ok(reservation);
    assert.deepEqual(reservation.submodules?.map(({ module }) => module), ["sub", "sub/modules/nest"]);
    await store.retire(reservation.id);
    assert.deepEqual(store.list(), []);
    assert.equal(git(join(main, "sub", "nest"), "rev-parse", "--show-toplevel"), join(main, "sub", "nest"));
  } finally {
    process.env.HOME = home;
    rmSync(dir, { recursive: true, force: true });
  }
});

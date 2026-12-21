import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { chmodSync, existsSync, linkSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, renameSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { gitLayout, prepareGitProtection } from "./git.js";
import { resolveRepo } from "./repo.js";
import { runSafeGit } from "./safe-git.js";

// A repository with a linked worktree, as a workspace shares it with the daemon.
function fixture() {
  const dir = realpathSync(mkdtempSync(join(tmpdir(), "git-protection-")));
  const env = { ...process.env, GIT_CONFIG_NOSYSTEM: "1", HOME: dir };
  const plain = (cwd: string, ...args: string[]) =>
    execFileSync("git", ["-C", cwd, "-c", "user.email=t@t", "-c", "user.name=t", ...args], { stdio: "pipe", env }).toString().trim();
  const main = join(dir, "main");
  mkdirSync(main);
  plain(main, "init", "-q", "-b", "trunk");
  writeFileSync(join(main, "file"), "one\n");
  plain(main, "add", "file");
  plain(main, "commit", "-q", "-m", "init");
  const wt = join(dir, "wt");
  plain(main, "worktree", "add", "-q", "-b", "feat", wt);
  const marker = (name: string) => join(dir, `ran-${name}`);
  const program = (name: string) => {
    const path = join(dir, `${name}.sh`);
    writeFileSync(path, `#!/bin/sh\ntouch '${marker(name)}'\ncat\n`);
    chmodSync(path, 0o755);
    return path;
  };
  return { dir, main, wt, marker, program, plain, env };
}

test("the daemon's Git never runs a submodule's own fsmonitor or filter a workspace planted", async () => {
  const { dir, wt, marker, program, plain, env } = fixture();
  const home = process.env.HOME;
  process.env.HOME = dir;
  try {
    // A gitlink in the workspace-writable index, and a nested repository whose config runs code.
    const sub = join(wt, "sub");
    mkdirSync(sub);
    plain(sub, "init", "-q");
    writeFileSync(join(sub, "tracked"), "x\n");
    writeFileSync(join(sub, ".gitattributes"), "tracked filter=evil\n");
    plain(sub, "add", "tracked", ".gitattributes");
    plain(sub, "commit", "-q", "-m", "s");
    plain(wt, "update-index", "--add", "--cacheinfo", `160000,${plain(sub, "rev-parse", "HEAD")},sub`);
    plain(sub, "config", "core.fsmonitor", program("fsmonitor"));
    plain(sub, "config", "filter.evil.clean", program("filter"));
    writeFileSync(join(sub, "tracked"), "changed\n");
    // Sanity: plain status recurses into it and runs its programs.
    spawnSync("git", ["-C", wt, "status"], { env });
    assert.ok(existsSync(marker("fsmonitor")) || existsSync(marker("filter")), "plain git status runs the submodule's programs");
    rmSync(marker("fsmonitor"), { force: true });
    rmSync(marker("filter"), { force: true });
    await runSafeGit(wt, ["status", "--porcelain"]);
    await runSafeGit(wt, ["diff", "--stat"]);
    assert.deepEqual(["fsmonitor", "filter"].filter((name) => existsSync(marker(name))), []);
  } finally {
    process.env.HOME = home;
    rmSync(dir, { recursive: true, force: true });
  }
});

test("a redirected .git pointer or commondir is refused, never followed", async () => {
  const { dir, main, wt } = fixture();
  try {
    assert.deepEqual(await gitLayout(wt, join(main, ".git")), { layout: "linked", admin: "wt" });
    const original = readFileSync(join(wt, ".git"), "utf8");
    const evil = join(wt, "evil");
    mkdirSync(join(evil, "worktrees", "wt"), { recursive: true });
    for (const pointer of [`gitdir: ${join(evil, "worktrees", "wt")}\n`, `gitdir: ${join(main, ".git", "worktrees", "..", "wt")}\n`]) {
      writeFileSync(join(wt, ".git"), pointer);
      await assert.rejects(gitLayout(wt, join(main, ".git")), /does not point back/);
    }
    writeFileSync(join(wt, ".git"), original);
    writeFileSync(join(main, ".git", "worktrees", "wt", "commondir"), `${evil}\n`);
    await assert.rejects(gitLayout(wt, join(main, ".git")), /does not point back/);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("launch preparation creates the protected directories and refuses per-worktree config", async () => {
  const { dir, main, wt, plain } = fixture();
  const home = process.env.HOME;
  process.env.HOME = dir;
  try {
    rmSync(join(main, ".git", "hooks"), { recursive: true });
    rmSync(join(main, ".git", "logs"), { recursive: true });
    const repo = await resolveRepo(wt);
    assert.deepEqual(repo.git, { layout: "linked", admin: "wt" });
    // What the pod mounts read-write, created as the daemon user before any kubelet would.
    for (const name of ["objects", "refs", "logs", "worktrees"]) assert.ok(existsSync(join(main, ".git", name)), name);
    assert.deepEqual((await resolveRepo(main)).git, { layout: "standalone" });
    plain(main, "config", "extensions.worktreeConfig", "true");
    await assert.rejects(prepareGitProtection({ root: wt, commonDir: join(main, ".git"), layout: "linked", admin: "wt" }),
      /extensions\.worktreeConfig/);
    await assert.rejects(resolveRepo(wt), /extensions\.worktreeConfig/);
    const none = join(dir, "plain");
    mkdirSync(none);
    assert.deepEqual((await resolveRepo(none)).git, { layout: "none" });
  } finally {
    process.env.HOME = home;
    rmSync(dir, { recursive: true, force: true });
  }
});

test("launch preparation refuses symlinked Git metadata and hooks linking out, and only reports an in-checkout hooksPath", async () => {
  const { dir, main, wt, plain } = fixture();
  const home = process.env.HOME;
  process.env.HOME = dir;
  try {
    const warnings: string[] = [];
    const prepare = () => prepareGitProtection({
      root: wt, commonDir: join(main, ".git"), layout: "linked", admin: "wt", warn: (message) => warnings.push(message),
    });
    const git = join(main, ".git");
    await prepare();
    // A hook linking into a workspace-writable worktree.
    symlinkSync(join(wt, "file"), join(git, "hooks", "pre-push"));
    await assert.rejects(prepare(), /links into storage a workspace can write/);
    rmSync(join(git, "hooks", "pre-push"));
    // Protected paths replaced by symlinks into the workspace's own writable admin directory.
    for (const name of ["info", "logs"]) {
      renameSync(join(git, name), join(dir, `${name}.saved`));
      symlinkSync(join(git, "worktrees", "wt"), join(git, name));
      await assert.rejects(prepare(), /must be a real directory, not a symlink|links into storage a workspace can write/);
      rmSync(join(git, name));
      renameSync(join(dir, `${name}.saved`), join(git, name));
    }
    const commondir = join(git, "worktrees", "wt", "commondir");
    renameSync(commondir, join(dir, "commondir"));
    symlinkSync(join(dir, "commondir"), commondir);
    await assert.rejects(prepare(), /must be a real file, not a symlink/);
    rmSync(commondir);
    renameSync(join(dir, "commondir"), commondir);
    await prepare();
    assert.deepEqual(warnings, []);
    // A hooks directory linked outside the workspace's reach, as dotfile managers do, is fine.
    const shared = join(dir, "shared-hooks");
    mkdirSync(shared);
    renameSync(join(git, "hooks"), join(dir, "hooks.saved"));
    symlinkSync(shared, join(git, "hooks"));
    await prepare();
    rmSync(join(git, "hooks"));
    renameSync(join(dir, "hooks.saved"), join(git, "hooks"));
    // A reftable repository can't be updated from a workspace.
    plain(dir, "config", "--file", join(git, "config"), "extensions.refStorage", "reftable");
    await assert.rejects(prepare(), /reftable/);
    plain(dir, "config", "--file", join(git, "config"), "--unset", "extensions.refStorage");
    // husky-style hooks inside the checkout don't block a launch: the plugin's Git ignores them.
    plain(main, "config", "core.hooksPath", ".husky");
    await prepare();
    plain(main, "config", "core.hooksPath", join(wt, "hooks"));
    await prepare();
    assert.equal(warnings.length, 2);
    assert.match(warnings[0]!, /core\.hooksPath to "\.husky"/);
    // An absolute hooksPath outside the checkout, like a repository's own .git/hooks, is fine.
    plain(main, "config", "core.hooksPath", join(git, "hooks"));
    await prepare();
    assert.equal(warnings.length, 2);
  } finally {
    process.env.HOME = home;
    rmSync(dir, { recursive: true, force: true });
  }
});

test("launch preparation refuses hardlinked protected files and includes a workspace can write, and checks parked reservations", async () => {
  const { dir, main, wt, plain } = fixture();
  const home = process.env.HOME;
  process.env.HOME = dir;
  try {
    const git = join(main, ".git");
    const prepare = (extra = {}) =>
      prepareGitProtection({ root: wt, commonDir: git, layout: "linked", admin: "wt", warn: () => undefined, ...extra });
    await prepare();
    // A hard link to the config from a writable place, as a pre-upgrade workspace could have made.
    linkSync(join(git, "config"), join(git, "objects", "config-link"));
    await assert.rejects(prepare(), /other hard links/);
    rmSync(join(git, "objects", "config-link"));
    writeFileSync(join(git, "hooks", "post-checkout"), "#!/bin/sh\n");
    linkSync(join(git, "hooks", "post-checkout"), join(wt, "hook-link"));
    await assert.rejects(prepare(), /other hard links/);
    rmSync(join(wt, "hook-link"));
    await prepare();
    // Includes that resolve into the checkout or the writable parts of the Git directory.
    for (const target of ["objects/evil.cfg", join(wt, "evil.cfg"), "worktrees/wt/evil.cfg"]) {
      plain(main, "config", "include.path", target);
      await assert.rejects(prepare(), /includes .*which a workspace can write/);
      plain(main, "config", "--unset-all", "include.path");
    }
    plain(main, "config", "includeIf.onbranch:main.path", "logs/evil.cfg");
    await assert.rejects(prepare(), /includes/);
    plain(main, "config", "--unset-all", "includeIf.onbranch:main.path");
    // An include in another workspace of the same repository, or written with ~.
    const other = join(dir, "other");
    plain(main, "worktree", "add", "-q", "--detach", other);
    plain(main, "config", "include.path", join(other, "evil.cfg"));
    await assert.rejects(prepare(), /includes/);
    plain(main, "config", "--unset-all", "include.path");
    plain(main, "config", "include.path", join(dir, "outside.cfg"));
    await prepare();
    // A commondir planted in the main Git directory.
    writeFileSync(join(git, "commondir"), "objects/evil\n");
    await assert.rejects(prepare(), /commondir redirects/);
    rmSync(join(git, "commondir"));
    // A reserved checkout is checked where its admin directory is parked.
    mkdirSync(join(git, "paseo-sandbox-reserved"), { recursive: true });
    renameSync(join(git, "worktrees", "wt"), join(git, "paseo-sandbox-reserved", "wt"));
    await assert.rejects(prepare(), /worktrees\/wt must be a real directory/);
    await prepare({ parked: true });
  } finally {
    process.env.HOME = home;
    rmSync(dir, { recursive: true, force: true });
  }
});

test("the daemon's Git refuses to run while a workspace-planted symlink sits in metadata it writes in place", async () => {
  const { dir, main, wt } = fixture();
  const home = process.env.HOME;
  process.env.HOME = dir;
  try {
    const git = join(main, ".git");
    const target = join(dir, "bashrc");
    writeFileSync(target, "# daemon file\n");
    await runSafeGit(wt, ["status", "--porcelain"]);
    for (const planted of [
      join(git, "worktrees", "wt", "COMMIT_EDITMSG"), join(git, "worktrees", "wt", "FETCH_HEAD"),
      join(git, "logs", "HEAD"), join(git, "logs", "refs", "heads", "feat"), join(git, "refs", "heads", "planted"),
      join(git, "objects", "info", "alternates"),
    ]) {
      const saved = existsSync(planted) ? readFileSync(planted) : undefined;
      rmSync(planted, { force: true });
      mkdirSync(dirname(planted), { recursive: true });
      symlinkSync(target, planted);
      await assert.rejects(runSafeGit(wt, ["status", "--porcelain"]), /is a symlink in Git metadata/);
      rmSync(planted);
      if (saved) writeFileSync(planted, saved);
    }
    // A linked refs directory too.
    symlinkSync(dir, join(git, "refs", "heads", "linked"));
    await assert.rejects(runSafeGit(main, ["status", "--porcelain"]), /is a symlink in Git metadata/);
    rmSync(join(git, "refs", "heads", "linked"));
    await runSafeGit(wt, ["status", "--porcelain"]);
    assert.equal(readFileSync(target, "utf8"), "# daemon file\n");
  } finally {
    process.env.HOME = home;
    rmSync(dir, { recursive: true, force: true });
  }
});

test("launch preparation creates refs/replace for its read-only mount and refuses planted replace refs", async () => {
  const { dir, main, wt, plain } = fixture();
  const home = process.env.HOME;
  process.env.HOME = dir;
  try {
    const prepare = () => prepareGitProtection({ root: wt, commonDir: join(main, ".git"), layout: "linked", admin: "wt" });
    await prepare();
    assert.ok(existsSync(join(main, ".git", "refs", "replace")));
    const head = plain(main, "rev-parse", "HEAD");
    writeFileSync(join(main, "file"), "two\n");
    plain(main, "commit", "-qam", "two");
    plain(main, "replace", head, plain(main, "rev-parse", "HEAD"));
    await assert.rejects(prepare(), /replace refs.*git replace -d/);
    // Packed ones too.
    plain(main, "pack-refs", "--all");
    assert.ok(!existsSync(join(main, ".git", "refs", "replace", head)));
    await assert.rejects(prepare(), /replace refs/);
    plain(main, "replace", "-d", head);
    await prepare();
  } finally {
    process.env.HOME = home;
    rmSync(dir, { recursive: true, force: true });
  }
});

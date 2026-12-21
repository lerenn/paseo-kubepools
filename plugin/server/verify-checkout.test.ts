import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { deflateSync } from "node:zlib";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { verifyCheckout } from "./verify-checkout.js";

function fixture() {
  const dir = realpathSync(mkdtempSync(join(tmpdir(), "verify-checkout-")));
  const env = { ...process.env, GIT_CONFIG_NOSYSTEM: "1", HOME: dir };
  const git = (cwd: string, ...args: string[]) =>
    execFileSync("git", ["-C", cwd, "-c", "user.email=t@t", "-c", "user.name=t", ...args], { env, encoding: "utf8" }).trim();
  const main = join(dir, "main");
  mkdirSync(join(main, "src"), { recursive: true });
  git(dir, "init", "-q", "-b", "main", main);
  writeFileSync(join(main, "setup.sh"), "#!/bin/sh\necho genuine\n");
  writeFileSync(join(main, "src", "a.txt"), "a\n");
  git(main, "add", ".");
  git(main, "commit", "-qm", "base");
  const commit = git(main, "rev-parse", "HEAD");
  const wt = join(dir, "wt");
  git(main, "worktree", "add", "-q", "--detach", wt, commit);
  return { dir, main, wt, commit, git };
}

test("a worktree at the verified commit, with its exact content, passes", async () => {
  const { dir, wt, commit } = fixture();
  try {
    const result = await verifyCheckout({ worktree: wt, commit });
    assert.equal(result.objects, 3, "the commit and its two trees; blobs are hashed from the worktree");
    assert.equal(result.files, 2);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("a tampered tree, a planted commit-graph, a changed, extra or missing file, a mode change or another HEAD fails", async () => {
  const { dir, main, wt, commit, git } = fixture();
  try {
    // A workspace rewrites the loose tree of src/ under the same ID, pointing a.txt at its own blob.
    const subtree = git(main, "rev-parse", `${commit}:src`);
    const path = join(main, ".git", "objects", subtree.slice(0, 2), subtree.slice(2));
    const original = readFileSync(path);
    chmodSync(path, 0o644);
    const entry = Buffer.concat([Buffer.from("100644 a.txt\0", "latin1"), Buffer.from(git(main, "hash-object", "-w", join(main, "setup.sh")), "hex")]);
    writeFileSync(path, deflateSync(Buffer.concat([Buffer.from(`tree ${entry.length}\0`, "latin1"), entry])));
    await assert.rejects(verifyCheckout({ worktree: wt, commit }), /don't match their IDs/);
    writeFileSync(path, original);
    // A commit-graph naming another root tree is ignored: the commit object itself is read and verified.
    git(main, "commit-graph", "write", "--reachable");
    assert.ok(existsSync(join(main, ".git", "objects", "info", "commit-graph")));
    await verifyCheckout({ worktree: wt, commit });

    writeFileSync(join(wt, "src", "a.txt"), "changed\n");
    await assert.rejects(verifyCheckout({ worktree: wt, commit }), /differs from .*src\/a\.txt/);
    git(wt, "checkout", "--", "src/a.txt");
    writeFileSync(join(wt, ".envrc"), "evil\n");
    await assert.rejects(verifyCheckout({ worktree: wt, commit }), /differs from .*\.envrc/);
    rmSync(join(wt, ".envrc"));
    rmSync(join(wt, "setup.sh"));
    await assert.rejects(verifyCheckout({ worktree: wt, commit }), /differs from .*setup\.sh/);
    git(wt, "checkout", "--", "setup.sh");
    chmodSync(join(wt, "setup.sh"), 0o755);
    await assert.rejects(verifyCheckout({ worktree: wt, commit }), /differs from .*setup\.sh/);
    chmodSync(join(wt, "setup.sh"), 0o644);
    await verifyCheckout({ worktree: wt, commit });

    writeFileSync(join(wt, "src", "a.txt"), "next\n");
    git(wt, "commit", "-qam", "next");
    await assert.rejects(verifyCheckout({ worktree: wt, commit }), /not at the verified base/);
    await assert.rejects(verifyCheckout({ worktree: wt, commit: "HEAD" }), /not a full commit ID/);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("the base must be a commit origin publishes", async (t) => {
  const { dir, main, wt, commit, git } = fixture();
  try {
    const origin = join(dir, "origin.git");
    git(dir, "clone", "-q", "--bare", main, origin);
    git(origin, "config", "uploadpack.allowFilter", "true");
    git(origin, "config", "uploadpack.allowAnySHA1InWant", "true");
    git(main, "remote", "add", "origin", origin);
    const { pinToOrigin } = await import("./verify-checkout.js");
    await pinToOrigin({ sourceCheckout: main, commit, allowProtocols: ["file"] });
    // A commit only the shared repository has (a workspace wrote it) is refused.
    writeFileSync(join(wt, "src", "a.txt"), "sandbox\n");
    git(wt, "commit", "-qam", "unpublished");
    await assert.rejects(pinToOrigin({ sourceCheckout: main, commit: git(wt, "rev-parse", "HEAD"), allowProtocols: ["file"] }),
      /could not be fetched from origin/);
    const globalConfig = join(dir, "global.gitconfig");
    writeFileSync(globalConfig, `[protocol "file"]\n    allow = always\n[url "${origin}"]\n    insteadOf = https://example.invalid/origin.git\n`);
    const savedGlobal = process.env.GIT_CONFIG_GLOBAL;
    const savedAllow = process.env.GIT_ALLOW_PROTOCOL;
    t.after(() => {
      if (savedGlobal === undefined) delete process.env.GIT_CONFIG_GLOBAL;
      else process.env.GIT_CONFIG_GLOBAL = savedGlobal;
      if (savedAllow === undefined) delete process.env.GIT_ALLOW_PROTOCOL;
      else process.env.GIT_ALLOW_PROTOCOL = savedAllow;
    });
    process.env.GIT_CONFIG_GLOBAL = globalConfig;
    process.env.GIT_ALLOW_PROTOCOL = "file";
    const fileDenied = /transport 'file' not allowed/;
    await assert.rejects(pinToOrigin({ sourceCheckout: main, commit }), fileDenied);
    git(main, "remote", "set-url", "origin", "https://example.invalid/origin.git");
    await assert.rejects(pinToOrigin({ sourceCheckout: main, commit }), fileDenied);
    await pinToOrigin({ sourceCheckout: main, commit, allowProtocols: ["file"] });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("the base must be in the history of origin's protected branch", async () => {
  const { dir, main, wt, commit, git } = fixture();
  try {
    const origin = join(dir, "origin.git");
    git(dir, "clone", "-q", "--bare", main, origin);
    git(origin, "config", "uploadpack.allowFilter", "true");
    git(main, "remote", "add", "origin", origin);
    const { verifyBaseOnOrigin } = await import("./verify-checkout.js");
    const opts = { sourceCheckout: main, home: dir, allowProtocols: ["file"] };
    assert.equal(await verifyBaseOnOrigin({ ...opts, commit }), "main", "origin's default branch");
    // Pushed to another branch of origin (as a workspace with a push-capable key could): not trusted by default.
    writeFileSync(join(wt, "src", "a.txt"), "pushed\n");
    git(wt, "commit", "-qam", "pushed");
    const pushed = git(wt, "rev-parse", "HEAD");
    git(wt, "push", "-q", origin, `${pushed}:refs/heads/feature`);
    await assert.rejects(verifyBaseOnOrigin({ ...opts, commit: pushed }), /isn't in the history of origin's main/);
    assert.equal(await verifyBaseOnOrigin({ ...opts, commit: pushed, branches: ["main", "feature"] }), "feature");
    // Once main advances past it, it's trusted (incremental mirror).
    git(wt, "push", "-q", origin, `${pushed}:refs/heads/main`);
    assert.equal(await verifyBaseOnOrigin({ ...opts, commit: pushed }), "main");
    await assert.rejects(verifyBaseOnOrigin({ ...opts, commit, branches: ["../x"] }), /not a branch name/);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("only Git LFS and git-crypt files may differ from their blob, never ident or end-of-line variants", async () => {
  const { dir, main, git } = fixture();
  try {
    writeFileSync(join(main, ".gitattributes"), "s.sh ident\n");
    writeFileSync(join(main, "s.sh"), 'echo "$Id$"\n');
    git(main, "add", ".");
    git(main, "commit", "-qm", "ident");
    const commit = git(main, "rev-parse", "HEAD");
    const wt = join(dir, "wt2");
    git(main, "worktree", "add", "-q", "--detach", wt, commit);
    // A foreign $Id$ survives checkout, and the clean step collapses it back to the genuine blob.
    writeFileSync(join(wt, "s.sh"), 'echo "$Id: "; touch PWNED; " $"\n');
    await assert.rejects(verifyCheckout({ worktree: wt, commit, commonDir: join(main, ".git") }), /differ from their blobs .*s\.sh.*end-of-line conversion/);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

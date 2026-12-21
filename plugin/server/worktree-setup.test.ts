import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import {
  createSetupGate, errorTail, markTouched, readSetupState, repositorySlug, runWorktreeSetup, settleInterrupted, setupFor, setupStateFile,
} from "./worktree-setup.js";

function scratch() {
  const dir = realpathSync(mkdtempSync(join(tmpdir(), "worktree-setup-")));
  const worktree = join(dir, "wt");
  mkdirSync(worktree);
  return { dir, worktree };
}

test("repository slugs match across https, ssh and scp-style origins", () => {
  for (const url of ["https://github.com/example-org/sample-monorepo.git", "git@github.com:example-org/sample-monorepo.git",
    "ssh://git@GitHub.com/example-org/sample-monorepo", "https://github.com/example-org/sample-monorepo/"]) {
    assert.equal(repositorySlug(url), "github.com/example-org/sample-monorepo");
  }
  assert.equal(repositorySlug("file:///srv/repo"), undefined);
});

test("setup is chosen by the source checkout's origin or path, and pool", async () => {
  const { dir } = scratch();
  const home = process.env.HOME;
  process.env.HOME = dir;
  try {
    const repo = join(dir, "repo");
    execFileSync("git", ["init", "-q", repo]);
    execFileSync("git", ["-C", repo, "remote", "add", "origin", "git@github.com:example-org/sample-monorepo.git"]);
    const entry = { repository: "github.com/example-org/sample-monorepo", command: ["true"], timeoutSeconds: 60 };
    assert.equal(await setupFor([entry], { sourceCheckout: repo, pool: "demo/docker" }), entry);
    assert.equal(await setupFor([{ ...entry, pools: ["demo/standard"] }], { sourceCheckout: repo, pool: "demo/docker" }), undefined);
    assert.equal(await setupFor([{ ...entry, repository: "github.com/other/repo" }], { sourceCheckout: repo, pool: "demo/docker" }), undefined);
    assert.equal((await setupFor([{ ...entry, repository: repo }], { sourceCheckout: repo, pool: "demo/docker" }))?.repository, repo);
    assert.equal(await setupFor([], { sourceCheckout: repo, pool: "demo/docker" }), undefined);
  } finally {
    process.env.HOME = home;
    rmSync(dir, { recursive: true, force: true });
  }
});

test("setup runs once in the worktree with Paseo's paths, and a failure stays failed until a retry", async () => {
  const { dir, worktree } = scratch();
  try {
    const script = join(dir, "setup.sh");
    writeFileSync(script, `#!/bin/sh\necho "$PWD|$PASEO_WORKTREE_PATH|$PASEO_SOURCE_CHECKOUT_PATH" >> "${join(dir, "runs")}"\n` +
      `[ -f "${join(dir, "fail")}" ] && { echo "token=abc123 broke" >&2; exit 3; }\nexit 0\n`);
    const run = (retry = false) => runWorktreeSetup({ workspaceId: "w1", worktree, sourceCheckout: "/src/repo", home: dir, retry,
      entry: { repository: "x", command: ["sh", script], timeoutSeconds: 30 } });
    writeFileSync(join(dir, "fail"), "");
    const failed = await run();
    assert.equal(failed.state, "failed");
    assert.match(failed.message!, /exit 3/);
    assert.match(failed.message!, /token=\*\*\* broke/);
    assert.ok(!failed.message!.includes("abc123"));
    assert.equal((await run()).state, "failed", "not re-run without a retry");
    rmSync(join(dir, "fail"));
    assert.equal((await run(true)).state, "done");
    assert.equal((await run(true)).state, "done", "done stays done");
    assert.deepEqual(readFileSync(join(dir, "runs"), "utf8").trim().split("\n"), [
      `${worktree}|${worktree}|/src/repo`, `${worktree}|${worktree}|/src/repo`,
    ]);
    assert.equal((await readSetupState(setupStateFile("w1", dir)))?.state, "done");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("setup times out, and never runs again once a workspace touched the worktree", async () => {
  const { dir, worktree } = scratch();
  try {
    const slow = await runWorktreeSetup({ workspaceId: "w2", worktree, sourceCheckout: "/src", home: dir,
      entry: { repository: "x", command: ["sleep", "30"], timeoutSeconds: 1 } });
    assert.equal(slow.state, "failed");
    assert.match(slow.message!, /timed out after 1 s/);
    await markTouched(setupStateFile("w2", dir));
    const again = await runWorktreeSetup({ workspaceId: "w2", worktree, sourceCheckout: "/src", home: dir, retry: true,
      entry: { repository: "x", command: ["true"], timeoutSeconds: 10 } });
    assert.equal(again.state, "failed");
    assert.match(again.message!, /can't run again automatically/);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("a setup interrupted by a daemon restart fails closed, and error tails mask credentials", async () => {
  const { dir } = scratch();
  try {
    const file = setupStateFile("w3", dir);
    mkdirSync(join(dir, ".paseo-sandbox", "worktree-setup"), { recursive: true });
    writeFileSync(file, JSON.stringify({ state: "pending", startedAt: new Date().toISOString() }));
    await settleInterrupted(file);
    assert.match((await readSetupState(file))!.message!, /interrupted/);
    assert.equal(errorTail("a\nfetch https://user:pw@host/x failed\npassword: hunter2\n"),
      "a\nfetch https://***@host/x failed\npassword: ***");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("the setup gate holds launches while setup runs, passes the rest to the launcher and fails closed", async () => {
  const { dir, worktree } = scratch();
  try {
    const gate = createSetupGate({ home: dir });
    // No setup configured or a workspace from before setup existed: launches are not held.
    assert.equal(await gate.check("old", { budgetMs: 10 }), undefined);
    void gate.schedule("none", async () => undefined, async () => {});
    assert.equal(await gate.check("none", { budgetMs: 1_000 }), undefined);

    let moved!: () => void;
    const ready = new Promise<void>((resolve) => { moved = resolve; });
    const marker = join(dir, "go");
    const entry = { repository: "x", command: ["sh", "-c", `while [ ! -f "${marker}" ]; do sleep 0.1; done`], timeoutSeconds: 120 };
    let started = 0;
    const done = gate.schedule("w4", async () => ({ worktree, sourceCheckout: "/src", entry }), () => ready,
      async () => { started++; });
    // Before the checkout moved it isn't known whether setup applies: the launcher waits for the record,
    // for setup and the workspace started after it.
    assert.deepEqual(await gate.check("w4", { budgetMs: 50 }), { stateFile: gate.stateFile("w4"), timeoutSeconds: 600 + 330 });
    moved();
    assert.deepEqual(await gate.check("w4", { budgetMs: 200 }), { stateFile: gate.stateFile("w4"), timeoutSeconds: 120 + 330 });
    assert.deepEqual(await gate.check("w4", { budgetMs: 50, waitSeconds: 25 }), { stateFile: gate.stateFile("w4"), timeoutSeconds: 25 });
    writeFileSync(marker, "");
    assert.equal(await gate.check("w4", { budgetMs: 10_000 }), undefined, "done within the hook's budget");
    assert.equal((await done)?.state, "done");
    assert.equal(started, 1);

    // Undecided when a launch came, then no setup applied: that launch's workspace is started and released.
    let decide!: () => void;
    const undecided = new Promise<void>((resolve) => { decide = resolve; });
    let released = 0;
    const none = gate.schedule("w9", async () => { await undecided; return undefined; }, async () => {}, async () => { released++; });
    const waiting = await gate.check("w9", { budgetMs: 20 });
    assert.ok(waiting);
    decide();
    assert.equal((await none)?.state, "done");
    assert.equal(released, 1);
    assert.equal((await readSetupState(waiting.stateFile))?.state, "done", "the launcher proceeds");
    assert.equal(await gate.status("w9"), undefined, "not shown as a setup");

    // Not knowing whether setup applies fails closed.
    void gate.schedule("w5", async () => { throw new Error("bad pointer"); }, async () => {});
    await assert.rejects(gate.check("w5", { budgetMs: 5_000 }), /Workspace setup failed/);

    // Archiving stops the command and records nothing more.
    const slow = gate.schedule("w10", async () => ({ worktree, sourceCheckout: "/src",
      entry: { repository: "x", command: ["sleep", "30"], timeoutSeconds: 60 } }), async () => {}, async () => { released++; });
    await new Promise((resolve) => setTimeout(resolve, 300));
    await gate.forget("w10");
    await slow;
    assert.equal(await readSetupState(gate.stateFile("w10")), undefined);
    assert.equal(released, 1);

    // Pending with nothing running (the daemon restarted): fails closed.
    const file = gate.stateFile("w6");
    writeFileSync(file, JSON.stringify({ state: "pending", startedAt: new Date().toISOString() }));
    await assert.rejects(gate.check("w6", { budgetMs: 10 }), /Workspace setup failed/);
    await gate.forget("w6");
    assert.equal(await gate.check("w6", { budgetMs: 10 }), undefined);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("setup is done only once the workspace started after it, and fails with it", async () => {
  const { dir, worktree } = scratch();
  try {
    const entry = { repository: "x", command: ["true"], timeoutSeconds: 30 };
    let started = false;
    const ok = await runWorktreeSetup({ workspaceId: "w7", worktree, sourceCheckout: "/src", home: dir, entry,
      after: async () => {
        const state = await readSetupState(setupStateFile("w7", dir));
        assert.equal(state?.state, "pending", "launches still wait");
        assert.equal(state?.provisioning, true, "the setup command has already completed");
        started = true;
      } });
    assert.equal(ok.state, "done");
    assert.ok(started);
    const failed = await runWorktreeSetup({ workspaceId: "w8", worktree, sourceCheckout: "/src", home: dir, entry,
      after: async () => { throw new Error("quota exceeded"); } });
    assert.equal(failed.state, "failed");
    assert.match(failed.message!, /workspace could not start/);
    assert.doesNotMatch(failed.message!, /quota exceeded/);
    assert.equal(failed.provisioning, true);
    let provisioningAttempts = 0;
    const retried = await runWorktreeSetup({
      workspaceId: "w8", worktree: dir, sourceCheckout: "/src", home: dir, retry: true,
      entry: { repository: "/src", command: ["/bin/false"], timeoutSeconds: 3 },
      before: async () => { assert.fail("provisioning retry must not run worktree setup"); },
      after: async () => { provisioningAttempts++; },
    });
    assert.equal(retried.state, "done");
    assert.equal(retried.provisioning, undefined);
    assert.equal(provisioningAttempts, 1);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("setup never runs its command when verifying the worktree fails", async () => {
  const { dir, worktree } = scratch();
  try {
    const ran = join(dir, "ran");
    const state = await runWorktreeSetup({ workspaceId: "w11", worktree, sourceCheckout: "/src", home: dir,
      entry: { repository: "x", command: ["touch", ran], timeoutSeconds: 30 },
      before: async () => { throw new Error("The worktree differs from abc (setup.sh); setup did not run."); } });
    assert.equal(state.state, "failed");
    assert.match(state.message!, /differs from abc.*Retry from KubePools/);
    assert.ok(!existsSync(ran));
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("a failed checkout blocks setup and later launches until explicit retry", async () => {
  const { dir } = scratch();
  try {
    const gate = createSetupGate({ home: dir });
    const run = await gate.schedule("checkout", async () => {
      assert.fail("setup must wait for a valid checkout");
    }, async () => { throw new Error("unsafe checkout details"); });
    assert.equal(run?.state, "failed");
    assert.doesNotMatch(run?.message ?? "", /unsafe checkout details/);
    await assert.rejects(gate.check("checkout", { budgetMs: 0 }), /Workspace setup failed/);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

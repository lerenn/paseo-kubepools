import { test } from "node:test";
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const launcher = new URL("../launcher/workspace-exec.mjs", import.meta.url).pathname;

// Runs the launcher against an unreachable Gateway: what matters is what it does before connecting.
function run(dir: string, state: string, timeout: number) {
  writeFileSync(join(dir, "token"), "a".repeat(43));
  return new Promise<{ code: number | null; stderr: string }>((resolve) => {
    const child = spawn(process.execPath, [launcher, "--url", "https://127.0.0.1:1/", "--token-file", join(dir, "token"),
      "--workspace", "w1", "--cwd", "/wt", "--setup-state", state, "--setup-timeout", String(timeout), "--", "true"],
    { stdio: ["ignore", "ignore", "pipe"] });
    let stderr = "";
    child.stderr.on("data", (chunk) => { stderr += chunk; });
    child.on("close", (code) => resolve({ code, stderr }));
  });
}

test("the launcher waits for workspace setup, stops with its failure or a timeout, and marks the worktree touched", async () => {
  const dir = realpathSync(mkdtempSync(join(tmpdir(), "launcher-setup-")));
  try {
    const state = join(dir, "state.json");
    const startedAt = new Date().toISOString();
    writeFileSync(state, JSON.stringify({ state: "failed", startedAt, message: "Workspace setup failed: arbitrary-credential" }));
    const failed = await run(dir, state, 30);
    assert.equal(failed.code, 1);
    assert.match(failed.stderr, /workspace setup failed/);
    assert.doesNotMatch(failed.stderr, /arbitrary-credential/);
    assert.equal(JSON.parse(readFileSync(state, "utf8")).touched, undefined, "nothing ran");

    writeFileSync(state, JSON.stringify({ state: "pending", startedAt }));
    const slow = await run(dir, state, 1);
    assert.equal(slow.code, 1);
    assert.match(slow.stderr, /setup in progress/);
    assert.match(slow.stderr, /still running \(\d+ s\)\. When the workspace is ready, use the launch retry for your original message/);
    assert.equal(JSON.parse(readFileSync(state, "utf8")).touched, undefined, "nothing ran");

    const waiting = run(dir, state, 30);
    setTimeout(() => writeFileSync(state, JSON.stringify({ state: "done", startedAt })), 1500);
    const done = await waiting;
    assert.match(done.stderr, /setup in progress/);
    assert.doesNotMatch(done.stderr, /still running|failed/);
    assert.equal(JSON.parse(readFileSync(state, "utf8")).touched, true);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

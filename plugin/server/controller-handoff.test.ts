import assert from "node:assert/strict";
import { setImmediate } from "node:timers/promises";
import { test } from "node:test";
import { createControllerHandoff, resumeWorkMessage } from "./controller-handoff.js";

test("the handoff reopens idle sessions immediately and resumes interrupted work at the deadline", async () => {
  let time = 0;
  let draining = false;
  const calls: string[] = [];
  function agent(id: string, running: boolean) {
    return {
      workspaceId: "workspace",
      archivedAt: null,
      get status() { return running ? "running" : "idle"; },
      get activeTurn() { return running ? { turnId: id } : null; },
      end() { running = false; },
      async refresh() { return {}; },
      async reload() { calls.push(id); running = false; return {}; },
      async send(message: string) { calls.push(message); },
    };
  }
  const idle = agent("idle", false);
  const running = agent("running", true);
  const handoff = createControllerHandoff({
    agent: (id) => id === "idle" ? idle : running,
    draining: async () => draining,
    deadlineMs: async () => 300_000,
    now: () => time,
  });
  handoff.track("idle", "workspace");
  handoff.track("running", "workspace");
  await handoff.poll();
  assert.deepEqual(calls, []);

  draining = true;
  await handoff.poll();
  await setImmediate();
  assert.deepEqual(calls, ["idle"]);

  time = 299_999;
  await handoff.poll();
  await setImmediate();
  assert.deepEqual(calls, ["idle"]);

  time++;
  await handoff.poll();
  await setImmediate();
  assert.deepEqual(calls, ["idle"]);
  running.end();
  assert.equal(handoff.turnFailed("running", "running", "lost the connection to the workspace"), true);
  draining = false;
  await handoff.poll();
  await setImmediate();
  await handoff.poll();
  await setImmediate();
  assert.deepEqual(calls, ["idle", "running", resumeWorkMessage]);
  assert.match(resumeWorkMessage, /restart them only if needed/);
});

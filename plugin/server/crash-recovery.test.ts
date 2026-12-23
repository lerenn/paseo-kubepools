import assert from "node:assert/strict";
import { test } from "node:test";
import type { InstanceFailure } from "./controller.js";
import { memorySummary } from "./memory-diagnostics.js";
import { killedResumeMessage, continuedKey, continueMessage, createCrashRecovery, describeFailure, gatewayResumeMessage, type AgentControl } from "./crash-recovery.js";

const oom: InstanceFailure = { container: "main", reason: "OOMKilled", exitCode: 137, limit: "6Gi", podUid: "pod-1" };

function fakeAgent(options: { reloadFailures?: number; activeAfterReload?: boolean; onReload?: () => void } = {}) {
  const calls: string[] = [];
  const metadata: Record<string, string> = {};
  let failures = options.reloadFailures ?? 0;
  let active: unknown = null;
  const control: AgentControl = {
    get activeTurn() { return active; },
    async refresh() { calls.push("refresh"); },
    async reload() {
      calls.push("reload");
      if (failures-- > 0) throw new Error("hook timed out");
      options.onReload?.();
      if (options.activeAfterReload) active = { id: "t" };
    },
    async send(text) { calls.push(`send:${text}`); },
    async setMetadata(patch) { Object.assign(metadata, patch); calls.push(`metadata:${JSON.stringify(patch)}`); },
  };
  return { control, calls, metadata };
}
const agent = (metadata: Record<string, unknown> = {}, extra = {}) =>
  ({ id: "a1", workspaceId: "ws", background: false, metadata, ...extra });
const quick = { confirmDelaysMs: [0], reloadDelaysMs: [0, 1, 1], log: () => {} };

test("a turn ended by a dead workspace pod reopens the agent once and asks it to continue once", async () => {
  const logs: string[] = [];
  const recovery = createCrashRecovery({ ...quick, log: (m) => logs.push(m), lastFailure: async () => ({ ...oom, at: new Date().toISOString() }) });
  const fake = fakeAgent({ reloadFailures: 1 });
  recovery.turnStarted("a1");
  await recovery.turnFailed(agent(), fake.control);
  assert.deepEqual(fake.calls, [
    "refresh", "reload", "refresh", "reload", "refresh", `send:${continueMessage(oom)}`, `metadata:${JSON.stringify({ [continuedKey]: "pod-1" })}`,
  ]);
  assert.equal(continueMessage(oom),
    "The workspace pod restarted (OOMKilled in main (limit 6Gi)). Running processes and Docker containers were lost. Continue where you left off.");
  assert.ok(logs.some((line) => /could not reopen agent a1 yet: hook timed out/.test(line)));
  // The same crash again (a second failed turn, or after a daemon restart): nothing more.
  const again = fakeAgent();
  await recovery.turnFailed(agent(fake.metadata), again.control);
  assert.deepEqual(again.calls, []);
});

test("a turn interrupted by a controller update reopens the same agent once", async () => {
  const failure = { reason: "SandboxUpdated", podUid: "retired-pod", replaced: true };
  const recovery = createCrashRecovery({ ...quick, lastFailure: async () => failure });
  const existing = fakeAgent();
  await recovery.turnFailed(agent(), existing.control);
  await recovery.turnFailed(agent(existing.metadata), existing.control);
  assert.deepEqual(existing.calls, [
    "refresh", "reload", "refresh", `send:${continueMessage(failure)}`, `metadata:${JSON.stringify({ [continuedKey]: "retired-pod" })}`,
  ]);
});

test("no message when the user moved on, the agent is busy, the pod did not die, or the agent is a helper", async () => {
  const failure = async () => ({ ...oom, at: new Date().toISOString() });
  // The user sent a message while the agent was being reopened.
  const recovery = createCrashRecovery({ ...quick, lastFailure: failure });
  const moved = fakeAgent({ onReload: () => recovery.turnStarted("a1") });
  await recovery.turnFailed(agent(), moved.control);
  assert.ok(!moved.calls.some((call) => call.startsWith("send:")));
  // The failed turn still shows as active for a moment: recovery waits for it rather than giving up.
  let settling = 1;
  const lagging = fakeAgent();
  Object.defineProperty(lagging.control, "activeTurn", { get: () => (settling-- > 0 ? { id: "failed" } : null) });
  await createCrashRecovery({ ...quick, lastFailure: failure }).turnFailed(agent(), lagging.control);
  assert.ok(lagging.calls.includes("reload") && lagging.calls.some((call) => call.startsWith("send:")), JSON.stringify(lagging.calls));
  // Something else started a turn on the reopened agent.
  const busy = fakeAgent({ activeAfterReload: true });
  await createCrashRecovery({ ...quick, lastFailure: failure }).turnFailed(agent(), busy.control);
  assert.ok(!busy.calls.some((call) => call.startsWith("send:")));
  // An ordinary failed turn: the workspace is fine, or failed long ago.
  for (const lastFailure of [async () => undefined, async () => ({ ...oom, at: new Date(Date.now() - 3_600_000).toISOString() })]) {
    const fine = fakeAgent();
    await createCrashRecovery({ ...quick, lastFailure }).turnFailed(agent(), fine.control);
    assert.deepEqual(fine.calls, []);
  }
  // An idle agent whose turn fails for another reason 10 minutes after the crash is not told about it.
  const later = fakeAgent();
  await createCrashRecovery({ ...quick, lastFailure: async () => ({ ...oom, finishedAt: new Date(Date.now() - 600_000).toISOString() }) })
    .turnFailed(agent(), later.control);
  assert.deepEqual(later.calls, []);
  // A turn the user started while the crash was being confirmed is never interrupted.
  const recovering = createCrashRecovery({ ...quick, lastFailure: async () => { recovering.turnStarted("a1"); return { ...oom, at: new Date().toISOString() }; } });
  const user = fakeAgent();
  await recovering.turnFailed(agent(), user.control);
  assert.ok(!user.calls.includes("reload"), JSON.stringify(user.calls));
  // Background helpers and agents outside a workspace are left to their parent.
  const helper = fakeAgent();
  await createCrashRecovery({ ...quick, lastFailure: failure }).turnFailed(agent({}, { background: true }), helper.control);
  await createCrashRecovery({ ...quick, lastFailure: failure }).turnFailed(agent({}, { workspaceId: null }), helper.control);
  assert.deepEqual(helper.calls, []);
});

test("a pod that shows its failure only a moment after the turn failed is still recognized", async () => {
  let reads = 0;
  const recovery = createCrashRecovery({ ...quick, confirmDelaysMs: [0, 1],
    lastFailure: async () => (++reads > 1 ? { ...oom, at: new Date().toISOString() } : undefined) });
  const fake = fakeAgent();
  await recovery.turnFailed(agent(), fake.control);
  assert.ok(fake.calls.some((call) => call.startsWith("send:")));
});

test("restarts and kept crashes come from what the daemon saw, in one record for every badge", async () => {
  let clock = 0;
  const logs: string[] = [];
  let controllerFailure: InstanceFailure | undefined;
  const recovery = createCrashRecovery({ ...quick, lastFailure: async () => controllerFailure, now: () => clock, log: (m) => logs.push(m) });
  // A launch replaced a dead pod: shown for 10 minutes.
  recovery.restarted("ws", oom);
  assert.deepEqual(logs, ["KubePools: workspace restarted for workspace ws: OOMKilled in main (limit 6Gi)."]);
  assert.deepEqual(recovery.recentRestarts(),
    { ws: { reason: "OOMKilled in main (limit 6Gi)", short: "OOMKilled", at: new Date(0).toISOString(), kept: false } });
  clock = 11 * 60_000;
  assert.deepEqual(recovery.recentRestarts(), {});
  // A launch refused by the crash-loop guard: shown as kept until a launch succeeds, logged once.
  recovery.crashKept("ws2", { ...oom, at: "2026-12-02T15:00:00.000Z", replaced: false });
  recovery.crashKept("ws2", { ...oom, at: "2026-12-02T15:00:00.000Z", replaced: false });
  assert.equal(logs.filter((line) => /crashed again and was kept/.test(line)).length, 1);
  clock += 60 * 60_000;
  assert.equal(recovery.recentRestarts().ws2?.kept, true);
  recovery.launched("ws2");
  assert.deepEqual(recovery.recentRestarts(), {});
  // A failed turn whose pod the guard kept: shown, and no reopen or message.
  controllerFailure = { ...oom, podUid: "pod-9", replaced: false };
  const fake = fakeAgent();
  await recovery.turnFailed({ id: "a2", workspaceId: "ws3", background: false, metadata: {} }, fake.control);
  assert.deepEqual(fake.calls, []);
  assert.equal(recovery.recentRestarts().ws3?.kept, true);
  assert.equal(describeFailure({ reason: "Evicted", message: "The node was low on resource: memory." }),
    "Evicted: The node was low on resource: memory.");
  assert.equal(continueMessage({ reason: "PoolChanged" }),
    "The workspace was restarted because its pool changed. Running processes and Docker containers were lost. Continue where you left off.");
  recovery.restarted("ws9", { reason: "PoolChanged" });
  assert.equal(recovery.recentRestarts().ws9?.short, "pool changed");
  assert.equal(continueMessage({ reason: "SandboxUpdated" }),
    "The workspace was restarted after a controller update. Running processes and Docker containers were lost. Continue where you left off.");
  recovery.restarted("ws10", { reason: "SandboxUpdated" });
  assert.equal(recovery.recentRestarts().ws10?.short, "controller updated");
  assert.equal(describeFailure({ container: "main", reason: "Error", exitCode: 137, limit: "6Gi", likelyOOM: true }),
    "Killed in main (exit code 137, likely out of memory; limit 6Gi)");
});

const streamReset = "Codex app-server exited with code 255 and signal null\n" +
  "sandbox-exec: connection to the Gateway failed (ERR_HTTP2_STREAM_ERROR)";

test("a gateway stream reset reopens the existing agent and asks it to resume once", async () => {
  let clock = 0;
  const recovery = createCrashRecovery({ ...quick, now: () => clock, lastFailure: async () => undefined });
  const fake = fakeAgent({ reloadFailures: 1 });
  await recovery.turnFailed(agent(), fake.control, "turn-1", streamReset);
  assert.equal(fake.calls.filter((call) => call === "reload").length, 2);
  assert.deepEqual(fake.calls.filter((call) => call.startsWith("send:")), [`send:${gatewayResumeMessage}`]);

  const duplicate = fakeAgent();
  await recovery.turnFailed(agent(fake.metadata), duplicate.control, "turn-2", streamReset);
  clock += 180_000;
  await recovery.turnFailed(agent(fake.metadata), duplicate.control, "turn-1", streamReset);
  assert.deepEqual(duplicate.calls, []);
});

test("gateway recovery skips unrelated failures and stops if the user moves on", async () => {
  const recovery = createCrashRecovery({ ...quick, lastFailure: async () => undefined });
  const unrelated = fakeAgent();
  await recovery.turnFailed(agent(), unrelated.control, "turn-1",
    "Codex app-server exited with code 255 and signal null\nHTTP 500: MCP server failed");
  assert.deepEqual(unrelated.calls, []);

  const moved = fakeAgent({ onReload: () => recovery.turnStarted("a1") });
  await recovery.turnFailed(agent(), moved.control, "turn-2", streamReset);
  assert.ok(moved.calls.includes("reload"));
  assert.ok(!moved.calls.some((call) => call.startsWith("send:")));
});

test("a missing reload result does not trigger a resume prompt", async () => {
  const recovery = createCrashRecovery({ ...quick, lastFailure: async () => undefined });
  const fake = fakeAgent();
  fake.control.reload = async () => null;
  await recovery.turnFailed(agent(), fake.control, "turn-1", streamReset);
  assert.ok(!fake.calls.some((call) => call.startsWith("send:")));
});

test("exhausted startup attempts leave the crash eligible for a later recovery", async () => {
  const recovery = createCrashRecovery({ ...quick, lastFailure: async () => oom });
  const failed = fakeAgent({ reloadFailures: 3 });
  await recovery.turnFailed(agent(), failed.control);
  assert.equal(failed.metadata[continuedKey], undefined);
  const reopened = fakeAgent();
  await recovery.turnFailed(agent(failed.metadata), reopened.control);
  assert.equal(reopened.metadata[continuedKey], oom.podUid);
});

const lostWorkspace = "Codex app-server exited with code 255 and signal null\n" +
  "ERROR worker quit with fatal: Transport channel closed\nLost the connection to the workspace.";

test("workspace disconnect waits for readiness and resumes exactly once", async () => {
  let checks = 0;
  const recovery = createCrashRecovery({ ...quick, lastFailure: async () => undefined,
    async workspaceReady() {
      if (++checks === 1) throw new Error("offline");
      return checks === 3;
    },
  });
  const fake = fakeAgent();
  const pending = recovery.turnFailed(agent(), fake.control, "lost", lostWorkspace);
  assert.equal(recovery.isReconnecting("ws"), true);
  await pending;
  assert.equal(checks, 3);
  assert.equal(recovery.isReconnecting("ws"), false);
  assert.equal(fake.calls.filter(call => call === "reload").length, 1);
  assert.deepEqual(fake.calls.filter(call => call.startsWith("send:")), [`send:${gatewayResumeMessage}`]);
});

test("manual resume during a readiness check cancels automatic recovery", async () => {
  const recovery = createCrashRecovery({ ...quick, lastFailure: async () => undefined,
    async workspaceReady() { recovery.turnStarted("a1"); return true; },
  });
  const fake = fakeAgent();
  await recovery.turnFailed(agent(), fake.control, "lost", lostWorkspace);
  assert.equal(recovery.isReconnecting("ws"), false);
  assert.ok(!fake.calls.includes("reload"));
});

const exit137 = "[System Error] Codex app-server exited with code 137 and signal null\nERROR worker quit with fatal: Transport channel closed";

test("Codex 137 checks readiness, resumes once and warns on repeated kills", async () => {
  let checks = 0;
  const logs: string[] = [];
  const recovery = createCrashRecovery({ ...quick, lastFailure: async () => undefined,
    log: message => logs.push(message), memoryDiagnostics: async () => "oom_kill=2",
    workspaceReady: async () => ++checks === 2 });
  const fake = fakeAgent();
  await recovery.turnFailed(agent(), fake.control, "lost", exit137);
  assert.equal(checks, 2);
  assert.deepEqual(fake.calls.filter(call => call.startsWith("send:")), [`send:${killedResumeMessage}`]);
  assert.ok(logs.some(line => line.includes("oom_kill=2")));
  await recovery.turnFailed(agent(fake.metadata), fake.control, "retry", exit137);
  assert.ok(logs.some(line => line.includes("Possible memory pressure")));
  assert.equal(fake.calls.filter(call => call === "reload").length, 1);
});

test("exit 137 requires a routed, ready workspace and a Codex failure", async () => {
  for (const [summary, ready, message] of [
    [undefined, true, exit137], ["unavailable", false, exit137], ["unavailable", true, "Shell exited with code 137"],
  ] as const) {
    const fake = fakeAgent();
    const recovery = createCrashRecovery({ ...quick, lastFailure: async () => undefined,
      memoryDiagnostics: async () => summary, workspaceReady: async () => ready });
    await recovery.turnFailed(agent(), fake.control, "lost", message);
    assert.ok(!fake.calls.includes("reload"));
  }
});

test("memory diagnostics keep the byte limit separate from event counts and discard unrelated output", () => {
  assert.equal(memorySummary("current 10\npeak 20\nmax 30\nmax 1\noom 3\noom_kill 2\nunrelated output"),
    "cgroup memory (bytes, cumulative event counts): current=10 peak=20 max=30 oom=3 oom_kill=2");
  assert.equal(memorySummary("permission denied"), "memory counters unavailable");
});

test("an unconfirmed writer or missing rollout stops recovery without sending", async () => {
  for (const stuck of [true, false]) {
    const fake = fakeAgent();
    let attempts = 0;
    fake.control.reload = async () => { attempts++; throw new Error("no rollout found for thread id abc"); };
    const recovery = createCrashRecovery({ ...quick, lastFailure: async () => undefined,
      memoryDiagnostics: async () => "unavailable", workspaceReady: async () => stuck ? "blocked" as const : true });
    await recovery.turnFailed(agent(), fake.control, "lost", exit137);
    assert.equal(attempts, stuck ? 0 : 1);
    assert.ok(!fake.calls.some(call => call.startsWith("send:")));
  }
});

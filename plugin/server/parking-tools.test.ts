import assert from "node:assert/strict";
import { test } from "node:test";
import type { AgentToolContext, AgentToolDefinition } from "@getpaseo/plugin/server";
import { parkingTools } from "./parking-tools.js";
import type { ParkingStatus } from "../shared/parking.js";

const input = { workspaceId: "target", operationId: "63000000-0000-4000-8000-000000000001", expectedRevision: "a".repeat(64) };

function fixture(afterRead?: () => void) {
  const child = { id: "6de0297d-a761-40fe-85e0-84339311ca3b", provider: "codex", workspaceId: "target",
    status: "idle", waitingOn: 0, pendingPermissions: [] as string[], backgroundWork: { count: 0 },
    labels: { "paseo.parent-agent-id": "parent", "paseo.parent-server-id": "host" } };
  const owners = [child];
  const target = { id: "target", projectId: "project" };
  const controller = new AbortController();
  const context = {
    agent: { id: "parent", workspaceId: "source" }, signal: controller.signal,
    paseo: {
      hosts: { list: async () => ({ self: { serverId: "host" } }) },
      workspaces: { ref: (id: string) => ({ refresh: async () => id === "target" ? target : { id, projectId: "project" } }) },
      agents: { list: async ({ page, includeBackground }: { page: { cursor?: string }; includeBackground: boolean }) => {
        assert.equal(includeBackground, true);
        return page.cursor ? { entries: owners.map(agent => ({ agent })), pageInfo: { hasMore: false } }
          : { entries: [], pageInfo: { hasMore: true, nextCursor: "next" } };
      } },
    },
  } as unknown as AgentToolContext;
  const calls: unknown[] = [];
  const current: ParkingStatus = { workspaceId: "target", revision: input.expectedRevision, state: "running", canPark: true, canRequeue: false };
  const [status, park, requeue, preflight] = parkingTools(async (_, ...args) => {
    if (args[0] !== "status") {
      await args[2]();
      calls.push(args.slice(0, 2));
    } else {
      calls.push(args);
      afterRead?.();
    }
    return current;
  });
  async function run(tool: AgentToolDefinition, value: unknown = input) {
    return tool.execute(tool.input.parse(value), context);
  }
  return { child, owners, target, controller, calls, current, status, park, requeue, preflight, run };
}

test("parking tools distinguish availability from receipt lookup and pin the requested revision", async () => {
  const { calls, current, status, park, requeue, run } = fixture();
  const query = { workspaceId: input.workspaceId };
  const receipt = { ...query, operationId: input.operationId };
  assert.deepEqual([status.name, park.name, requeue.name], ["kubepools_parking_status", "kubepools_park", "kubepools_requeue"]);
  assert.deepEqual((await run(status, query)).structuredContent, current);
  await run(status, receipt);
  await run(park);
  await assert.rejects(run(park, { ...input, expectedRevision: "b".repeat(64) }), /eligible/);
  await assert.rejects(run(requeue), /eligible/);
  Object.assign(current, { state: "parked", canPark: false, canRequeue: true });
  await run(requeue);
  const read = ["status", query, true];
  assert.deepEqual(calls, [["status", { ...query, operationId: undefined }, true], ["status", receipt, undefined],
    read, ["park", input], read, read, read, ["requeue", input]]);
});

test("reject self, empty, shared, foreign, busy or unauthorized child workspaces before any Gateway calls", async () => {
  const { child, owners, controller, target, calls, status, park, run } = fixture();
  await assert.rejects(run(status, { workspaceId: "source" }));
  await assert.rejects(run(park, { ...input, privileged: true }));
  await assert.rejects(run(park, { ...input, operationId: "invalid" }));
  owners.pop();
  await assert.rejects(run(park));
  owners.push(child, child);
  await assert.rejects(run(park));
  owners.pop();
  target.projectId = "other";
  await assert.rejects(run(park));
  target.projectId = "project";
  for (const key of ["paseo.parent-agent-id", "paseo.parent-server-id"] as const) {
    const saved = child.labels[key];
    child.labels[key] = "other";
    await assert.rejects(run(status, { workspaceId: "target" }));
    child.labels[key] = saved;
  }
  child.status = "running";
  await assert.rejects(run(park));
  child.status = "idle";
  child.backgroundWork.count = 1;
  await assert.rejects(run(park));
  child.backgroundWork.count = 0;
  child.pendingPermissions.push("approval");
  await assert.rejects(run(park));
  child.pendingPermissions.pop();
  controller.abort();
  await assert.rejects(run(park));
  assert.deepEqual(calls, []);
});

test("preflight checks the exact idle session twice and never submits a change", async () => {
  const { child, current, calls, preflight, run } = fixture();
  const intent = { workspaceId: "target", agentId: child.id, checkpointVerified: true, dispatchPaused: true, providerOnly: true };
  await assert.rejects(run(preflight, intent));
  Object.assign(child, { persistence: { provider: "codex", sessionId: "saved" } });
  await assert.rejects(run(preflight, intent)); // already eligible
  Object.assign(current, { canPark: false, holdReason: "activity_unverified" });
  for (const key of ["checkpointVerified", "dispatchPaused", "providerOnly"]) {
    await assert.rejects(run(preflight, { ...intent, [key]: false }));
  }
  await assert.rejects(run(preflight, { ...intent, agentId: input.operationId }));
  Reflect.deleteProperty(child, "waitingOn");
  await assert.rejects(run(preflight, intent), /Cannot verify/);
  child.waitingOn = 0;
  const result = await run(preflight, intent);
  assert.match(result.text!, /kill_agent once/);
  child.status = "closed";
  await assert.rejects(run(preflight, intent));
  assert.deepEqual(calls, Array(2).fill(["status", { workspaceId: "target" }, true]));
});

test("only saved closed children can park and requeue; no prompt, reload or archive", async () => {
  const { child, current, park, requeue, run } = fixture();
  child.status = "closed";
  await assert.rejects(run(park));
  Object.assign(child, { persistence: { provider: "codex", sessionId: "saved" } });
  await run(park);
  Object.assign(current, { state: "parked", canPark: false, canRequeue: true });
  await run(requeue);
  for (const field of ["waitingOn", "activeTurn", "nextTurnPending", "providerUnavailable", "lastError"]) {
    Object.assign(child, { [field]: 1 });
    await assert.rejects(run(requeue));
    Reflect.deleteProperty(child, field);
  }
});

test("a replacement, new turn or changed session during discovery blocks submission", async () => {
  for (const patch of [{ id: "replacement" }, { status: "running" }, { pendingPermissions: ["approval"] },
    { persistence: { provider: "codex", sessionId: "other" } }, { updatedAt: "changed" }]) {
    const { child, park, run, calls } = fixture(() => { Object.assign(child, patch); });
    await assert.rejects(run(park));
    assert.deepEqual(calls, [["status", { workspaceId: "target" }, true]]);
  }
});

import assert from "node:assert/strict";
import { test } from "node:test";
import type { PluginHandlerContext } from "@getpaseo/plugin/server";
import { workspaceBadges, type BadgeAssignment } from "../shared/contracts.js";
import { executionKey } from "../shared/execution.js";
import { settingsSchema } from "../shared/settings.js";

test("sidebar observations are scoped, passive, bounded and independent of management state", async t => {
  const grant = { id: "compute", label: "Compute", privileged: true, controller: "backend" };
  const connection = { id: "demo", name: "Demo", gateway: true, controllerUrl: "https://gateway", tokenFile: "/token" };
  const route = { pool: grant.id, privileged: true, connectionId: connection.id };
  const row = (workspaceId: string): BadgeAssignment => ({ workspaceId, pool: route.pool, privileged: true });
  const pod = { name: "workspace-physical", controller: "backend", namespace: "pool", profile: route.pool,
    warmPool: false, state: "ready", phase: "Running", workspaceId: "linked" };
  const values = settingsSchema.parse({ connections: [connection], localWorkspaces: ["local"],
    workspaces: [{ id: "legacy", pool: route.pool, connectionId: connection.id }] });
  let revision = "r", version = 0, lookup = "parked";
  let grants = [grant], pods: unknown[] = [pod], unavailable: string[] = [];
  let onInventory = () => {}, onLookup = async (_id: string) => {};
  const reads: string[] = [];
  const inventories: string[][] = [];
  const parked = new Set(["absent", "late"]);
  const entries = ["linked", "legacy", "local", "absent", "checkout", "setup", "launch", "skip",
    ...Array.from({ length: 128 }, (_, i) => "cold" + i), "late"].map(id => ({
    id, name: "Same name", metadata: { [executionKey]: { ...route } }, projectRootPath: id, archivingAt: null as string | null,
  }));
  const target = entries.find(e => e.id === "absent")!;
  const unrelated = Array.from({ length: 200 }, (_, i) => ({ id: "other" + i }));
  const context = { paseo: { workspaces: {
    list: async ({ page }: { page: { cursor?: string; limit: number } }) => {
      assert.equal(page.limit, 200);
      return page.cursor === "more" ? { entries, pageInfo: {} } : { entries: unrelated, pageInfo: { nextCursor: "more" } };
    },
  } } } as unknown as PluginHandlerContext;
  t.mock.module(new URL("./controller.ts", import.meta.url), { namedExports: {
    ControllerError: class extends Error {}, GatewayUnavailable: class extends Error {},
    pools: async () => grants,
    badgeInventory: async (c: typeof connection, workspaceIds: string[]) => {
      assert.equal(c.id, connection.id);
      inventories.push(workspaceIds);
      onInventory();
      return { pods, unavailable };
    },
    parkingRequest: async (c: Record<string, unknown>, action: string, query: { workspaceId: string }) => {
      assert.equal(c.id, connection.id);
      assert.deepEqual(c.expected, { pool: grant.id, privileged: true });
      assert.equal(action, "status");
      assert.deepEqual(Object.keys(query), ["workspaceId"]);
      reads.push(query.workspaceId);
      await onLookup(query.workspaceId);
      if (lookup === "offline") throw new Error("offline");
      return { workspaceId: query.workspaceId, state: parked.has(query.workspaceId) ? lookup : "held" };
    },
  } });
  const { createBadgeReader } = await import("./workspace-badges.js");
  const reader = (budget?: number) => createBadgeReader({
    settings: { read: async () => ({ status: "ready", revision, values }), subscribe: () => () => {} },
    observationVersion: id => id === "skip" ? undefined : version,
    provisioning: id => id === "launch",
    checkout: async cwd => cwd === "checkout" ? "moving" : undefined,
    setup: async id => id === "setup" ? { state: "pending", startedAt: "now" } : undefined,
  }, budget);
  let observe = reader();
  const read = async (...rows: BadgeAssignment[]) => {
    const input = workspaceBadges.input.parse({ connectionId: "demo", revision: "r", rows });
    return workspaceBadges.output.parse(await observe(input, context));
  };

  const exact = ["repo/feature", "repo%2Ffeature", "café", "cafe\u0301", "🌱".repeat(100)];
  for (const id of exact) {
    entries.push({ ...target, id });
    parked.add(id);
    assert.deepEqual((await read(row(id))).filter(r => r.parked).map(r => r.workspaceId), [id]);
  }
  assert.deepEqual(reads, exact);
  for (const id of ["", "a\0b", "\ud800", "\udfff", "🌱".repeat(100) + "x"]) {
    await assert.rejects(read(row(id)));
  }
  assert.deepEqual(reads, exact);
  reads.length = inventories.length = 0;
  const a = row("absent"), b = row("linked");
  const result = await read(a, b, row("local"), row("missing"), row("skip"), row("checkout"), row("setup"), row("launch"));
  assert.deepEqual(inventories, [["linked", "absent", "checkout", "setup", "launch"]]);
  assert.deepEqual(reads, ["absent"]);
  assert.deepEqual(result.filter(r => r.parked).map(r => r.workspaceId), ["absent"]);
  assert.equal(result.find(r => r.workspaceId === "linked")?.sandbox, "running");
  assert.equal(result.find(r => r.workspaceId === "launch")?.sandbox, "starting");
  assert.equal(result.find(r => r.workspaceId === "setup")?.setup?.state, "pending");
  assert.equal(result.find(r => r.workspaceId === "checkout")?.checkout, "moving");
  assert.deepEqual(await read(a, a), []);
  assert.deepEqual(await read({ ...a, privileged: false }), []);

  for (const state of ["running", "restoring", "parking", "queued", "unknown", "held"]) {
    lookup = state;
    assert.equal((await read(a))[0].parked, undefined, state);
  }
  reads.length = 0;
  await read(a);
  assert.equal(reads.length, 0, "held workspace backs off");
  version++;
  lookup = "offline";
  assert.equal((await read(a))[0].parked, undefined);
  lookup = "parked";
  version++;
  reads.length = 0;
  for (const links of [[pod, pod], [{ ...pod, profile: "other" }], [{ ...pod, warmPool: true }],
    [{ ...pod, controller: "other" }], [{}]]) {
    pods = links;
    assert.equal((await read(b))[0].parked, undefined);
  }
  pods = [];
  for (const allowed of [[], [grant, grant], [{ ...grant, privileged: false }]]) {
    grants = allowed;
    await read(a);
  }
  grants = [grant];
  unavailable = ["backend"];
  await read(a);
  unavailable = [];
  const legacy = { workspaceId: "legacy", pool: route.pool };
  await read(legacy);
  pods = [{ ...pod, workspaceId: "legacy", state: "terminating" }];
  assert.equal((await read(legacy))[0].sandbox, "stopping");
  pods = [{ ...pod, workspaceId: "legacy", state: "terminating", stuckTerminatingSeconds: 700 }];
  assert.equal((await read(legacy))[0].sandbox, "stuck");
  assert.equal(reads.length, 0);

  // The host can change during any lookup, including an ordinary linked row.
  pods = [pod];
  onInventory = () => { revision = "new"; };
  assert.deepEqual(await read(b), []);
  revision = "r";
  pods = [{}];
  assert.deepEqual(await read(b), []);
  revision = "r";
  onInventory = () => {};
  pods = [pod];
  onLookup = async () => { target.metadata[executionKey].pool = "other"; };
  assert.deepEqual(await read(a), []);
  target.metadata[executionKey].pool = grant.id;
  lookup = "running";
  onLookup = async () => { target.archivingAt = "now"; };
  assert.deepEqual(await read(a), []);
  target.archivingAt = null;
  lookup = "parked";
  onLookup = async () => { version++; };
  assert.deepEqual(await read(a), []);
  onLookup = async id => { if (id === "cold0") values.localWorkspaces.push("cold4"); };
  await read(...Array.from({ length: 5 }, (_, i) => row("cold" + i)));
  assert.ok(!reads.includes("cold4"), "later group rechecks local override");
  values.localWorkspaces.pop();

  // Slow callers cannot delay linked results for a full RPC or starve later rows.
  reads.length = 0;
  observe = reader(100);
  let release!: () => void;
  const delayed = new Promise<void>(resolve => { release = resolve; });
  onLookup = async id => { if (/^cold[0-3]$/.test(id)) await delayed; };
  const many = [b, ...Array.from({ length: 126 }, (_, i) => row("cold" + i)), row("late")];
  const [first, duplicate] = await Promise.all([read(...many), read(...many)]);
  assert.equal(first.find(r => r.workspaceId === "linked")?.sandbox, "running");
  assert.equal(duplicate.some(r => r.parked), false);
  assert.equal(new Set(reads).size, reads.length, "overlapping observers share in-flight lookups");
  assert.deepEqual(reads.slice(0, 4), ["cold0", "cold1", "cold2", "cold3"]);
  const next = await read(b, ...many.slice(1, 5), row("late"));
  assert.ok(next.find(r => r.workspaceId === "late")?.parked);
  release();

  // Each group consumes a poll budget. When the third poll arrives the first
  // group is eligible again, but the ninth workspace must still get its turn.
  observe = reader();
  reads.length = 0;
  let now = Date.now();
  t.mock.method(Date, "now", () => now);
  onLookup = async () => { if (reads.length % 4 === 0) now += 4_001; };
  const nine = [...many.slice(1, 9), row("late")];
  for (let poll = 0; poll < 6; poll++) {
    await read(...nine);
    now += 30_000;
  }
  assert.deepEqual(reads.slice(0, 9), nine.map(r => r.workspaceId));
  assert.ok(reads.filter(id => id === "late").length >= 2);
});

import assert from "node:assert/strict";
import { test } from "node:test";
import type { PluginHandlerContext, PluginServerContext } from "@getpaseo/plugin/server";
import { parkingLookup, type ParkingStatus } from "../shared/parking.js";
import { workspaceBadges } from "../shared/contracts.js";
import { settingsSchema } from "../shared/settings.js";

test("one restored assignment and four historical assignments use independent, current evidence", async t => {
  const connection = { id: "demo", name: "Demo", gateway: true, controllerUrl: "https://gateway", tokenFile: "/token" };
  const rows = ["now", "old1", "old2", "old3", "old4"].map(workspaceId => ({
    workspaceId, pool: workspaceId === "now" ? "compute" : "standard", privileged: workspaceId === "now",
  }));
  const grants = [{ id: "standard", controller: "shared", label: "General", privileged: false },
    { id: "compute", controller: "special", label: "Compute", privileged: true }];
  const values = settingsSchema.parse({ connections: [connection], workspaces: rows.map(({workspaceId, ...route}) =>
    ({ id: workspaceId, connectionId: connection.id, ...route })) });
  const entries = rows.map(r => ({ id: r.workspaceId, projectRootPath: "/sample" }));
  const context = { paseo: { workspaces: {
    list: async () => ({ entries, pageInfo: {} }),
    ref: (id: string) => ({ refresh: async () => entries.find(w => w.id === id) }),
  } } } as unknown as PluginHandlerContext;
  const pod = { name: "workspace-physical", controller: "special", namespace: "pool", profile: "compute",
    warmPool: false, state: "ready", phase: "Running" };
  let version = 0, legacy = false, fail = false, mode = "held";
  let unavailable: string[] = [], pods: unknown[] = [];
  let reads = 0;
  let retained = false;
  let delay: (() => Promise<void>) | undefined;
  t.mock.module(new URL("./controller.ts", import.meta.url), { namedExports: {
    ControllerError: class extends Error {}, GatewayUnavailable: class extends Error {},
    pools: async () => grants,
    badgeInventory: async () => {
      if (fail) throw new Error("transport");
      return { pods, unavailable };
    },
    parkingRequest: async (route: { availability: boolean; expected: {pool: string; privileged: boolean} },
      action: string, query: { workspaceId: string }) => {
      reads++;
      const { workspaceId } = query;
      const { pool, privileged } = rows.find(row => row.workspaceId === workspaceId)!;
      assert.deepEqual(route.expected, { pool, privileged });
      assert.equal(route.availability, true);
      assert.equal(action, "status");
      assert.deepEqual(query, { workspaceId });
      if (mode === "no_route") return { workspaceId, state: "held", holdReason: mode };
      if (mode === "offline") throw new Error("offline");
      if (mode !== "held") return { workspaceId, state: mode };
      const current = retained;
      await delay?.();
      return { workspaceId, state: "held", holdReason: privileged || current
        ? legacy ? "authority_unavailable" : "no_active_instance"
        : legacy ? "gateway_unavailable" : "not_enrolled" };
    },
  } });
  const { createBadgeReader } = await import("./workspace-badges.js");
  const { registerParking } = await import("./parking.js");
  const settings = { read: async () => ({ status: "ready" as const, revision: "r", values }), subscribe: () => () => {} };
  let lookup!: (q: {workspaceId: string; availability: true}, ctx: PluginHandlerContext) => Promise<ParkingStatus>;
  const guard = registerParking({
    handle(contract: unknown, handler: typeof lookup) { if (contract === parkingLookup) lookup = handler; },
  } as unknown as PluginServerContext, { settings, reserve: () => () => {}, unavailable: () => false, busy: () => false });
  const observe = createBadgeReader({
    settings, observationVersion: id => version + guard.observationVersion(id)!,
    provisioning: () => false, checkout: async () => undefined, setup: async () => undefined,
  });
  const read = async (batch = rows) => workspaceBadges.output.parse(await observe({
    connectionId: connection.id, revision: "r", rows: batch, availability: true,
  }, context));
  const current = await read();
  assert.equal(reads, 5);
  assert.deepEqual(current.map(r => r.label), ["Compute", "General", "General", "General", "General"]);
  assert.deepEqual(current.map(r => r.availability), ["no_active_instance", ...Array(4).fill("not_enrolled")]);
  assert.deepEqual(current.map(r => r.sandbox), ["absent", ...Array(4).fill("unknown")]);
  assert.ok(current.every(row => !row.parked && row.noVisiblePods));
  // An explicit check must defeat a cached refusal and prevent an older
  // in-flight poll from reinstating it. Another assignment keeps its turn.
  const ordinaryRows = rows.slice(1, 3);
  const explicit = () => lookup({ workspaceId: "old1", availability: true }, context);
  retained = true;
  assert.equal((await explicit()).holdReason, "no_active_instance");
  const fresh = await read(ordinaryRows);
  assert.deepEqual(fresh.map(row => row.availability), ["no_active_instance", "not_enrolled"]);
  assert.equal(reads, 7, "the second row must retain its cooldown");
  retained = false;
  let release!: () => void;
  let begin!: () => void;
  const started = new Promise<void>(resolve => { begin = resolve; });
  delay = () => new Promise(resolve => { release = resolve; begin(); });
  const earlier = read(ordinaryRows);
  await started;
  delay = undefined;
  retained = true;
  assert.equal((await explicit()).holdReason, "no_active_instance");
  release();
  assert.deepEqual((await earlier).map(row => row.workspaceId), ["old2"]);
  assert.equal((await read(ordinaryRows))[0].availability, "no_active_instance");
  retained = false;
  legacy = true;
  version++;
  const old = await read();
  assert.deepEqual(old.map(r => r.availability), ["authority_unavailable", ...Array(4).fill("gateway_unavailable")]);
  assert.ok(old.every(r => r.sandbox === "unknown" && r.noVisiblePods && !r.parked));

  const one = () => read(rows.slice(0, 1)).then(result => result[0]);
  version++;
  reads = 0;
  unavailable = ["special"];
  assert.equal((await one()).noVisiblePods, undefined);
  unavailable = [];
  fail = true;
  assert.equal((await one()).sandbox, "unknown");
  fail = false;
  pods = [pod];
  assert.equal((await one()).noVisiblePods, undefined, "missing link");
  const linked = { ...pod, workspaceId: "now" };
  pods = [linked, linked];
  assert.equal((await one()).availability, "conflict");
  pods = [linked];
  assert.equal((await one()).sandbox, "running");
  assert.equal(reads, 0);
  legacy = false;
  pods = [{ ...pod, profile: "standard", controller: "shared", workspaceId: "old1" }];
  const [, ordinary] = await read(rows.slice(1, 3));
  assert.equal(ordinary.inventoryClear, true, "an independently linked sibling does not block review");
  assert.equal(ordinary.noVisiblePods, undefined);
  assert.equal(ordinary.availability, "not_enrolled");
  pods = [];
  mode = "no_route";
  const freshInstall = await one();
  assert.equal(freshInstall.availability, "no_route");
  assert.equal(freshInstall.sandbox, "unknown");
  assert.ok(!freshInstall.parked);
  // A launch must be visible on the next poll without a refusal cooldown.
  for (const transition of ["running", "parking", "queued", "restoring", "parked", "running", "offline"]) {
    mode = transition;
    const observed = await one();
    assert.equal(!!observed.parked, mode === "parked");
    if (mode === "running") assert.equal(observed.sandbox, "running");
    else if (mode !== "parked") assert.equal(observed.availability, mode === "offline" ? "transport" : mode);
  }
});

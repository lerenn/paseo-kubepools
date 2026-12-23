import assert from "node:assert/strict";
import { EventEmitter } from "node:events";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import type { PluginHandlerContext, PluginServerContext } from "@getpaseo/plugin/server";
import type { z } from "zod";
import { executionKey } from "../shared/execution.js";
import { settingsSchema } from "../shared/settings.js";
import type { ParkingStatus } from "../shared/parking.js";

test("management RPCs use only the assigned Gateway and reconcile lost replies by ID", async (t) => {
  const temp = mkdtempSync(join(tmpdir(), "manager-"));
  t.after(() => rmSync(temp, { recursive: true, force: true }));
  const gateway = { id: "remote", name: "Remote", gateway: true, controllerUrl: "https://gateway.example.test",
    tokenFile: join(temp, "identity"), caFile: join(temp, "trust") };
  writeFileSync(gateway.tokenFile, "synthetic");
  writeFileSync(gateway.caFile, "trust");
  const assignment = { connectionId: gateway.id, pool: "compute", privileged: true };
  const id = "target";
  const park = { workspaceId: id, operationId: "63000000-0000-4000-8000-000000000001", expectedRevision: "a".repeat(64) };
  const back = { ...park, operationId: "63000000-0000-4000-8000-000000000002", expectedRevision: "b".repeat(64) };
  const expected = { expectedProfile: "compute", expectedPrivileged: true };
  const config = settingsSchema.parse({ connections: [gateway] });
  let revision = "r1", locked = 0, busy = false, archived = false, privileged = true;
  const workspace = { id, metadata: { [executionKey]: assignment }, archivingAt: null as string | null };
  let duringDiscovery = () => {};
  let delayDiscovery: ((fail: () => void) => void) | undefined;
  const calls: unknown[] = [];
  let lose = false, failDiscovery = false;
  let reply: ParkingStatus = { workspaceId: id, revision: park.expectedRevision, state: "running", canPark: true, canRequeue: false };
  t.mock.module("node:https", { namedExports: {
    request(url: URL, opts: { method: string; headers: Record<string, string>; rejectUnauthorized: boolean; ca: Buffer },
      receive: (r: EventEmitter) => void) {
      assert.equal(locked, 1);
      assert.equal(url.origin, gateway.controllerUrl);
      assert.equal(opts.headers.authorization, "Bearer synthetic");
      assert.equal(opts.ca.toString(), "trust");
      assert.equal(opts.rejectUnauthorized, true);
      const req = new EventEmitter();
      return Object.assign(req, {
        end(body?: string) {
          const discovery = url.pathname === "/v1/gateway/profiles";
          assert.equal(opts.method, discovery ? "GET" : "POST");
          if (discovery && delayDiscovery) return delayDiscovery(() => req.emit("error", new Error("unavailable")));
          if (discovery && failDiscovery) return req.emit("error", new Error("unavailable"));
          if (discovery) duringDiscovery();
          else {
            assert.equal(opts.headers["x-paseo-sandbox-api"], "2");
            calls.push([url.pathname, JSON.parse(body!)]);
            if (lose) {
              lose = false;
              return req.emit("error", new Error("unconfirmed"));
            }
          }
          const headers = { "content-type": "application/json", "x-paseo-sandbox-api": "2" };
          const res = Object.assign(new EventEmitter(), { headers, statusCode: 200 });
          receive(res);
          res.emit("data", Buffer.from(JSON.stringify(discovery ?
            { profiles: [{ id: "compute", label: "Compute", privileged }] } : reply)));
          res.emit("end");
        },
      });
    },
  } });
  const { registerParking } = await import("./parking.js");
  type Contract = { name: string; input: z.ZodType; output: z.ZodType };
  type Handler = (input: unknown, ctx: PluginHandlerContext) => Promise<unknown>;
  const handlers = new Map<string, (input: unknown) => Promise<ParkingStatus>>();
  const context = { paseo: { workspaces: { ref: () => ({ refresh: async () => workspace }) } } } as unknown as PluginHandlerContext;
  const guard = registerParking({
    handle(contract: Contract, handler: Handler) {
      handlers.set(contract.name, async input =>
        contract.output.parse(await handler(contract.input.parse(input), context)) as ParkingStatus);
    },
  } as unknown as PluginServerContext, {
    settings: { read: async () => ({ status: "ready", revision, values: config }), subscribe: () => () => {} },
    reserve() { locked++; return () => { locked--; }; },
    unavailable: () => archived,
    busy: () => busy,
  });
  assert.deepEqual([...handlers.keys()], ["parking.status", "parking.park", "parking.requeue"]);
  const status = handlers.get("parking.status")!, submit = handlers.get("parking.park")!, requeue = handlers.get("parking.requeue")!;
  assert.equal((await status({ workspaceId: id })).canPark, true);
  const initial = reply;
  reply = { workspaceId: id, state: "held", revision: "unavailable", canPark: false, canRequeue: false, holdReason: "not_enrolled" };
  await assert.rejects(status({ workspaceId: id }), /unavailable/);
  assert.deepEqual(await status({ workspaceId: id, availability: true }), reply);
  await assert.rejects(status({ workspaceId: id, operationId: park.operationId, availability: true }));
  await assert.rejects(submit({ ...park, availability: true }));
  assert.equal(guard.recovery(id), undefined);
  reply = initial;
  calls.length = 0;
  for (const key of ["controllerUrl", "authorization", "connectionId", "pool", "profile", "privileged", "expectedProfile", "expectedPrivileged", "tokenFile", "caFile"]) {
    await assert.rejects(submit({ ...park, [key]: "other" }));
  }
  await assert.rejects(status(park));
  await assert.rejects(submit({ ...park, operationId: "reused" }));
  await assert.rejects(submit({ workspaceId: id, operationId: "63000000-0000-4000-8000-000000000001" }));
  assert.equal((await submit({ ...park, workspaceId: "other" })).state, "held");
  workspace.archivingAt = "2026-01-01";
  assert.equal((await submit(park)).state, "held");
  workspace.archivingAt = null;
  config.localWorkspaces.push(id);
  assert.equal((await submit(park)).state, "held");
  config.localWorkspaces.pop();
  privileged = false;
  assert.equal((await submit(park)).state, "held");
  failDiscovery = true;
  assert.equal((await submit(park)).holdReason, "gateway_unavailable");
  failDiscovery = false;
  privileged = true;
  duringDiscovery = () => { revision = "r2"; };
  assert.equal((await submit(park)).state, "held");
  duringDiscovery = () => { archived = true; };
  assert.equal((await submit(park)).state, "held");
  archived = false;
  duringDiscovery = () => { busy = true; };
  assert.equal((await submit(park)).holdReason, "not_eligible");
  assert.equal(guard.protectedWorkspace(id), false);
  assert.equal(guard.recovery(id), undefined);
  const stopped = guard.beginStop(id);
  assert.equal(guard.observationVersion(id), undefined);
  assert.equal((await submit(park)).state, "held");
  stopped();
  busy = false;
  duringDiscovery = () => {};
  assert.equal(locked, 0);
  assert.deepEqual(calls, []);

  // Client A is still checking its assignment when client B requests a change.
  const competitor = { ...park, operationId: "63000000-0000-4000-8000-000000000004" };
  const discovery = new Promise<() => void>(resolve => { delayDiscovery = resolve; });
  const first = submit(park);
  const refuseDiscovery = await discovery;
  delayDiscovery = undefined;
  try {
    const held = await submit(competitor);
    assert.equal(held.state, "held");
    assert.equal(held.operationId, competitor.operationId);
    await assert.rejects(submit(park), /already in progress/);
    assert.equal(guard.protectedWorkspace(id), true);
    assert.equal(guard.observationVersion(id), undefined);
    assert.equal(guard.recovery(id), undefined);
    assert.equal(locked, 1);
  } finally {
    refuseDiscovery();
  }
  assert.equal((await first).holdReason, "gateway_unavailable");
  assert.equal(guard.protectedWorkspace(id), false);
  assert.equal(locked, 0);
  assert.deepEqual(calls, []);

  // A Gateway refusal never triggers another write.
  reply = { workspaceId: id, state: "held", revision: "unavailable", canPark: false, canRequeue: false, holdReason: "gateway_unavailable" };
  assert.equal((await status({ workspaceId: id })).state, "held");
  config.workspaces.push({ id, ...assignment });
  calls.length = 0;
  reply = { ...parked(), canRequeue: false };
  lose = true;
  const sending = submit(park);
  assert.throws(() => guard.beginStop(id));
  await assert.rejects(submit(park), /already in progress/);
  assert.deepEqual(await sending, reply);
  assert.deepEqual(calls, [
    ["/v1/gateway/parking/park", { ...park, ...expected }],
    ["/v1/gateway/parking/status", { ...expected, workspaceId: id, operationId: "63000000-0000-4000-8000-000000000001" }],
  ]);
  await assert.rejects(requeue({ ...back, operationId: park.operationId }), /fresh/);
  assert.throws(() => guard.beginStop(id));
  reply = parked();
  assert.equal((await status({ workspaceId: id })).canRequeue, true);
  reply = { workspaceId: id, state: "restoring", operationId: "63000000-0000-4000-8000-000000000002", revision: "c".repeat(64), canPark: false, canRequeue: false };
  const beforeRequeue = guard.observationVersion(id);
  assert.ok(beforeRequeue !== undefined);
  assert.equal((await requeue(back)).state, "restoring");
  assert.equal(guard.observationVersion(id), undefined);
  // A lost leader can leave the original restore unresolved. Neither an
  // unknown receipt nor a later workspace observation authorizes a replay.
  const restoring = reply;
  reply = { ...restoring, state: "unknown", revision: "unavailable", holdReason: "operation_unknown" };
  assert.deepEqual(await status({ workspaceId: id, operationId: back.operationId }), reply);
  assert.equal(guard.recovery(id)?.pending?.operationId, back.operationId);
  assert.throws(() => guard.beginStop(id));
  await assert.rejects(status({ workspaceId: id }), /original/);
  await assert.rejects(requeue(back), /original/);
  reply = restoring;
  assert.deepEqual(await status({ workspaceId: id, operationId: back.operationId }), restoring);
  assert.equal(guard.recovery(id)?.pending?.operationId, back.operationId);
  reply = { ...reply, state: "running" };
  assert.deepEqual(await status({ workspaceId: id, operationId: "63000000-0000-4000-8000-000000000002" }), reply);
  assert.notEqual(guard.observationVersion(id), beforeRequeue);
  const lookup = ["/v1/gateway/parking/status", { ...expected, workspaceId: id, operationId: back.operationId }];
  assert.deepEqual(calls.slice(-4), [
    ["/v1/gateway/parking/requeue", { ...back, ...expected }], lookup, lookup, lookup,
  ]);
  assert.equal(locked, 0);

  guard.beginStop(id)();
  // Lost acknowledgment followed by the wrong action or stale revision.
  const next = { ...park, operationId: "63000000-0000-4000-8000-000000000003" };
  const query = { workspaceId: id, operationId: next.operationId };
  calls.length = 0;
  lose = true;
  reply = { ...reply, ...query };
  await assert.rejects(submit(next), /transition/);
  const original = guard.recovery(id);
  assert.equal(guard.observationVersion(id), undefined);
  await assert.rejects(submit(next), /original/);
  assert.equal((await submit(competitor)).state, "held");
  assert.deepEqual(guard.recovery(id), original);
  assert.deepEqual(original?.pending, { ...next, action: "park", route: JSON.stringify(["r2", "remote", "compute", true]) });
  failDiscovery = true;
  await assert.rejects(status(query), /verify/);
  assert.deepEqual(guard.recovery(id), original);
  failDiscovery = false;
  assert.throws(() => guard.beginStop(id));
  await assert.rejects(status({ workspaceId: id }), /original/);
  await assert.rejects(requeue(back), /original/);
  revision = "r3";
  await assert.rejects(status(query), /original/);
  revision = "r2";
  reply = { ...parked(), ...query, canRequeue: false, revision: next.expectedRevision };
  await assert.rejects(status(query), /transition/);
  reply = { ...reply, revision: "d".repeat(64) };
  assert.deepEqual(await status(query), reply);
  assert.deepEqual(calls, [
    ["/v1/gateway/parking/park", { ...next, ...expected }],
    ...Array(3).fill(["/v1/gateway/parking/status", { ...query, ...expected }]),
  ]);

  function parked(): ParkingStatus {
    return { workspaceId: id, state: "parked", revision: back.expectedRevision, operationId: "63000000-0000-4000-8000-000000000001", canPark: false, canRequeue: true };
  }
});

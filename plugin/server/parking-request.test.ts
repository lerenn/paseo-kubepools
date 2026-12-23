import assert from "node:assert/strict";
import { EventEmitter } from "node:events";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";

test("manual parking sends one validated request after the final local check", async (t) => {
  const temp = mkdtempSync(join(tmpdir(), "parking-"));
  t.after(() => rmSync(temp, { recursive: true, force: true }));
  const c = { controllerUrl: "https://gateway.example.test", tokenFile: join(temp, "identity"), caFile: join(temp, "trust") };
  const query = { workspaceId: "sample", operationId: "first" };
  const change = { ...query, expectedRevision: "a".repeat(64) };
  const parked = { ...query, state: "parked", revision: "b".repeat(64), canPark: false, canRequeue: false };
  const sent: string[] = [];
  let availability: string | undefined;
  let statusCode = 200;
  let headers: Record<string, string> = { "x-paseo-sandbox-api": "2", "content-type": "application/json" };
  let body = JSON.stringify(parked);
  let wire: unknown;
  let trust = "";
  let loseReply = false;
  t.mock.module("node:https", { namedExports: {
    request(url: URL, options: { method: string; ca: Buffer; headers: Record<string, string> }, receive: (r: EventEmitter) => void) {
      availability = options.headers["x-paseo-parking-availability"];
      sent.push(options.method + " " + url.pathname);
      trust = options.ca.toString();
      const request = new EventEmitter();
      return Object.assign(request, {
        end(payload: string) {
          wire = JSON.parse(payload);
          if (loseReply) return request.emit("error", new Error("unavailable"));
          const response = Object.assign(new EventEmitter(), { headers, statusCode });
          receive(response);
          response.emit("data", Buffer.from(body));
          response.emit("end");
        },
        destroy(error: Error) { request.emit("error", error); },
      });
    },
  } });
  const { parkingRequest } = await import("./controller.js");
  let checks = 0;
  const veto = () => { checks++; throw new Error("approval expired"); };
  await assert.rejects(parkingRequest(c, "park", change, veto), /Could not read/);
  assert.equal(checks, 0);
  writeFileSync(c.tokenFile, "synthetic");
  writeFileSync(c.caFile, "first");
  await assert.rejects(parkingRequest(c, "park", change, veto), /approval expired/);
  await assert.rejects(parkingRequest(c, "park", change, async () => {}), /synchronous/);
  await assert.rejects(parkingRequest(c, "park", { ...change, ...{ principal: "other" } }));
  assert.equal(checks, 1);
  assert.equal(sent.length, 0);
  const result = await parkingRequest(c, "park", change, () => {
    checks++;
    writeFileSync(c.caFile, "rotated");
  });
  assert.equal(checks, 2);
  assert.deepEqual(result, parked);
  assert.deepEqual(wire, change);
  assert.equal(trust, "first");
  assert.deepEqual(sent, ["POST /v1/gateway/parking/park"]);
  assert.deepEqual(await parkingRequest(c, "status", query), parked);
  assert.equal(trust, "rotated");
  assert.deepEqual(wire, query);
  assert.equal(sent[1], "POST /v1/gateway/parking/status");

  const back = { ...change, operationId: "second", expectedRevision: parked.revision };
  const queued = { ...parked, state: "queued", operationId: "second", revision: "c".repeat(64) };
  body = JSON.stringify(queued);
  assert.deepEqual(await parkingRequest(c, "requeue", back), queued);
  assert.equal(sent[2], "POST /v1/gateway/parking/requeue");
  for (const invalid of [
    { ...parked, workspaceId: "different" }, { ...parked, state: "running" }, { ...parked, operationId: "new" },
    { ...parked, canRequeue: true }, { ...parked, revision: change.expectedRevision }, { ...parked, extra: true },
  ]) {
    body = JSON.stringify(invalid);
    await assert.rejects(parkingRequest(c, "park", change));
  }
  body = '{"state":"running",' + JSON.stringify(parked).slice(1);
  await assert.rejects(parkingRequest(c, "park", change));
  body = JSON.stringify({ ...parked, canRequeue: true });
  await assert.rejects(parkingRequest(c, "status", query));
  assert.equal((await parkingRequest(c, "status", { workspaceId: "sample" })).canRequeue, true);
  const held = { ...parked, state: "held", revision: "unavailable", holdReason: "authority_unavailable" };
  const assigned = { ...c, expected: { pool: "tools", privileged: false } };
  const opted = { ...assigned, availability: true };
  const current = { workspaceId: query.workspaceId };
  for (const holdReason of ["not_enrolled", "no_route", "no_active_instance", "gateway_unavailable", "authority_unavailable"]) {
    body = JSON.stringify({ ...held, operationId: undefined, holdReason });
    assert.equal((await parkingRequest(opted, "status", current)).holdReason, holdReason);
    assert.equal(availability, "1");
    assert.deepEqual(wire, { ...current, expectedProfile: "tools", expectedPrivileged: false });
  }
  for (const holdReason of ["not_enrolled", "no_route", "no_active_instance"]) {
    body = JSON.stringify({ ...held, operationId: undefined, holdReason });
    await assert.rejects(parkingRequest(assigned, "status", current));
    assert.equal(availability, undefined);
    await assert.rejects(parkingRequest({ ...c, availability: true }, "status", current));
    assert.equal(availability, undefined);
    body = JSON.stringify({ ...held, holdReason });
    await assert.rejects(parkingRequest(opted, "status", query));
    assert.equal(availability, undefined);
    for (const action of ["park", "requeue"] as const) {
      await assert.rejects(parkingRequest(opted, action, change));
      assert.equal(availability, undefined);
    }
  }
  body = JSON.stringify(held);
  await assert.rejects(parkingRequest(c, "status", query), /Unconfirmed/);
  assert.deepEqual(await parkingRequest(c, "park", change), held);
  const unknown = { ...held, state: "unknown", holdReason: "operation_unknown" };
  body = JSON.stringify(unknown);
  assert.deepEqual(await parkingRequest(c, "status", query), unknown);
  for (const workspaceId of ["repo/feature", "repo%2Ffeature", "café/🌱", "🌱".repeat(100)]) {
    body = JSON.stringify({ ...parked, workspaceId });
    assert.equal((await parkingRequest(c, "park", { ...change, workspaceId })).workspaceId, workspaceId);
    assert.deepEqual(wire, { ...change, workspaceId });
    assert.equal((await parkingRequest(c, "status", { ...query, workspaceId })).workspaceId, workspaceId);
    assert.deepEqual(wire, { ...query, workspaceId });
    body = JSON.stringify({ ...queued, workspaceId });
    assert.equal((await parkingRequest(c, "requeue", { ...back, workspaceId })).workspaceId, workspaceId);
    assert.deepEqual(wire, { ...back, workspaceId });
    assert.deepEqual(sent.slice(-3), ["park", "status", "requeue"].map(action => "POST /v1/gateway/parking/" + action));
  }
  body = JSON.stringify({ ...parked, workspaceId: "repo/feature" });
  await assert.rejects(parkingRequest(c, "status", { ...query, workspaceId: "repo%2Ffeature" }));
  const attempts = sent.length;
  for (const workspaceId of ["", "\0", "\udc00", "x\ud800", "🌱".repeat(101)]) {
    await assert.rejects(parkingRequest(c, "status", { workspaceId }));
  }
  await assert.rejects(parkingRequest(c, "status", { ...query, operationId: "repo/feature" }));
  assert.equal(sent.length, attempts);
  statusCode = 503;
  headers["x-paseo-rollout-retry"] = "1";
  await assert.rejects(parkingRequest(c, "park", change));
  statusCode = 409;
  headers = { "x-paseo-sandbox-api-supported": "2" };
  body = JSON.stringify({ workspaceApi: { supported: [2] } });
  await assert.rejects(parkingRequest(c, "park", change));
  statusCode = 200;
  body = JSON.stringify(parked);
  await assert.rejects(parkingRequest(c, "park", change));
  loseReply = true;
  await assert.rejects(parkingRequest(c, "park", change));
  assert.equal(sent.length, attempts + 4);
});

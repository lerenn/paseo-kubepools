// Run with node --test .github/scripts/e2e-guards.test.mjs
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { EventEmitter, once } from "node:events";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { createServer } from "node:https";
import { createServer as tcpServer } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { PassThrough } from "node:stream";
import test from "node:test";
import { acknowledgedWriter, assertOwner, bounded, checkPut, commandOptions, verifiedWrite,
  api2, checkParking, jsonCall, listen, parseReply, parkHistory, parkSettled, stopOnce } from "./e2e-guards.mjs";

const unknown = {
  workspaceId: "new", operationId: "original", revision: "unavailable", state: "unknown",
  canPark: false, canRequeue: false, holdReason: "operation_unknown",
};

test("only exact unknown Park receipts permit a bounded read with fresh guards", async () => {
  for (const failures of [0, 2, 4]) {
    let guards = 0, reads = 0;
    const receipt = { ...unknown, state: "parked", revision: "a".repeat(64), holdReason: undefined };
    const result = parkHistory("original", () => guards++, async (id, signal) => {
      assert.equal(id, "original");
      assert.equal(guards, ++reads);
      assert.equal(signal.aborted, false);
      return reads <= failures ? unknown : receipt;
    });
    if (failures === 4) await assert.rejects(result, /unresolved/);
    else assert.deepEqual(await result, receipt);
    assert.equal(reads, Math.min(4, failures + 1));
  }
});

test("contradictions, read errors and guard failures stop immediately", async () => {
  for (const delta of [{ workspaceId: "other" }, { operationId: "other" }, { revision: "a".repeat(64) },
    { holdReason: "other" }, { canPark: true }, { canRequeue: true }, { extra: true }]) {
    let reads = 0;
    await assert.rejects(parkHistory("original", () => {}, () => {
      reads++;
      return { ...unknown, ...delta };
    }), assert.AssertionError);
    assert.equal(reads, 1);
  }
  await assert.rejects(parkHistory("original", () => {}, () => { throw new Error("refused"); }), /refused/);
  let guards = 0, reads = 0;
  await assert.rejects(parkHistory("original", () => {
    if (++guards === 2) throw new Error("leader changed");
  }, () => { reads++; return unknown; }), /leader changed/);
  assert.equal(reads, 1);
});

test("terminal Park observations agree on state, identity and revision", () => {
  const receipt = { workspaceId: "new", operationId: "original", revision: "a".repeat(64),
    canPark: false, canRequeue: false, state: "parked" };
  const pending = { ...receipt, state: "parking", holdReason: "retirement_unconfirmed" };
  assert.equal(parkSettled(pending, pending), false);
  assert.equal(parkSettled(pending, receipt), true);
  assert.equal(parkSettled(receipt, { ...receipt }), true);
  for (const change of [{ revision: "b".repeat(64) }, { operationId: "other" },
    { workspaceId: "other" }, { state: "parking" }, { canRequeue: true }]) {
    assert.throws(() => parkSettled(receipt, { ...receipt, ...change }));
  }
});

test("synchronous probes share the remaining deadline and restore ordinary timeouts", () => {
  const deadline = Date.now() + 1_000;
  bounded(deadline, () => {
    const first = commandOptions(90_000);
    assert.ok(first.timeout > 0 && first.timeout <= 1_000);
    assert.equal(first.killSignal, "SIGKILL");
    bounded(deadline + 5_000, () => assert.ok(commandOptions(600_000).timeout <= first.timeout));
    assert.throws(() => bounded(Date.now() - 1, () => commandOptions(90_000)), /timed out/);
  });
  assert.deepEqual(commandOptions(600_000), { timeout: 600_000 });
});

const sandbox = { profile: "docker", podUid: "f6ab4579-b3f1-4151-bae0-23c302314c22",
  ready: true, deleting: false, phase: "Running" };

test("only explicit pending and ready Docker replies can acknowledge a launch", () => {
  const check = body => checkPut("/v1/sandboxes/ws", { profile: "docker" }, body);
  check({ sandbox: { ...sandbox, gitLayout: "linked", gitSubmodules: [] }, start: { warm: true } });
  check({ sandbox: { ...sandbox, phase: "Pending", ready: false } });
  check({ sandbox: { ...sandbox, ready: false } });
  for (const body of [null, {}, { sandbox: null }, { sandbox, error: "failed" }, { sandbox, start: {} }]) assert.throws(() => check(body));
  for (const change of [{ podUid: "" }, { profile: "standard" }, { ready: undefined }, { ready: "false" },
    { gitLayout: "none" }, { gitSubmodules: "invalid" }, { deleting: true }, { phase: "Pending" }, { phase: "Failed", ready: false }]) {
    assert.throws(() => check({ sandbox: { ...sandbox, ...change } }));
  }
});

test("a replacement before the first pod read cannot become the Stop target", () => {
  const peer = { id: "docker", writers: new Map([["/v1/sandboxes/plain", sandbox.podUid]]) };
  const original = { metadata: { uid: sandbox.podUid } };
  assert.equal(acknowledgedWriter(peer, "plain", original), original);
  assert.throws(() => acknowledgedWriter(peer, "plain", { metadata: { uid: "other" } }), /changed writer/);
  assert.throws(() => acknowledgedWriter(peer, "sub", original), /missing launch/);
});

test("inventory results must account for each submitted reservation exactly once", () => {
  const first = { id: "a".repeat(32), state: "ready" };
  const second = { id: "b".repeat(32), state: "starting", preparing: { reason: "pod-starting" } };
  const check = reservations => checkPut("/v1/warm-pool", {
    reservations: [{ id: first.id }, { id: second.id }],
  }, { reservations });
  check([second, first]);
  for (const rows of [[], [first], [first, first], [first, { ...second, id: "other" }],
    [first, { id: second.id }], [first, { ...second, state: "maybe" }], [first, { ...second, error: "failed" }]]) {
    assert.throws(() => check(rows));
  }
});


test("only a live child and its own announced loopback port qualify", async () => {
  const child = Object.assign(new EventEmitter(), { stdout: new PassThrough(), exitCode: null, signalCode: null });
  const result = listen(child, "pod/leader");
  child.stdout.write("Forwarding from 127.0.0.1:32100 -> 8443\n");
  const owner = await result;
  assert.equal(owner.port, 32100);
  const forwards = new Map([[18444, owner]]);
  assertOwner(forwards, 18444, owner);
  assert.throws(() => assertOwner(forwards, 18444, { ...owner }), /Lost forward/);
  child.emit("close");
  assert.throws(() => assertOwner(forwards, 18444, owner), /Lost forward/);
  const failed = Object.assign(new EventEmitter(), { stdout: new PassThrough() });
  const missing = listen(failed, "pod/failed");
  failed.stdout.end("Forwarding from 0.0.0.0:18444 -> 8443\n");
  await assert.rejects(missing, /No listener/);
});

const writer = {
  metadata: { name: "warm", uid: "first", labels: { "paseo.dev/assignment": "ws" },
    annotations: { "paseo.dev/sandbox-pod-revision": "a".repeat(64), "paseo.dev/parking-launch": "b".repeat(64) } },
  status: { conditions: [{ type: "Ready", status: "True" }] },
};

test("identity, readiness or session drift blocks Stop before dispatch", async () => {
  for (const edit of [
    p => p.metadata.uid = "replacement", p => p.metadata.labels = {},
    p => p.metadata.annotations["paseo.dev/parking-launch"] = "changed",
    p => p.metadata.annotations["paseo.dev/sandbox-pod-revision"] = "changed",
    p => p.metadata.deletionTimestamp = "now", p => p.status.conditions = [], null,
  ]) {
    const current = structuredClone(writer);
    edit?.(current);
    let writes = 0, slots = 0;
    await assert.rejects(stopOnce(writer, "ws", () => current, () => !edit && slots++ ? "1:3" : "1:2",
      check => { check(); writes++; }), assert.AssertionError);
    assert.equal(writes, 0);
  }
});

test("observations after a lost response never justify success or a second Stop", async () => {
  for (const state of ["ready", "terminating", "absent", "different writer", "unavailable"]) {
    let writes = 0;
    const inspect = () => {
      if (!writes) return writer;
      if (state === "unavailable") throw new Error("offline");
      if (state === "absent") return null;
      const pod = structuredClone(writer);
      if (state === "terminating") pod.metadata.deletionTimestamp = "now";
      if (state === "different writer") pod.metadata.uid = "second";
      return pod;
    };
    const lost = new Error("response lost");
    await assert.rejects(stopOnce(writer, "ws", inspect, () => "1:2", check => {
      check();
      writes++;
      throw lost;
    }), error => error === lost && error.message.includes("original UID first, observed " + state));
    assert.equal(writes, 1);
  }
});

async function local(t, server) {
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => server.close());
  return { host: "127.0.0.1", port: server.address().port, servername: "localhost",
    method: "DELETE", path: "/v1/sandboxes/ws" };
}

test("pre-TLS loss cannot reach dispatch", async t => {
  const options = await local(t, tcpServer(socket => socket.once("data", () => socket.end())));
  let dispatched = false;
  await assert.rejects(verifiedWrite("docker", options, undefined, () => dispatched = true), { code: "ECONNRESET" });
  assert.equal(dispatched, false);
});

async function controller(t, handler, onConnection = () => {}) {
  const dir = mkdtempSync(join(tmpdir(), "forward-test-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const key = join(dir, "key"), cert = join(dir, "cert");
  execFileSync("openssl", ["req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256",
    "-nodes", "-days", "1", "-subj", "/CN=localhost", "-addext", "subjectAltName=DNS:localhost",
    "-keyout", key, "-out", cert], { stdio: "ignore" });
  const tls = { key: readFileSync(key), cert: readFileSync(cert), ca: readFileSync(cert) };
  const server = createServer({ ...tls, requestCert: true, rejectUnauthorized: true }, handler);
  server.on("secureConnection", onConnection);
  return { ...await local(t, server), ...tls };
}

test("JSON members are unique after decoding, even inside arrays", () => {
  const parse = text => parseReply(Buffer.from(text));
  for (const text of [
    '{"ready":true,"ready":false}', '{"podUid":"old","pod\\u0055id":"new"}',
    '{"reservations":[{"state":"ready","state":"starting"}]}', '{"sandbox":{},"sandbox":null}',
    '{"error":"failed","error":"failed"}',
  ]) assert.throws(() => parse(text), /duplicate JSON member/);
  const rows = [{ state: 'a"} {"state":true' }, { state: "starting" }];
  assert.deepEqual(parse(JSON.stringify(rows)), rows);
  assert.throws(() => parseReply(Buffer.from([34, 255, 34])));
});

test("marked success, mixed Park grants and conflicting receipts fail before action", () => {
  const headers = { "x-paseo-sandbox-api": "2" };
  api2(headers);
  for (const extra of [{ "x-paseo-rollout-retry": "1" }, { "retry-after": "5" }, { "x-paseo-sandbox-api": "1" }]) {
    assert.throws(() => api2({ ...headers, ...extra }));
  }
  const current = { workspaceId: "new", operationId: "original", revision: "a".repeat(64),
    canPark: false, canRequeue: true, state: "parked" };
  checkParking(current);
  for (const change of [{ error: "held" }, { canPark: true }, { canRequeue: "false" },
    { holdReason: "queue_unavailable" }, { revision: "unavailable" }]) {
    assert.throws(() => checkParking({ ...current, ...change }));
  }
  checkParking(unknown, "original");
  assert.throws(() => checkParking({ ...unknown, error: "held" }, "original"));
  assert.throws(() => checkParking({ ...current, canRequeue: false }, "another"));
});

test("Standard may retire an evicted writer and report its replacement", () => {
  const profile = "standard";
  const check = body => checkPut("/v1/sandboxes/ws", { profile }, body);
  const old = { ...sandbox, profile, phase: "Failed", deleting: true };
  const replaced = { reason: "Evicted", message: "node low on memory" };
  check({ sandbox: old, start: { replaced } });
  check({ sandbox: { ...old, ready: false, stuckTerminatingSeconds: 610 } });
  check({ sandbox: { ...sandbox, profile }, start: { replaced, cold: "no standby" } });
  assert.throws(() => check({ sandbox: old, start: { replaced: { error: "failed" } } }));
  assert.throws(() => check({ sandbox: { ...sandbox, profile, ready: "false" } }));
});

test("a retiring Standard writer cannot satisfy launch readiness", () => {
  const profile = "standard";
  const check = reply => checkPut("/v1/sandboxes/ws", { profile }, reply);
  const replacement = { ...sandbox, profile, podUid: "f723d273-e592-4e31-bd68-fd29783e4c18" };
  for (const phase of ["Failed", "Running"]) {
    const retiring = { sandbox: { ...sandbox, profile, phase, deleting: true } };
    if (phase === "Failed") retiring.start = { replaced: { reason: "Evicted" } };
    const observed = check(retiring);
    assert.deepEqual(observed, { ...retiring, sandbox: { ...retiring.sandbox, ready: false } });
    assert.equal(retiring.sandbox.ready, true);
    assert.equal(check({ sandbox: replacement }).sandbox.ready, true);
  }
});

test("inventory checks the profile on the write connection and never redials", async t => {
  let profile, mode, probed;
  const requests = [];
  const options = await controller(t, (req, res) => {
    requests.push(req.method);
    res.setHeader("x-paseo-sandbox-api", "2");
    if (req.method === "GET") {
      assert.equal(req.url, "/v1/profiles");
      probed = req.socket;
      if (mode === "closed") res.setHeader("connection", "close");
      if (mode === "offline") return req.socket.destroy();
      const privileged = mode === "mismatch" ? profile !== "docker" : profile === "docker";
      return res.end(JSON.stringify({ profiles: [{ id: profile, privileged }] }));
    }
    assert.equal(req.socket, probed);
    assert.equal(req.url, "/v1/warm-pool");
    if (mode === "lost") return req.socket.destroy();
    res.end(JSON.stringify({ reservations: [] }));
  });
  for (profile of ["standard", "docker"]) {
    for (mode of ["offline", "closed", "mismatch", "lost", "healthy"]) {
      requests.length = 0;
      const result = verifiedWrite(profile, { ...options, method: "PUT", path: "/v1/warm-pool" },
        { profile, reservations: [] }, () => {});
      if (mode === "healthy") assert.deepEqual(await result, { reservations: [] });
      else if (mode === "closed") await assert.rejects(result, { beforeWrite: true });
      else await assert.rejects(result, error => !error.beforeWrite);
      assert.deepEqual(requests, ["healthy", "lost"].includes(mode) ? ["GET", "PUT"] : ["GET"]);
    }
  }
});

test("only a clean API 2 previous-controller refusal can permit another launch", async t => {
  const refusal = { error: "This workspace is still running a command on the previous controller. Retry shortly." };
  let reply, count = 0;
  const options = await controller(t, (req, res) => {
    count++;
    res.statusCode = reply.status ?? 503;
    res.setHeader("x-paseo-sandbox-api", reply.version ?? "2");
    if (reply.marked !== false) res.setHeader("x-paseo-rollout-retry", "1");
    res.end(reply.raw ?? JSON.stringify(reply.body ?? refusal));
  });
  const put = { ...options, method: "PUT", agent: false };
  for (reply of [{ version: "1" }, { body: { ...refusal, sandbox } }, { body: { error: "busy" } },
    { status: 409, marked: false, body: { error: "Restore the matching configuration.", sandbox } },
    { status: 200, marked: false, raw: "{" }, { status: 200, marked: false, raw: "{}" }]) {
    count = 0;
    for (const profile of ["standard", "docker"]) {
      await assert.rejects(jsonCall(put, { profile }), error => !error.previousController && !error.status);
    }
    assert.equal(count, 2);
  }
  reply = {};
  await assert.rejects(jsonCall(put, { profile: "docker" }), { status: 503, previousController: true });
  await assert.rejects(jsonCall({ ...put, path: "/v1/warm-pool" }, { profile: "standard", reservations: [] }),
    error => !error.previousController && !error.status);
});

test("each Docker write uses its verified connection once, including refusals and response loss", async t => {
  let mode, calls, connections;
  const options = await controller(t, (req, res) => {
    calls.push(req.method);
    res.setHeader("x-paseo-sandbox-api", "2");
    if (req.method === "GET") {
      assert.equal(req.url, "/v1/profiles");
      if (mode === "closed") res.setHeader("connection", "close");
      if (mode === "unready") res.statusCode = 503;
      return res.end(JSON.stringify({ profiles: [{ id: "docker", privileged: mode !== "wrong" }] }));
    }
    if (mode === "lost") return req.socket.destroy();
    res.statusCode = typeof mode === "number" ? mode : req.method === "DELETE" ? 202 : 200;
    if (typeof mode === "number") return res.end(JSON.stringify({ error: "held" }));
    if (mode === "contradiction") return res.end(JSON.stringify({ sandbox: null, error: "failed" }));
    if (mode === "empty") return res.end();
    if (mode === "missing") return res.end("{}");
    res.end(JSON.stringify({ sandbox: mode === "PUT" ? sandbox : null }));
  }, () => connections++);
  for (mode of ["closed", "wrong", "unready", 409, 503, "lost", "empty", "missing", "null", "contradiction", "PUT", "DELETE"]) {
    calls = [];
    connections = 0;
    const method = ["empty", "missing", "null", "PUT"].includes(mode) ? "PUT" : "DELETE";
    const result = verifiedWrite("docker", { ...options, method }, method === "PUT" ? { profile: "docker" } : undefined, () => {});
    if (mode === method) await result;
    else if (typeof mode === "number") await assert.rejects(result, { status: mode });
    else await assert.rejects(result);
    assert.deepEqual(calls, ["wrong", "closed", "unready"].includes(mode) ? ["GET"] : ["GET", method]);
    assert.equal(connections, 1);
  }
});

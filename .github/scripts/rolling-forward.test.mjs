import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { get } from "node:http";
import test from "node:test";
import { ForwardLost, WriteFailed, poll, sandboxReady, stopForRollback, watchForward, writeOnce, writerProtected } from "./rolling-forward.mjs";

const pod = { metadata: { name: "edge-1", uid: "expected" } };
const profiles = { status: 200, body: { profiles: [{ id: "standard", controller: "standard" }] } };
const listener = `
  const server = require("node:http").createServer((req, res) => res.end("ok"));
  server.listen(0, "127.0.0.1", () => console.log("Forwarding from 127.0.0.1:" + server.address().port + " -> 8443"));
`;

function fixture() {
  const writes = [], closed = [];
  let opens = 0;
  return {
    writes, closed, active: () => pod, endpoint: (uid) => uid === pod.metadata.uid,
    open: async (target) => {
      assert.equal(target, pod);
      const port = ++opens;
      return { port, close: async () => closed.push(port) };
    },
    call: async (server, method, path) => {
      assert.equal(method, "GET");
      assert.equal(path, "/v1/gateway/profiles");
      return profiles;
    },
    stop: async (server, name) => writes.push(name),
  };
}

test("fresh verified forward per stop, no overlapping children", async () => {
  const f = fixture();
  const open = f.open;
  f.open = async (target) => {
    assert.equal(f.writes.length, f.closed.length);
    return open(target);
  };
  await stopForRollback(pod, f);
  assert.deepEqual(f.writes, ["long", "new", "contended"]);
  assert.deepEqual(f.closed, [1, 2, 3]);
});

test("post-banner child loss invalidates the port and recovers before the first write", async (t) => {
  const f = fixture(), children = [];
  t.after(() => children.forEach((child) => child.kill()));
  f.open = async (target) => {
    const child = spawn(process.execPath, ["-e", listener]);
    children.push(child);
    const server = await watchForward(child, target, {});
    if (children.length === 1) {
      const closed = once(child, "close");
      child.kill();
      await closed;
      assert.throws(() => server.port, ForwardLost);
    }
    return server;
  };
  f.call = async (server) => {
    const response = await new Promise((resolve, reject) =>
      get({ host: "127.0.0.1", port: server.port, agent: false }, resolve).on("error", reject));
    response.resume();
    assert.equal(response.statusCode, 200);
    return profiles;
  };
  await stopForRollback(pod, f);
  assert.equal(children.length, 4);
  assert.ok(children.every((child) => child.signalCode !== null));
  assert.deepEqual(f.writes, ["long", "new", "contended"]);
});

test("repeated listener refusal is bounded and fails before DELETE", async () => {
  const f = fixture();
  f.call = async () => { throw Object.assign(new Error("refused"), { code: "ECONNREFUSED" }); };
  await assert.rejects(stopForRollback(pod, f), /refused/);
  assert.deepEqual(f.writes, []);
  assert.deepEqual(f.closed, [1, 2]);
});

test("wrong holder, missing endpoint, or same name with new UID after probing stop rollback", async () => {
  for (const change of [
    { active: () => undefined },
    { endpoint: () => false },
    { active: () => ({ metadata: { name: "edge-1", uid: "replaced" } }) },
  ]) {
    const f = fixture();
    let probed = false;
    f.active = () => probed && change.active ? change.active() : pod;
    f.endpoint = () => !probed || !change.endpoint;
    f.call = async () => { probed = true; return profiles; };
    await assert.rejects(stopForRollback(pod, f), /Expected Ready Gateway/);
    assert.deepEqual(f.closed, [1]);
    assert.deepEqual(f.writes, []);
  }
});

test("a successful TCP connection with the wrong profile cannot authorize a stop", async () => {
  const f = fixture();
  f.call = async () => ({ status: 200, body: { profiles: [] } });
  await assert.rejects(stopForRollback(pod, f), assert.AssertionError);
  assert.deepEqual(f.closed, [1]);
  assert.deepEqual(f.writes, []);
});

test("a lost DELETE reply cannot trigger a reconnect or a second write", async () => {
  const f = fixture();
  f.stop = async (server, name) => writeOnce("DELETE", name, async () => {
    f.writes.push(name);
    if (name === "new") throw Object.assign(new Error("reply lost"), { code: "ECONNRESET" });
    return { status: 202, body: { sandbox: null } };
  });
  await assert.rejects(stopForRollback(pod, f), WriteFailed);
  assert.deepEqual(f.writes, ["long", "new"]);
  assert.deepEqual(f.closed, [1, 2]);
});

test("ambiguous PUT responses fail closed and explicit rollout refusals remain visible", async () => {
  for (const status of [408, 502, 503]) {
    await assert.rejects(writeOnce("PUT", "long", async () => ({ status, headers: {} })), WriteFailed);
  }
  const retry = { status: 503, body: {}, headers: { "x-paseo-rollout-retry": "1" } };
  assert.equal(await writeOnce("PUT", "long", async () => retry), retry);
});

test("startup timeout reaps the child and shutdown is idempotent", async (t) => {
  const stalled = spawn(process.execPath, ["-e", "setInterval(() => {}, 1000)"]);
  t.after(() => stalled.kill());
  await assert.rejects(watchForward(stalled, pod, {}, 30), /startup timeout/);
  assert.ok(stalled.signalCode);
  const child = spawn(process.execPath, ["-e", listener]);
  t.after(() => child.kill());
  const server = await watchForward(child, pod, {});
  await Promise.all([server.close(), server.close()]);
  assert.ok(child.signalCode);
  assert.throws(() => server.port, ForwardLost);
});

test("a leader change before rollback cannot open any tunnel", async () => {
  const f = fixture();
  f.active = () => ({ metadata: { name: "edge-2", uid: "other" } });
  f.open = async () => assert.fail("opened a tunnel after leadership changed");
  await assert.rejects(stopForRollback(pod, f), /Expected Ready Gateway/);
  assert.deepEqual(f.writes, []);
});

test("exit before banner and forced shutdown both settle after child close", async (t) => {
  const early = spawn(process.execPath, ["-e", "process.exit(7)"]);
  await assert.rejects(watchForward(early, pod, {}), /exit 7/);
  const stubborn = spawn(process.execPath, ["-e", 'process.on("SIGTERM", () => {});' + listener]);
  t.after(() => stubborn.kill("SIGKILL"));
  const server = await watchForward(stubborn, pod, {});
  await server.close();
  assert.equal(stubborn.signalCode, "SIGKILL");
});

const ready = { status: 200, body: { sandbox: { ready: true } } };
const marked = { status: 503, headers: { "x-paseo-rollout-retry": "1" }, body: {} };
const protectedReply = { ...marked, body: { error: "Still running on the previous controller." } };

// Always offer a passing second response. An accidental retry would mask the first failure.
function scriptedPuts(first, second, check) {
  let count = 0;
  const send = async () => ++count === 1 ? first : second;
  const run = () => poll("sandbox state", async () =>
    check(await writeOnce("PUT", "/sandbox", send)), 1_000, 1);
  return { run, count: () => count };
}

test("a successful PUT while fenced fails even if the next reply would prove protection", async () => {
  const calls = scriptedPuts(ready, protectedReply, writerProtected);
  await assert.rejects(calls.run(), /successor accepted work/);
  assert.equal(calls.count(), 1);
});

for (const [label, first] of [
  ["missing sandbox", { status: 200, body: {} }],
  ["null body", { status: 200, body: null }],
  ["unexpected conflict", { status: 409, body: { error: "conflict" } }],
  ["wrong success status", { ...ready, status: 202 }],
  ["missing readiness", { status: 200, body: { sandbox: {} } }],
  ["null without pending replacement", { status: 200, body: { sandbox: null } }],
  ["non-boolean readiness", { status: 200, body: { sandbox: { ready: "false" } } }],
  ["unexpected pending reason", { status: 200, body: { sandbox: null, pending: "unknown" } }],
  ["terminal pod", { status: 200, body: { sandbox: { ready: false, phase: "Failed" } } }],
  ["ambiguous marked reply", { ...marked, body: ready.body }],
  ["success with refusal marker", { ...ready, headers: marked.headers }],
  ["contradictory readiness", { status: 200, body: { sandbox: { ready: true, phase: "Pending" } } }],
  ["unmarked refusal", { ...marked, headers: {} }],
]) {
  test(`one PUT only on ${label} even with a ready reply queued`, async () => {
    const calls = scriptedPuts(first, ready, sandboxReady);
    await assert.rejects(calls.run(), WriteFailed);
    assert.equal(calls.count(), 1);
  });
}

test("only explicit progress or marked handoff refusals permit another PUT", async () => {
  for (const first of [
    { status: 200, body: { sandbox: { ready: false } } },
    { status: 200, body: { sandbox: { ready: true, deleting: true } } },
    { status: 200, body: { sandbox: null, pending: "replacement" } },
    { status: 200, body: { sandbox: { ready: false }, pending: "replacement" } },
    marked,
  ]) {
    const calls = scriptedPuts(first, ready, sandboxReady);
    assert.equal(await calls.run(), true);
    assert.equal(calls.count(), 2);
  }
  const protection = scriptedPuts({ ...marked, body: { error: "Gateway is draining." } }, protectedReply, writerProtected);
  assert.equal(await protection.run(), true);
  assert.equal(protection.count(), 2);
});

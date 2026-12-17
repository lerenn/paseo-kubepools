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
  assert.equal((await writeOnce("PUT", "long", async () => marked)).ready, false);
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

const uid = "2dbffe0e-2d99-46bc-91c3-06c122a51208";
const old = "83c5504f-e7cd-46fb-a2a8-b01753a7fec3";
const current = { currentUid: () => uid };
const replacement = { ...current, replacing: old };
const legacy = { legacy: true };
const running = { profile: "standard", phase: "Running", ready: true, deleting: false, gitLayout: "none" };
const waiting = { ...running, phase: "Pending", ready: false };
const reply = (sandbox, extra) => ({ status: 200, body: { sandbox, ...extra } });
const ready = reply({ ...running, podUid: uid });
const marked = { status: 503, headers: { "x-paseo-rollout-retry": "1" }, body: { error: "Gateway is draining." } };
const protectedReply = { ...marked, body: { error: "This workspace is still running a command on the previous controller. Retry shortly." } };

// Always offer a valid second response. An accidental retry would mask the first failure.
function scriptedPuts(first, identity = current, protect = false) {
  let count = 0;
  const second = protect ? protectedReply : identity.legacy ? reply(running) : ready;
  const send = async () => ++count === 1 ? first : second;
  const run = () => poll("sandbox state", async () => {
    const response = await writeOnce("PUT", "/sandbox", send, identity);
    return protect ? writerProtected(response) : response.ready;
  }, 1_000, 1);
  return { run, count: () => count };
}

test("a successful PUT while fenced fails even if the next reply would prove protection", async () => {
  const calls = scriptedPuts(ready, current, true);
  await assert.rejects(calls.run(), /successor accepted work/);
  assert.equal(calls.count(), 1);
});

function rejectOnce(label, first, identity) {
  test(`one PUT only on ${label} even with a ready reply queued`, async () => {
    const calls = scriptedPuts(first, identity);
    await assert.rejects(calls.run(), WriteFailed);
    assert.equal(calls.count(), 1);
  });
}

for (const [version, identity] of [["v0.8.19", legacy], ["current", current]]) {
  for (const status of [waiting, running]) {
    const complete = identity.legacy ? status : { ...status, podUid: uid };
    const name = `${version} ${status.phase}`;
    rejectOnce(`${name} with only readiness`, reply({ ready: status.ready }), identity);
    for (const [key, wrong] of Object.entries({ profile: 1, phase: false, ready: "false", deleting: 0, ...(!identity.legacy && { podUid: 5 }) })) {
      const missing = { ...complete };
      delete missing[key];
      rejectOnce(`${name} missing ${key}`, reply(missing), identity);
      rejectOnce(`${name} null ${key}`, reply({ ...complete, [key]: null }), identity);
      rejectOnce(`${name} mistyped ${key}`, reply({ ...complete, [key]: wrong }), identity);
    }
    for (const [label, invalid] of [
      ["wrong profile", { profile: "docker" }],
      ["wrong Git layout", { gitLayout: "linked" }],
      ["unexpected submodule", { gitSubmodules: ["x"] }],
      ["unknown phase", { phase: "Unknown" }],
      ["terminal pod", { phase: "Failed" }],
      ["stuck writer", { stuckTerminatingSeconds: 700 }],
      ["wrong UID", { podUid: old }],
      ["malformed UID", { podUid: "not-a-uid" }],
    ]) rejectOnce(`${name} ${label}`, reply({ ...complete, ...invalid }), identity);
  }
  rejectOnce(`${version} Ready while Pending`, reply({ ...waiting, ...(!identity.legacy && { podUid: uid }), ready: true }), identity);
}

const queued = { pending: "replacement" };
const retiring = { ...running, podUid: old, deleting: true };
for (const [label, first, identity] of [
  ["missing sandbox", { status: 200, body: {} }],
  ["null body", { status: 200, body: null }],
  ["unexpected conflict", { status: 409, body: { error: "conflict" } }],
  ["wrong success status", { ...ready, status: 202 }],
  ["null without pending replacement", reply(null)],
  ["unsolicited replacement", reply(null, queued)],
  ["legacy replacement marker", reply(null, queued), legacy],
  ["unexpected pending reason", reply(null, { pending: "unknown" }), replacement],
  ["ready queued pod", reply({ ...running, podUid: old }, queued), replacement],
  ["deleting queued pod", reply({ ...retiring, ready: false }, queued), replacement],
  ["starting queued pod", reply(null, { ...queued, start: { warm: true } }), replacement],
  ["wrong queued UID", reply({ ...waiting, podUid: uid }, queued), replacement],
  ["old pod returned after replacement", reply(retiring), { ...replacement, heldUid: uid }],
  ["queue returned after replacement", reply(null, queued), { ...replacement, heldUid: uid }],
  ["wrong retiring UID", reply({ ...retiring, podUid: uid }), replacement],
  ["ready terminal pod", reply({ ...retiring, phase: "Failed" }), replacement],
  ["old UID still serving", reply({ ...running, podUid: old }), replacement],
  ["new workspace retiring", reply(retiring)],
  ["success with error", reply(ready.body.sandbox, { error: "bad" })],
  ["contradictory start", reply(ready.body.sandbox, { start: { warm: true, cold: "empty" } })],
  ["invalid replacement", reply(retiring, { start: { replaced: null } }), replacement],
  ["ambiguous marked reply", { ...marked, body: { ...marked.body, ...ready.body } }],
  ["empty marked reply", { ...marked, body: {} }],
  ["unknown marked error", { ...marked, body: { error: "maybe previous controller" } }],
  ["unsupported legacy marker", marked, legacy],
  ["mismatched UID across progress", ready, { ...current, heldUid: old }],
  ["malformed failure details", reply(retiring, { start: { replaced: { reason: "Failed", exitCode: "1" } } }), replacement],
  ["wrong marker", { ...marked, headers: { "x-paseo-rollout-retry": "0" } }],
  ["success with refusal marker", { ...ready, headers: marked.headers }],
  ["unmarked refusal", { ...marked, headers: {} }],
]) rejectOnce(label, first, identity);

const replaced = { start: { replaced: { reason: "ProfileChanged" } } };
for (const [label, first, identity, count] of [
  ["v0.8.19 ready", reply(running), legacy, 1],
  ["v0.8.19 cold launch", reply(waiting, { start: { cold: "empty" } }), legacy, 2],
  ["v0.8.19 retiring stale pod", reply({ ...running, deleting: true }, replaced), legacy, 2],
  ["current ready", ready, current, 1],
  ["current pending", reply({ ...waiting, podUid: uid, gitSubmodules: [] }), current, 2],
  ["current running before readiness", reply({ ...running, podUid: uid, ready: false }), current, 2],
  ["current retiring stale pod", reply(retiring, replaced), replacement, 2],
  ["current retiring failed pod", reply({ ...retiring, phase: "Failed", ready: false }), replacement, 2],
  ["current queued old pod", reply({ ...running, podUid: old, ready: false }, queued), replacement, 2],
  ["current queued after retirement", reply(null, queued), replacement, 2],
  ["current replacement ready", reply(ready.body.sandbox, replaced), replacement, 1],
  ["marked handoff refusal", marked, current, 2],
]) {
  test(`${label} resolves in ${count} PUT(s)`, async () => {
    const calls = scriptedPuts(first, identity);
    assert.equal(await calls.run(), true);
    assert.equal(calls.count(), count);
  });
}

test("only a marked refusal can precede writer protection", async () => {
  const calls = scriptedPuts(marked, current, true);
  assert.equal(await calls.run(), true);
  assert.equal(calls.count(), 2);
});

test("held request keeps its UID through the Go and Node Gateways", () => {
  const held = { ...current, read: true, heldUid: uid };
  assert.equal(sandboxReady(ready, held), true);
  assert.equal(sandboxReady(reply({ ...waiting, podUid: uid }), held), false);
  assert.throws(() => sandboxReady(reply(running), held));
  assert.throws(() => sandboxReady(ready, { ...held, heldUid: old }));
  assert.throws(() => sandboxReady(ready, { ...held, currentUid: () => old }));
  assert.throws(() => sandboxReady(reply(null, queued), held));
});

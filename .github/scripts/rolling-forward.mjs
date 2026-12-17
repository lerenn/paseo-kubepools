import assert from "node:assert/strict";
import { createInterface } from "node:readline";
import { setTimeout as delay } from "node:timers/promises";

export class ForwardLost extends Error {}
export class WriteFailed extends Error {}

// Keep observing exit after the banner. A closed forward must never yield a stale port.
export async function watchForward(child, pod, tls, timeoutMs = 10_000) {
  const { name, uid } = pod.metadata;
  const lines = createInterface({ input: child.stdout });
  child.stderr.resume(); // Drain without logging kubectl output or credentials.
  const closed = new Promise((resolve) => child.once("close", resolve));
  const banner = Promise.withResolvers();
  let failure, closing, port;
  function lost(reason) {
    if (failure) return;
    failure = new ForwardLost(`port-forward ${name} (${uid}) ${port ?? "starting"}: ${reason}`);
    if (port && !closing) console.info(failure.message);
    banner.reject(failure);
  }
  child.on("error", (error) => lost(error.code ?? "child error"));
  child.once("exit", (code, signal) => lost(`exit ${signal ?? code}`));
  child.once("close", (code, signal) => lost(`close ${signal ?? code}`));
  lines.on("line", (line) => {
    const match = /^Forwarding from 127\.0\.0\.1:(\d+) -> 8443$/.exec(line);
    if (match) banner.resolve(Number(match[1]));
  });
  async function terminate() {
    if (child.exitCode === null && child.signalCode === null) child.kill();
    const force = setTimeout(() => child.kill("SIGKILL"), 1_000);
    try { await closed; } finally { clearTimeout(force); }
  }
  const timer = setTimeout(() => lost("startup timeout"), timeoutMs);
  try {
    port = await banner.promise;
    if (failure) throw failure;
    return {
      tls,
      get port() {
        if (failure) throw failure;
        if (closing) throw new ForwardLost(`Closed port-forward for ${name} (${uid})`);
        return port;
      },
      close: () => closing ??= terminate(),
    };
  } catch (error) {
    await terminate();
    throw error;
  } finally {
    clearTimeout(timer);
    lines.close();
    child.stdout.resume();
  }
}

// A check signals progress by returning a falsy value. Exceptions are terminal,
// especially when a later successful response could hide a broken writer fence.
export async function poll(description, check, timeoutMs, intervalMs) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const value = await check();
    if (value) return value;
    await delay(intervalMs);
  }
  throw new Error(`Timed out waiting for ${description}.`);
}

function fields(value, allowed) {
  assert.ok(value && typeof value === "object" && !Array.isArray(value));
  for (const key of Object.keys(value)) assert.ok(allowed.includes(key), `Unexpected field ${key}`);
}

const protectedWriter = "This workspace is still running a command on the previous controller. Retry shortly.";
const handoffErrors = new Set([
  protectedWriter, "Gateway is draining.", "Gateway is not the active leader.", "Gateway leadership is changing.",
  "Controller is not the active leader.", "Controller leadership is changing.", "Controller is temporarily unavailable.",
]);

export function rolloutRefusal({ status, headers, body }) {
  const marker = headers?.["x-paseo-rollout-retry"];
  if (marker === undefined) return false;
  assert.equal(status, 503);
  assert.equal(marker, "1");
  fields(body, ["error"]);
  assert.ok(handoffErrors.has(body.error), "Unexpected rollout refusal");
  return true;
}

export function writerProtected(response) {
  assert.ok(rolloutRefusal(response), "The successor accepted work or failed to signal a rollout refusal");
  return response.body.error === protectedWriter;
}

const uidPattern = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

function checkFailure(failure, history = false) {
  const strings = ["container", "finishedAt", "message", "limit"];
  fields(failure, ["reason", "exitCode", "likelyOOM", ...strings, ...(history ? ["podUid", "at", "replaced"] : [])]);
  assert.ok(typeof failure.reason === "string" && failure.reason.trim());
  for (const key of strings) if (key in failure) assert.equal(typeof failure[key], "string");
  if ("exitCode" in failure) assert.ok(Number.isInteger(failure.exitCode));
  if ("likelyOOM" in failure) assert.equal(typeof failure.likelyOOM, "boolean");
  if (history) {
    assert.match(failure.podUid, uidPattern);
    assert.ok(typeof failure.at === "string" && Number.isFinite(Date.parse(failure.at)));
    assert.equal(typeof failure.replaced, "boolean");
  }
}

function checkStart(start, deleting) {
  fields(start, ["warm", "warmOutcome", "cold", "replaced"]);
  if ("warm" in start) assert.equal(start.warm, true);
  if ("cold" in start) assert.ok(typeof start.cold === "string" && !start.warm);
  if ("warmOutcome" in start) {
    assert.ok(["hit", "empty", "incompatible", "unavailable"].includes(start.warmOutcome));
    assert.equal(start.warmOutcome === "hit", !!start.warm);
  }
  if ("replaced" in start) checkFailure(start.replaced);
  assert.ok(start.warm || "cold" in start || start.replaced);
  if (deleting) assert.deepEqual(Object.keys(start), ["replaced"]);
}

// The backend selects the contract. A Node Gateway in front of Go still forwards podUid.
export function sandboxReady(response, { legacy = false, currentUid, replacing, heldUid, read = false } = {}) {
  if (rolloutRefusal(response)) {
    assert.ok(!legacy, "v0.8.19 does not support handoff retries");
    return false;
  }
  assert.equal(response.status, 200);
  fields(response.body, read ? ["sandbox", "lastFailure"] : ["sandbox", "pending", "start"]);
  const { sandbox, pending, start, lastFailure } = response.body;
  if (pending !== undefined) {
    assert.ok(!legacy && replacing && heldUid === undefined, "Unexpected replacement");
    assert.match(replacing, uidPattern);
    assert.equal(pending, "replacement");
    assert.equal(start, undefined);
    if (sandbox === null) return false; // Old UID retired, replacement still queued.
    assert.equal(sandbox?.ready, false);
    assert.equal(sandbox.deleting, false);
  }
  fields(sandbox, ["profile", "phase", "ready", "deleting", "gitLayout", "gitSubmodules", "podUid"]);
  const { profile, phase, ready, deleting, podUid } = sandbox;
  assert.equal(profile, "standard");
  assert.equal(typeof ready, "boolean");
  assert.equal(typeof deleting, "boolean");
  assert.ok(["Pending", "Running"].includes(phase) || (deleting && ["Failed", "Succeeded"].includes(phase)));
  if (ready) assert.equal(phase, "Running");
  if ("gitLayout" in sandbox) assert.equal(sandbox.gitLayout, "none");
  if ("gitSubmodules" in sandbox) assert.deepEqual(sandbox.gitSubmodules, []);
  if (start !== undefined) checkStart(start, deleting);
  if (lastFailure !== undefined) checkFailure(lastFailure, true);
  if (legacy) {
    assert.ok(!("podUid" in sandbox), "Unexpected pod UID on v0.8.19");
  } else {
    assert.match(podUid, uidPattern);
    if (deleting || pending) {
      // The named Pod can disappear before this reply arrives. Only the known old UID may retire.
      assert.equal(heldUid, undefined, "Old writer returned after its replacement");
      assert.equal(podUid, replacing, "Wrong retiring writer");
    } else {
      assert.notEqual(podUid, replacing, "Replacement still has the old writer UID");
      if (heldUid !== undefined) assert.equal(podUid, heldUid, "Held request changed pod");
      assert.equal(podUid, currentUid(), "Response does not identify the workspace Pod");
    }
  }
  // Both controllers can preserve Running/Ready on a terminating Pod.
  return ready && !deleting;
}

export async function writeOnce(method, path, send, identity) {
  try {
    const response = await send();
    if (method === "PUT") return { ...response, ready: sandboxReady(response, identity) };
    assert.equal(method, "DELETE");
    assert.equal(response.status, 202);
    assert.equal(response.headers?.["x-paseo-rollout-retry"], undefined);
    assert.deepEqual(response.body, { sandbox: null });
    return response;
  } catch (cause) {
    throw new WriteFailed(`${method} ${path} failed, refusing to replay`, { cause });
  }
}

// Only the read-only probe may reconnect. Even a reset during DELETE can mean it committed.
export async function stopForRollback(expected, { active, endpoint, open, call, stop }) {
  const { name, uid } = expected.metadata;
  function checkLeader() {
    const leader = active();
    assert.ok(leader && leader.metadata.name === name && leader.metadata.uid === uid && endpoint(uid),
      `Expected Ready Gateway leader ${name} (${uid}) with a ready endpoint before rollback`);
  }
  for (const workspace of ["long", "new", "contended"]) {
    for (let attempt = 0; ; attempt++) {
      checkLeader();
      const server = await open(expected);
      try {
        try {
          const response = await call(server, "GET", "/v1/gateway/profiles");
          assert.equal(response.status, 200);
          assert.ok(response.body.profiles?.some(({ id, controller }) => id === "standard" && controller === "standard"));
          checkLeader();
          assert.ok(server.port, "Gateway forward closed during verification");
        } catch (error) {
          if (attempt === 0 && (error instanceof ForwardLost || error.code === "ECONNREFUSED" || error.code === "ECONNRESET")) continue;
          throw error;
        }
        await stop(server, workspace);
        break;
      } finally {
        await server.close();
      }
    }
  }
}

import assert from "node:assert/strict";
import { once } from "node:events";
import { Agent, request } from "node:https";
import { createInterface } from "node:readline";
import { setTimeout as delay } from "node:timers/promises";

// Bind each synchronous guard to its caller's remaining budget. The helpers
// below run synchronously, so the bound cannot leak into another async task.
let commandDeadline = Infinity;

export function bounded(deadline, check) {
  const prior = commandDeadline;
  commandDeadline = Math.min(prior, deadline);
  try {
    assert.ok(Date.now() < commandDeadline, "fixture guard timed out before command");
    const result = check();
    assert.ok(Date.now() < commandDeadline, "fixture guard timed out");
    return result;
  } finally {
    commandDeadline = prior;
  }
}

export function commandOptions(timeout) {
  if (commandDeadline === Infinity) return { timeout };
  const left = commandDeadline - Date.now();
  assert.ok(left > 0, "fixture guard timed out before command");
  return { timeout: Math.min(timeout, left), killSignal: "SIGKILL" };
}

// Only the kubectl children started by this fixture are tracked here.
export async function closeChildren(children) {
  const alive = child => child.exitCode === null && child.signalCode === null;
  await Promise.all(children.filter(alive).map(async child => {
    for (const signal of ["SIGTERM", "SIGKILL"]) {
      if (!alive(child)) return;
      const closed = once(child, "close", { signal: AbortSignal.timeout(5_000) });
      child.kill(signal);
      try {
        await closed;
        return;
      } catch (error) {
        if (error.name !== "AbortError" || signal === "SIGKILL") throw error;
      }
    }
  }));
}

// The Park entry identifies the same operation throughout retirement. A
// terminal acknowledgement must agree with the first independent observation.
export function parkSettled(ack, receipt) {
  assert.equal(receipt.workspaceId, ack.workspaceId);
  assert.equal(receipt.operationId, ack.operationId);
  assert.equal(receipt.revision, ack.revision);
  if (ack.state === "parked") assert.deepEqual(receipt, ack);
  if (receipt.state === "parking") {
    assert.equal(ack.state, "parking");
    assert.ok(receipt.holdReason === undefined || receipt.holdReason === "retirement_unconfirmed");
    return false;
  }
  assert.equal(receipt.state, "parked");
  assert.equal(receipt.holdReason, undefined);
  return true;
}

// A Gateway can echo the requested ID without reaching the journal. Only the
// exact API 2 unknown response permits another passive read. Never retry an
// assertion, a current observation, or the operation that created the receipt.
export async function parkHistory(parkId, guard, read) {
  const signal = AbortSignal.timeout(30_000);
  const deadline = Date.now() + 30_000;
  let attempt = 0;
  for (const wait of [0, 250, 500, 1000]) {
    if (wait) await delay(wait, undefined, { signal });
    bounded(deadline, guard);
    assert.ok(Date.now() < deadline, "Park history deadline exceeded");
    signal.throwIfAborted();
    const result = await read(parkId, signal);
    signal.throwIfAborted();
    assert.ok(Date.now() < deadline, "Park history deadline exceeded");
    console.log(`Park history ${parkId}, read ${++attempt}/4 returned ${result.state}`);
    if (result.state !== "unknown") return result;
    assert.deepEqual(result, {
      workspaceId: "new", operationId: parkId, state: "unknown", revision: "unavailable",
      canPark: false, canRequeue: false, holdReason: "operation_unknown",
    });
  }
  throw new Error(`Park history unresolved after four exact reads for ${parkId}`);
}

// Only trust the listener announced by this kubectl process. In particular,
// a successful request to a previous generation's port is not a startup signal.
export async function listen(child, target) {
  const forward = { child, target, closed: false };
  const lines = createInterface({ input: child.stdout });
  child.once("close", () => { forward.closed = true; lines.close(); });
  child.once("error", () => { forward.closed = true; lines.close(); });
  const timer = setTimeout(() => lines.close(), 30_000);
  try {
    for await (const line of lines) {
      const match = /^Forwarding from 127\.0\.0\.1:(\d+) -> \d+$/.exec(line);
      if (match) return Object.assign(forward, { port: Number(match[1]) });
    }
    throw new Error(`No listener from kubectl for ${target}`);
  } finally {
    clearTimeout(timer);
    lines.close();
    child.stdout.resume();
  }
}

export function assertOwner(forwards, port, forward) {
  const { child, target } = forward;
  assert.ok(forwards.get(port) === forward && !forward.closed && !child.killed &&
    child.exitCode === null && child.signalCode === null, `Lost forward for ${target} (pid ${child.pid})`);
}

function fields(body, allowed) {
  assert.ok(body && typeof body === "object" && !Array.isArray(body));
  for (const name of Object.keys(body)) assert.ok(allowed.includes(name), "unexpected response field " + name);
}

// JSON.parse keeps only the last occurrence. Check each object's decoded
// keys first, including escaped spellings, before trusting any response.
export function parseReply(bytes) {
  const text = new TextDecoder("utf-8", { fatal: true }).decode(bytes);
  const scopes = [];
  for (const [token, key, colon] of text.matchAll(/[{}]|("(?:[^"\\]|\\.)*")(\s*:)?/gs)) {
    if (token === "{") scopes.push(new Set());
    else if (token === "}") scopes.pop();
    else if (colon) {
      const name = JSON.parse(key);
      const keys = scopes.at(-1);
      assert.ok(keys && !keys.has(name), "duplicate JSON member");
      keys.add(name);
    }
  }
  return JSON.parse(text);
}

export function api2(headers, drain = false) {
  assert.equal(headers["x-paseo-sandbox-api"], "2");
  assert.equal(headers["x-paseo-rollout-retry"], drain ? "1" : undefined);
  assert.equal(headers["retry-after"], undefined);
}

export function checkParking(body, operationId, expectedRevision) {
  fields(body, ["workspaceId", "operationId", "state", "revision", "canPark", "canRequeue", "holdReason"]);
  if (operationId) assert.equal(body.operationId, operationId);
  assert.equal(typeof body.canPark, "boolean");
  assert.equal(typeof body.canRequeue, "boolean");
  if (body.state === "unknown") {
    assert.ok(operationId);
    assert.deepEqual(body, { workspaceId: body.workspaceId, operationId, state: "unknown",
      revision: "unavailable", canPark: false, canRequeue: false, holdReason: "operation_unknown" });
    return;
  }
  assert.ok(["running", "parking", "parked", "restoring"].includes(body.state));
  assert.match(body.revision, /^[a-f0-9]{64}$/);
  assert.notEqual(body.revision, expectedRevision);
  if (body.state === "running") assert.equal(body.operationId, operationId);
  else assert.ok(typeof body.operationId === "string" && body.operationId);
  if (body.canPark || body.canRequeue) {
    assert.ok(!operationId && !body.holdReason && body.canPark !== body.canRequeue);
    assert.equal(body.state, body.canPark ? "running" : "parked");
  }
  if (body.holdReason !== undefined) {
    assert.ok((body.state === "running" && !operationId && body.holdReason === "activity_unverified") ||
      (body.state === "parking" && body.holdReason === "retirement_unconfirmed") ||
      (body.state === "parked" && body.holdReason === "queue_unavailable"));
  }
}

function checkFailure(failure) {
  fields(failure, ["reason", "container", "exitCode", "finishedAt", "message", "limit", "likelyOOM"]);
  assert.ok(typeof failure.reason === "string" && failure.reason);
  for (const name of ["container", "finishedAt", "message", "limit"]) {
    if (name in failure) assert.equal(typeof failure[name], "string");
  }
  if ("exitCode" in failure) assert.ok(Number.isInteger(failure.exitCode));
  if ("likelyOOM" in failure) assert.equal(failure.likelyOOM, true);
}

// Validate inside the guarded write, before any readiness loop sees the result.
export function checkPut(path, input, result) {
  if (path === "/v1/warm-pool") {
    fields(result, ["reservations"]);
    const expected = new Set(input.reservations.map(entry => entry.id));
    assert.equal(expected.size, input.reservations.length);
    assert.ok(Array.isArray(result.reservations));
    for (const entry of result.reservations) {
      fields(entry, ["id", "state", "preparing", "replaced"]);
      assert.ok(expected.delete(entry.id), "unexpected or repeated reservation");
      assert.ok(["absent", "preparing", "starting", "ready", "assigned", "retiring", "retired"].includes(entry.state));
      for (const key of ["preparing", "replaced"]) {
        if (!Object.hasOwn(entry, key)) continue;
        fields(entry[key], ["reason", "detail"]);
        assert.ok(typeof entry[key].reason === "string" && entry[key].reason);
        if ("detail" in entry[key]) assert.equal(typeof entry[key].detail, "string");
      }
    }
    assert.equal(expected.size, 0, "incomplete inventory acknowledgement");
    return result;
  }
  assert.ok(path.startsWith("/v1/sandboxes/"));
  fields(result, ["sandbox", "start"]);
  const { sandbox, start } = result;
  const standard = input.profile === "standard";
  fields(sandbox, ["profile", "podUid", "phase", "ready", "deleting", "gitLayout", "gitSubmodules",
    "stuckTerminatingSeconds"]);
  assert.equal(sandbox.profile, input.profile);
  if ("gitLayout" in sandbox) assert.equal(sandbox.gitLayout, "linked");
  if ("gitSubmodules" in sandbox) {
    assert.ok(Array.isArray(sandbox.gitSubmodules) && sandbox.gitSubmodules.every(path => typeof path === "string"));
  }
  assert.match(sandbox.podUid, /^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$/);
  assert.equal(typeof sandbox.ready, "boolean");
  // Only Standard exercises crash replacement. The old pod may still
  // have a stale Ready condition when the kubelet reports eviction.
  if (standard && sandbox.deleting === true) {
    assert.ok(["Running", "Pending", "Failed", "Succeeded"].includes(sandbox.phase));
    if ("stuckTerminatingSeconds" in sandbox) {
      assert.ok(Number.isInteger(sandbox.stuckTerminatingSeconds) && sandbox.stuckTerminatingSeconds >= 0);
    }
  } else {
    assert.equal(sandbox.deleting, false);
    assert.equal(sandbox.stuckTerminatingSeconds, undefined);
    assert.ok(sandbox.phase === "Running" || (!sandbox.ready && sandbox.phase === "Pending"));
  }
  if (start !== undefined) {
    fields(start, ["warm", "cold", "warmOutcome", "replaced"]);
    if ("replaced" in start) {
      assert.ok(standard);
      checkFailure(start.replaced);
    }
    assert.ok(Object.keys(start).length > 0);
    if ("warm" in start) assert.equal(start.warm, true);
    if ("cold" in start) assert.ok(typeof start.cold === "string" && start.cold);
    if ("warmOutcome" in start) assert.equal(typeof start.warmOutcome, "string");
    assert.ok(!(start.warm && start.cold));
  }
  // The controller can report a stale Ready condition during retirement.
  // Keep the UID, phase and replacement evidence, but only expose usable
  // readiness to launch consumers, including the one-shot post-roll checks.
  return sandbox.deleting ? { ...result, sandbox: { ...sandbox, ready: false } } : result;
}

export function acknowledgedWriter(peer, workspace, pod) {
  if (peer.id === "docker") {
    const expected = peer.writers?.get(`/v1/sandboxes/${workspace}`);
    assert.ok(expected, `missing launch acknowledgement for ${workspace}`);
    assert.equal(pod.metadata.uid, expected, `Docker ${workspace} changed writer after launch`);
  }
  return pod;
}

export function checkProfile(id, body) {
  fields(body, ["profiles"]);
  assert.ok(Array.isArray(body.profiles));
  assert.equal(body.profiles.length, 1, "expected exactly one controller profile");
  fields(body.profiles[0], ["id", "privileged", "label", "description", "resources", "ssh",
    "warmPoolCount", "warmPoolSizing", "warmPoolSurge"]);
  assert.equal(body.profiles[0].id, id);
  assert.equal(body.profiles[0].privileged, id === "docker");
}

export async function jsonCall(options, input) {
  const req = request(options);
  const response = once(req, "response");
  let body;
  req.on("error", error => body?.destroy(error));
  req.on("timeout", () => req.destroy(new Error("timeout")));
  req.end(input === undefined ? undefined : JSON.stringify(input));
  const [res] = await response;
  body = res;
  const chunks = [];
  for await (const chunk of res) chunks.push(chunk);
  const parsed = parseReply(Buffer.concat(chunks));
  const { statusCode: status, headers } = res;
  const launch = options.method === "PUT" && options.path.startsWith("/v1/sandboxes/");
  // Only this controller refusal precedes Launch. A marker alone, a failed
  // probe, or a mixture of success and error must never authorize a retry.
  const previousController = launch && status === 503 && headers["x-paseo-rollout-retry"] === "1";
  api2(headers, previousController);
  if (status < 200 || status >= 300) {
    const crash = launch && input.profile === "standard" && status === 409 &&
      typeof parsed?.error === "string" && parsed.error.startsWith("The workspace crashed again");
    fields(parsed, crash ? ["error", "failure"] : ["error"]);
    assert.ok(typeof parsed.error === "string" && parsed.error);
    if ("failure" in parsed) {
      checkFailure(parsed.failure);
      const { reason, container, limit, exitCode, likelyOOM } = parsed.failure;
      assert.equal(container, "main");
      assert.equal(limit, "256Mi");
      assert.ok(reason === "OOMKilled" || (reason === "Error" && exitCode === 137 && likelyOOM));
    }
    if (previousController) {
      assert.equal(parsed.error, "This workspace is still running a command on the previous controller. Retry shortly.");
    }
    throw Object.assign(new Error(`${options.method} ${options.path}: ${status} ${parsed.error}`),
      { status, headers, previousController });
  }
  assert.equal(status, options.method === "DELETE" ? 202 : 200);
  if (options.method === "DELETE") assert.deepEqual(parsed, { sandbox: null });
  if (options.method === "PUT") return checkPut(options.path, input, parsed);
  return parsed;
}

// Inventory on both backends and every Docker write must use the same
// authenticated connection as the passive readiness probe. Never redial.
export async function verifiedWrite(id, options, input, check, probeHeaders) {
  const agent = new Agent({ keepAlive: true, maxSockets: 1 });
  try {
    const signal = AbortSignal.timeout(20_000);
    const deadline = Date.now() + 20_000;
    const profile = await jsonCall({ ...options, signal, agent, method: "GET", path: "/v1/profiles", headers: probeHeaders });
    checkProfile(id, profile);
    agent.createConnection = (_, callback) => callback(Object.assign(
      new Error("Profile connection closed before write"), { beforeWrite: true }));
    bounded(deadline, check);
    assert.ok(Date.now() < deadline, "Controller readiness expired before dispatch");
    signal.throwIfAborted();
    return await jsonCall({ ...options, signal, agent }, input);
  } finally {
    agent.destroy();
  }
}

// Diagnose against the same physical writer, even after an uncertain 503.
// Neither an absent pod nor a terminating one proves which request caused it.
export async function stopOnce(original, key, inspect, inode, dispatch) {
  const { uid, name, annotations } = original.metadata;
  assert.ok(uid && name);
  const revision = "paseo.dev/sandbox-pod-revision";
  const stamp = "paseo.dev/parking-launch";
  assert.match(annotations[revision], /^[a-f0-9]{64}$/);
  assert.match(annotations[stamp], /^[a-f0-9]{64}$/);
  const slot = bounded(Date.now() + 5_000, inode);
  assert.match(slot, /^\d+:\d+$/);
  function observe() {
    const pod = inspect();
    if (!pod) return "absent";
    const m = pod.metadata;
    if (m.uid !== uid || m.name !== name) return "different writer";
    if ((m.labels["paseo.dev/assignment"] ?? m.name) !== key ||
        m.annotations[revision] !== annotations[revision] || m.annotations[stamp] !== annotations[stamp]) {
      return "writer changed";
    }
    if (m.deletionTimestamp) return "terminating";
    if (inode() !== slot) return "session changed";
    return pod.status?.conditions?.some(c => c.type === "Ready" && c.status === "True") ? "ready" : "not ready";
  }
  try {
    await dispatch(() => assert.equal(observe(), "ready"));
  } catch (error) {
    let observed = "unavailable";
    try { observed = bounded(Date.now() + 5_000, observe); } catch { /* Preserve the original failure. */ }
    error.message += `; original UID ${uid}, observed ${observed}, no replay`;
    throw error;
  }
}

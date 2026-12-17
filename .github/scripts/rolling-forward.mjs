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

export function rolloutRefusal({ status, headers, body }) {
  const marker = headers?.["x-paseo-rollout-retry"];
  if (marker === undefined) return false;
  assert.equal(status, 503);
  assert.equal(marker, "1");
  assert.ok(body && typeof body === "object" && !Array.isArray(body) && !("sandbox" in body) && !("pending" in body));
  if ("error" in body) assert.ok(typeof body.error === "string" && body.error.trim());
  return true;
}

export function writerProtected(response) {
  assert.ok(rolloutRefusal(response), "The successor accepted work or failed to signal a rollout refusal");
  assert.equal(typeof response.body.error, "string");
  return /previous controller/.test(response.body.error);
}

export function sandboxReady(response) {
  if (rolloutRefusal(response)) return false;
  assert.equal(response.status, 200);
  assert.ok(response.body && typeof response.body === "object" && !Array.isArray(response.body));
  const { sandbox, pending } = response.body;
  assert.ok(!("error" in response.body), "Unexpected error in a successful sandbox response");
  if (pending !== undefined) {
    assert.equal(pending, "replacement");
    if (sandbox === null) return false; // Old UID retired, replacement still queued.
    assert.equal(sandbox?.ready, false);
  }
  assert.equal(typeof sandbox?.ready, "boolean");
  if (sandbox.deleting !== undefined) assert.equal(typeof sandbox.deleting, "boolean");
  if (sandbox.profile !== undefined) assert.equal(sandbox.profile, "standard");
  if (sandbox.phase !== undefined) {
    assert.ok(["Pending", "Running", "Failed", "Succeeded"].includes(sandbox.phase));
    if (!sandbox.deleting) assert.ok(["Pending", "Running"].includes(sandbox.phase));
    if (sandbox.ready && !sandbox.deleting) assert.equal(sandbox.phase, "Running");
  }
  if (sandbox.deleting) return false;
  return sandbox.ready;
}

export async function writeOnce(method, path, send) {
  try {
    const response = await send();
    if (method === "PUT") {
      sandboxReady(response); // Validate before a caller can decide to poll again.
    } else {
      assert.equal(method, "DELETE");
      assert.equal(response.status, 202);
      // Acceptance starts retirement. The caller separately verifies Pod absence.
      assert.ok(response.body && typeof response.body === "object" && !Array.isArray(response.body));
      assert.ok(!("error" in response.body));
      if ("sandbox" in response.body) assert.equal(response.body.sandbox, null);
    }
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

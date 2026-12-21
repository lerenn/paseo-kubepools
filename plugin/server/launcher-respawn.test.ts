import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { constants, createSecureServer } from "node:http2";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { EnsureRetry, serveEnsureSocket } from "./ensure-socket.js";

const launcher = new URL("../launcher/workspace-exec.mjs", import.meta.url).pathname;

// A Gateway that answers exec with 409 "Workspace is not ready." until the workspace exists, then runs it.
async function fakeGateway(dir: string, state: { ready: boolean; execs: number; reply?: "rollout" | "generic" | "reset"; probeRefusal?: boolean }) {
  execFileSync("openssl", ["req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes",
    "-keyout", "key.pem", "-out", "cert.pem", "-days", "1", "-subj", "/CN=127.0.0.1", "-addext", "subjectAltName=IP:127.0.0.1"],
  { cwd: dir, stdio: "ignore" });
  const server = createSecureServer({ key: readFileSync(join(dir, "key.pem")), cert: readFileSync(join(dir, "cert.pem")) });
  const sessions = new Set();
  server.on("session", (session) => sessions.add(session));
  server.on("stream", (stream, headers) => {
    if (headers[":path"] === "/v1/gateway/healthz") {
      if (state.probeRefusal) {
        state.probeRefusal = false;
        stream.respond({ ":status": 503, "x-paseo-rollout-retry": "1" });
        return void stream.end(JSON.stringify({ ok: false, type: "gateway" }));
      }
      stream.respond({ ":status": 200, "content-type": "application/json" });
      return void stream.end(JSON.stringify({ ok: true, type: "gateway" }));
    }
    state.execs++;
    if (state.reply) {
      const reply = state.reply;
      state.reply = undefined;
      if (reply === "reset") {
        stream.on("error", () => {});
        return stream.close(constants.NGHTTP2_INTERNAL_ERROR);
      }
      stream.respond({ ":status": 503, ...(reply === "rollout" && { "x-paseo-rollout-retry": "1" }) });
      return void stream.end(JSON.stringify({ error: "Unavailable" }));
    }
    if (!state.ready) {
      stream.respond({ ":status": 409, "content-type": "application/json", "x-paseo-sandbox-api": "2" });
      return void stream.end(JSON.stringify({ error: "Workspace is not ready." }));
    }
    stream.respond({ ":status": 200, "x-paseo-sandbox-api": "2" });
    const frame = (type: number, payload: Buffer) => {
      const header = Buffer.alloc(5);
      header[0] = type;
      header.writeUInt32BE(payload.length, 1);
      return Buffer.concat([header, payload]);
    };
    stream.write(frame(1, Buffer.from("hello\n")));
    stream.end(frame(3, Buffer.from([0])));
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  return { server, sessions, url: `https://127.0.0.1:${(server.address() as AddressInfo).port}/`, ca: join(dir, "cert.pem") };
}

function run(dir: string, url: string, ca: string, socket?: string, handoff = false, capacity = false, capacitySocket?: string) {
  writeFileSync(join(dir, "token"), "a".repeat(43));
  return new Promise<{ code: number | null; stdout: string; stderr: string }>((resolve) => {
    const child = spawn(process.execPath, [launcher, "--url", url, "--token-file", join(dir, "token"), "--ca-file", ca,
      "--workspace", "w1", "--cwd", "/wt", ...(socket ? ["--ensure-socket", socket, "--connection-id", "stack", "--profile", "tools-pool", "--privileged", "true"] : []),
      ...(handoff ? ["--wait-for-handoff", "true"] : []),
      ...(capacity ? ["--wait-for-capacity", "true"] : []),
      ...(capacitySocket ? ["--capacity-socket", capacitySocket] : []),
      "--", "claude"],
    { stdio: ["ignore", "pipe", "pipe"] });
    let stdout = "";
    let stderr = "";
    child.stdout.on("data", (chunk) => { stdout += chunk; });
    child.stderr.on("data", (chunk) => { stderr += chunk; });
    child.on("close", (code) => resolve({ code, stdout, stderr }));
  });
}

test("a harness respawned without the launch hook starts its missing workspace through the plugin and runs", async () => {
  const dir = realpathSync(mkdtempSync(join(tmpdir(), "launcher-respawn-")));
  const state = { ready: false, execs: 0 };
  const gateway = await fakeGateway(dir, state);
  const ensured: string[] = [];
  const socket = await serveEnsureSocket(join(dir, "plugin"), async ({ workspaceId, cwd }) => {
    ensured.push(`${workspaceId} ${cwd}`);
    state.ready = true;
  }, () => {});
  try {
    // Before: the workspace is gone and the launcher exits 125, as on Demo.
    const old = await run(dir, gateway.url, gateway.ca);
    assert.equal(old.code, 125);
    assert.match(old.stderr, /Workspace is not ready\./);

    // Now: it asks the plugin, which runs the launch, and the retried exec runs the harness.
    const respawned = await run(dir, gateway.url, gateway.ca, socket!.path);
    assert.equal(respawned.code, 0, respawned.stderr);
    assert.equal(respawned.stdout, "hello\n");
    assert.match(respawned.stderr, /Workspace is not ready\. Starting the workspace again/);
    assert.deepEqual(ensured, ["w1 /wt"]);

    // The plugin can't start it (the crash-loop guard, say): one clear failure, no loop.
    state.ready = false;
    await socket!.close();
    const refusing = await serveEnsureSocket(join(dir, "plugin"), async () => {
      throw new Error("The workspace crashed again (OOMKilled in main (limit 6Gi)) 2 min after it was restarted.");
    }, () => {});
    const before = state.execs;
    const refused = await run(dir, gateway.url, gateway.ca, refusing!.path);
    assert.equal(refused.code, 125);
    assert.match(refused.stderr, /could not start the workspace again: The workspace crashed again/);
    assert.equal(state.execs - before, 1, "no retry after the plugin refused");
    await refusing!.close();
  } finally {
    await socket?.close().catch(() => undefined);
    gateway.server.close();
    rmSync(dir, { recursive: true, force: true });
  }
});

test("a deferred handoff finishes provisioning before dispatching exec", async () => {
  const dir = realpathSync(mkdtempSync(join(tmpdir(), "launcher-handoff-")));
  const state = { ready: false, execs: 0 };
  const gateway = await fakeGateway(dir, state);
  let dispatchesDuringHandoff = -1;
  const socket = await serveEnsureSocket(join(dir, "plugin"), async () => {
    dispatchesDuringHandoff = state.execs;
    state.ready = true;
  });
  try {
    const result = await run(dir, gateway.url, gateway.ca, socket!.path, true);
    assert.equal(result.code, 0, result.stderr);
    assert.equal(result.stdout, "hello\n");
    assert.equal(dispatchesDuringHandoff, 0);
    assert.equal(state.execs, 1);
  } finally {
    await socket?.close();
    gateway.server.close();
    rmSync(dir, { recursive: true, force: true });
  }
});

test("a capacity-blocked launch resumes through the same route without dispatching exec early", async () => {
  const dir = realpathSync(mkdtempSync(join(tmpdir(), "launcher-capacity-")));
  const state = { ready: false, execs: 0 };
  const gateway = await fakeGateway(dir, state);
  let attempts = 0;
  const socket = await serveEnsureSocket(join(dir, "plugin"), async ({ workspaceId, cwd, expectedRoute }) => {
    assert.equal(workspaceId, "w1");
    assert.equal(cwd, "/wt");
    assert.deepEqual(expectedRoute, { connectionId: "stack", url: gateway.url, profile: "tools-pool", privileged: true });
    assert.equal(state.execs, 0);
    if (++attempts <= 3) throw new EnsureRetry("Stack Docker state storage is still at capacity.");
    state.ready = true;
  });
  try {
    const result = await run(dir, gateway.url, gateway.ca, socket!.path, false, true, socket!.capacityPath);
    assert.equal(result.code, 0, result.stderr);
    assert.equal(result.stdout, "hello\n");
    assert.match(result.stderr, /waiting for Stack Docker state capacity/);
    assert.equal(attempts, 4);
    assert.equal(state.execs, 1);
  } finally {
    await socket?.close();
    gateway.server.close();
    rmSync(dir, { recursive: true, force: true });
  }
});

test("a saved harness enters the capacity wait when a restart cannot allocate storage", async () => {
  const dir = realpathSync(mkdtempSync(join(tmpdir(), "respawn-capacity-")));
  const state = { ready: false, execs: 0 };
  const gateway = await fakeGateway(dir, state);
  let attempts = 0;
  const socket = await serveEnsureSocket(join(dir, "plugin"), async ({ expectedRoute }) => {
    assert.equal(state.execs, 1, "the only previous exec was rejected before dispatch");
    if (++attempts === 1) {
      assert.equal(expectedRoute?.connectionId, "stack");
      throw new EnsureRetry("At capacity");
    }
    assert.equal(expectedRoute?.connectionId, "stack");
    state.ready = true;
  });
  try {
    const result = await run(dir, gateway.url, gateway.ca, socket!.path, false, false, socket!.capacityPath);
    assert.equal(result.code, 0, result.stderr);
    assert.equal(result.stdout, "hello\n");
    assert.equal(attempts, 2);
    assert.equal(state.execs, 2);
  } finally {
    await socket?.close();
    gateway.server.close();
    rmSync(dir, { recursive: true, force: true });
  }
});

test("the launcher retries explicit rollout refusals on fresh connections and never replays an unconfirmed exec", async () => {
  const dir = realpathSync(mkdtempSync(join(tmpdir(), "launcher-rollout-")));
  const state = { ready: true, execs: 0, probeRefusal: true, reply: "rollout" as "rollout" | "generic" | "reset" };
  const gateway = await fakeGateway(dir, state);
  try {
    const retried = await run(dir, gateway.url, gateway.ca);
    assert.equal(retried.code, 0, retried.stderr);
    assert.equal(retried.stdout, "hello\n");
    assert.equal(state.execs, 2);
    assert.equal(gateway.sessions.size, 3, "probe and exec refusals each require a new verified TLS session");

    state.reply = "generic";
    const generic = await run(dir, gateway.url, gateway.ca);
    assert.equal(generic.code, 125);
    assert.equal(state.execs, 3);

    state.reply = "reset";
    const reset = await run(dir, gateway.url, gateway.ca);
    assert.equal(reset.code, 255);
    assert.equal(state.execs, 4);
  } finally {
    gateway.server.close();
    rmSync(dir, { recursive: true, force: true });
  }
});

test("the launch socket is private to the daemon user and rejects malformed requests", async () => {
  const dir = realpathSync(mkdtempSync(join(tmpdir(), "ensure-socket-")));
  try {
    const socket = (await serveEnsureSocket(join(dir, "plugin"), async () => {}, () => {}))!;
    const { statSync } = await import("node:fs");
    assert.equal(statSync(join(dir, "plugin")).mode & 0o777, 0o700);
    assert.equal(statSync(socket.path).mode & 0o777, 0o600, "the socket behind the fixed name");
    const { connect } = await import("node:net");
    const ask = (line: string) => new Promise<string>((resolve) => {
      const client = connect(socket.path);
      let answer = "";
      client.on("data", (chunk) => { answer += chunk; });
      client.on("end", () => resolve(answer));
      client.on("error", (error) => resolve(`error: ${error.message}`));
      client.write(line + "\n");
    });
    assert.match(await ask("not json"), /Invalid request/);
    assert.match(await ask(JSON.stringify({ workspaceId: "w", cwd: "relative" })), /Invalid request/);
    assert.match(await ask(JSON.stringify({ workspaceId: "w", cwd: "/wt" })), /"ok":true/);
    // One request per connection: a second line doesn't start a second launch.
    let launches = 0;
    const counting = (await serveEnsureSocket(join(dir, "plugin"), async () => { launches++; }, () => {}))!;
    assert.equal(counting.path, socket.path, "the same path across reloads, so saved wraps keep working");
    const two = await new Promise<string>((resolve) => {
      const client = connect(counting.path);
      let answer = "";
      client.on("data", (chunk) => { answer += chunk; });
      client.on("end", () => resolve(answer));
      client.write(JSON.stringify({ workspaceId: "w", cwd: "/wt" }) + "\n" + JSON.stringify({ workspaceId: "w", cwd: "/wt" }) + "\n");
    });
    assert.equal(two, JSON.stringify({ ok: true }));
    assert.equal(launches, 1);
    // A reload: the new instance took the path; closing the old one leaves the new socket in place.
    await socket.close();
    assert.match(await ask(JSON.stringify({ workspaceId: "w", cwd: "/wt" })), /"ok":true/);
    assert.equal(launches, 2);
    await counting.close();
    // A path too long for a socket: no socket, and wraps don't carry it.
    assert.equal(await serveEnsureSocket(join(dir, "x".repeat(120)), async () => {}, () => {}), undefined);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("a disposed plugin instance never clears the socket a newer instance set for new wraps", async () => {
  const { buildWrap, clearEnsureSocket, setEnsureSocket } = await import("./launch.js");
  const connection = { controllerUrl: "https://g", tokenFile: "/t", caFile: "" } as never;
  const wrapOf = () => buildWrap(connection, "w", { cwd: "/wt", envNames: [], pool: "standard" });
  setEnsureSocket("/home/.kubernetes-sandbox/ensure.sock", "ensure-old.sock");
  setEnsureSocket("/home/.kubernetes-sandbox/ensure.sock", "ensure-new.sock");
  clearEnsureSocket("ensure-old.sock");
  assert.ok(wrapOf().includes("--ensure-socket"), "the new instance's socket stays");
  clearEnsureSocket("ensure-new.sock");
  assert.ok(!wrapOf().includes("--ensure-socket"));
});

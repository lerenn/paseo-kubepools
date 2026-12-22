#!/usr/bin/env node
// Launch wrapper: runs "<command> [args...]" in a workspace through the KubePools Gateway.
// Paseo starts it as `workspace-exec.mjs <options> -- <command> [args...]`.
//
//   --url URL          Gateway HTTPS base URL
//   --token-file FILE  file holding the scoped Gateway token (never passed on the command line)
//   --ca-file FILE     CA certificate that signed the Gateway's certificate (optional)
//   --workspace ID     logical Paseo workspace ID
//   --pool ID       expected pool of the workspace
//   --privileged BOOL  expected privilege level of the workspace
//   --cwd DIR          working directory in the workspace
//   --env NAME         forward this local environment variable (repeatable)
//   --setup-state FILE wait for the workspace's daemon-side setup recorded in FILE before starting
//   --setup-timeout S  give up waiting for it after S seconds
//   --ensure-socket P  the plugin's socket: when the workspace is gone (a respawn without a launch hook),
//                      ask the plugin to start it again, with all its checks, and retry once
//   --wait-for-capacity BOOL  wait in the launcher before dispatching exec when Stack storage is full
//
//   --wait-for-handoff true  finish workspace provisioning through the plugin before issuing exec

// Only Node built-ins are used. A terminal on stdin/stdout gets a real TTY in the workspace, with window resizes.
import { readFileSync, renameSync, writeFileSync } from "node:fs";
import { connect } from "node:http2";
import { connect as connectSocket } from "node:net";

const REQUEST = { START: 0, STDIN: 1, RESIZE: 2, EOF: 3, SIGNAL: 4 };
const RESPONSE = { STDOUT: 1, STDERR: 2, EXIT: 3 };
// Mirrors internal/gateway/upstream.go: name the level the request is written in and check the echo.
const supportedWorkspaceApis = [2];
const workspaceApi = 2;
const fail = (message, code = 64) => {
  process.stderr.write(`KubePools: ${message}\n`);
  process.exit(code);
};

const options = { env: [] };
const args = process.argv.slice(2);
while (args.length) {
  const flag = args.shift();
  if (flag === "--") break;
  const value = args.shift();
  if (value === undefined) fail(`${flag} needs a value`);
  if (flag === "--url") options.url = value;
  else if (flag === "--connection-id") options.connectionId = value;
  else if (flag === "--token-file") options.tokenFile = value;
  else if (flag === "--ca-file") options.caFile = value;
  else if (flag === "--workspace") options.workspace = value;
  else if (flag === "--profile") fail("--profile was removed. Use --pool.");
  else if (flag === "--pool") {
    if (options.pool !== undefined && options.pool !== value) fail("Conflicting --pool values.");
    options.pool = value;
  }
  else if (flag === "--privileged") options.privileged = value;
  else if (flag === "--cwd") options.cwd = value;
  else if (flag === "--env") options.env.push(value);
  else if (flag === "--setup-state") options.setupState = value;
  else if (flag === "--setup-timeout") options.setupTimeout = Number(value);
  else if (flag === "--capacity-socket") options.capacitySocket = value;
  else if (flag === "--wait-for-capacity") options.waitForCapacity = value === "true";
  else if (flag === "--wait-for-handoff") options.waitForHandoff = value === "true";
  else if (flag === "--ensure-socket") options.ensureSocket = value;
  else fail(`unknown option ${flag}`);
}
const command = args;
if (!options.url || !options.tokenFile || !options.workspace || !options.cwd) fail("--url, --token-file, --workspace and --cwd are required");
if (!command.length) fail("no command given");

let url;
try { url = new URL(options.url); } catch { fail("invalid Gateway URL"); }
if (url.protocol !== "https:" || url.username || url.password || url.pathname !== "/" || url.search || url.hash) {
  fail("the Gateway URL must be an HTTPS origin");
}
let token;
try {
  token = readFileSync(options.tokenFile, "utf8").trim();
} catch {
  fail("could not read the token file");
}
if (!/^[A-Za-z0-9_-]{43,256}$/.test(token)) fail("invalid Gateway token");
let ca;
try {
  ca = options.caFile ? readFileSync(options.caFile) : undefined;
} catch {
  fail("could not read the CA file");
}

// The workspace's setup (such as `asdev worktree adopt`) runs on the daemon and can take minutes, longer
// than Paseo gives a launch hook. Wait for it here, outside that deadline, and say so.
if (options.setupState) {
  const started = Date.now();
  const limit = (Number.isFinite(options.setupTimeout) && options.setupTimeout > 0 ? options.setupTimeout : 600) * 1000;
  let said = 0;
  for (;;) {
    let record;
    try { record = JSON.parse(readFileSync(options.setupState, "utf8")); } catch { record = undefined; }
    if (record?.state === "done") break;
    if (record?.state === "failed") fail(record.provisioning ? "workspace provisioning failed; retry from KubePools → Workspaces"
      : "workspace setup failed; retry from KubePools → Workspaces", 1);
    const elapsed = Math.round((Date.now() - (Date.parse(record?.startedAt) || started)) / 1000);
    if (Date.now() - started >= limit) {
      const phase = record?.provisioning ? "workspace provisioning" : "workspace setup";
      fail(`${phase} is still running (${elapsed} s). When the workspace is ready, use the launch retry for your original message.`, 1);
    }
    if (Date.now() - said >= 15_000) {
      said = Date.now();
      process.stderr.write(`KubePools: ${record?.provisioning ? "workspace provisioning" : "workspace setup"} in progress (${elapsed} s)…\n`);
    }
    await new Promise((resolve) => setTimeout(resolve, 1000));
  }
  // From here a workspace process runs against the worktree: setup must never run there again
  // automatically, since its content is no longer only committed content.
  try {
    const record = JSON.parse(readFileSync(options.setupState, "utf8"));
    if (!record.touched) {
      writeFileSync(`${options.setupState}.${process.pid}`, JSON.stringify({ ...record, touched: true }), { mode: 0o600 });
      renameSync(`${options.setupState}.${process.pid}`, options.setupState);
    }
  } catch {}
}

const tty = Boolean(process.stdin.isTTY && process.stdout.isTTY);
const env = Object.create(null);
for (const name of [...options.env, ...(tty ? ["TERM"] : [])]) {
  if (/^[A-Za-z_][A-Za-z0-9_]*$/.test(name) && process.env[name] !== undefined) env[name] = process.env[name];
}

const frame = (type, payload = Buffer.alloc(0)) => {
  const header = Buffer.alloc(5);
  header[0] = type;
  header.writeUInt32BE(payload.length, 1);
  return Buffer.concat([header, payload]);
};
const json = (value) => Buffer.from(JSON.stringify(value));
const size = () => ({ cols: process.stdout.columns || 80, rows: process.stdout.rows || 24 });

const rolloutRetryHeader = "x-paseo-rollout-retry";
const rolloutRetryMs = 30_000;
class RolloutRefusal extends Error {}

async function verifyGateway(timeoutMs) {
  const candidate = connect(url.origin, { ca, rejectUnauthorized: true });
  candidate.on("error", () => {});
  try {
    // Verify the Gateway on the same TLS session that will carry the token.
    await new Promise((resolve, reject) => {
      const probe = candidate.request({ ":method": "GET", ":path": "/v1/gateway/healthz" });
      const timer = setTimeout(() => probe.destroy(new Error("Gateway verification timed out")), timeoutMs).unref();
      let headers;
      let body = "";
      probe.setEncoding("utf8");
      probe.on("response", (value) => { headers = value; });
      probe.on("data", (chunk) => {
        body += chunk;
        if (body.length > 1024) probe.destroy(new Error("Gateway verification response is too large"));
      });
      probe.once("error", reject);
      probe.once("close", () => {
        clearTimeout(timer);
        reject(new Error("Gateway verification response closed"));
      });
      probe.once("end", () => {
        let result;
        try { result = JSON.parse(body); } catch {}
        if (result?.type === "gateway") {
          if (headers?.[":status"] === 200 && result.ok === true) return resolve();
          if (headers?.[":status"] === 503 && headers[rolloutRetryHeader] === "1") {
            return reject(new RolloutRefusal("Gateway leadership is changing."));
          }
        }
        reject(new Error("Gateway verification failed"));
      });
      probe.end();
    });
    return candidate;
  } catch (error) {
    candidate.destroy();
    throw error;
  }
}

const wait = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
async function openGateway(deadline) {
  for (;;) {
    try {
      return await verifyGateway(Math.max(1, Math.min(10_000, deadline - performance.now())));
    } catch (error) {
      if (!(error instanceof RolloutRefusal) || performance.now() + 500 >= deadline) throw error;
      await wait(500);
    }
  }
}

// Answers that mean no usable pod serves the workspace: a respawned harness (Paseo reuses the wrap
// without running the launch hook) asks the plugin to start the workspace again, then retries once.
const restartable = (message) => /^(?:Sandbox|Workspace) is not ready\.|Launch again to restart/.test(message);
function ensureInstance(expectedRoute) {
  return new Promise((resolve, reject) => {
    const socket = connectSocket(expectedRoute ? options.capacitySocket : options.ensureSocket);
    let answer = "";
    const timer = setTimeout(() => socket.destroy(new Error("timed out")), 120_000).unref();
    socket.setEncoding("utf8");
    socket.on("connect", () => socket.write(JSON.stringify({ workspaceId: options.workspace, cwd: options.cwd, expectedRoute }) + "\n"));
    socket.on("data", (chunk) => { answer += chunk; });
    socket.on("error", (error) => { clearTimeout(timer); reject(error); });
    socket.on("end", () => {
      clearTimeout(timer);
      let result;
      try { result = JSON.parse(answer); } catch { return reject(new Error("the plugin gave no answer")); }
      if (expectedRoute && result?.capacityProtocol !== 1) {
        return reject(new Error("the plugin cannot verify a waiting launch route"));
      }
      if (result?.ok === true) resolve();
      else reject(Object.assign(new Error(result?.error || "the plugin could not start the workspace"), { retry: result?.retry === true }));
    });
  });
}

const capacityRoute = options.capacitySocket && options.connectionId && options.pool
  ? { connectionId: options.connectionId, url: options.url, profile: options.pool,
    ...(options.privileged === undefined ? {} : { privileged: options.privileged === "true" }) }
  : undefined;

async function waitForStackCapacity(stillWanted = () => true) {
  if (!capacityRoute) throw new Error("workspace launch route is unavailable");
  process.stderr.write("KubePools: waiting for Stack Docker state capacity…\n");
  while (stillWanted()) {
    try {
      await ensureInstance(capacityRoute);
      return;
    } catch (error) {
      if (!error.retry) throw error;
      // Closing the launcher stops polling. The controller does not persist
      // queue entries, but an in-flight allocation may still complete.
      await wait(5_000);
    }
  }
}

if (options.waitForCapacity) {
  try {
    await waitForStackCapacity();
  } catch (error) {
    fail(`could not start the waiting workspace: ${error.message}`, 125);
  }
}

if (options.waitForHandoff) {
  if (!options.ensureSocket) fail("workspace launch socket is unavailable", 125);
  process.stderr.write("KubePools: waiting for the controller handoff…\n");
  try {
    await ensureInstance();
  } catch (error) {
    fail(`could not finish the controller handoff: ${error.message}`, 125);
  }
}

let session;
try {
  session = await openGateway(performance.now() + rolloutRetryMs);
} catch (error) {
  if (error instanceof RolloutRefusal) fail(error.message, 125);
  fail("the HTTPS endpoint did not verify as a KubePools Gateway", 77);
}
let exited = false;
let buffer = Buffer.alloc(0);
let httpStatus = 0;
const errorBody = [];
let responseTimer;

function connectionError(message, error) {
  if (exited) return;
  process.stderr.write(`KubePools: ${message}${error?.code ? ` (${error.code})` : ""}\n`);
  leave(255);
}

function leave(code) {
  if (exited) return;
  exited = true;
  clearTimeout(responseTimer);
  process.stdin.pause();
  if (tty) process.stdin.setRawMode(false);
  const done = () => process.exit(code);
  process.stdout.write("", () => process.stderr.write("", () => { session?.destroy(); done(); }));
}

let stream;
let retried = false;
let rolloutDeadline;

function closeRefusedStream() {
  stream.removeAllListeners();
  stream.on("error", () => {});
  stream.close();
  stream = undefined;
  session.removeAllListeners("error");
  session.on("error", () => {});
  session.destroy();
  session = undefined;
}

async function reconnect(deadline) {
  session = await openGateway(deadline);
  if (exited) session.destroy();
  else startExec();
}

function startExec() {
  session.on("error", (error) => connectionError("could not reach the Gateway", error));
  stream = session.request({
    "x-paseo-sandbox-api": String(workspaceApi),
    ":method": "POST",
    ...(options.privileged === undefined ? {} : { "x-paseo-sandbox-privileged": options.privileged }),
    ...(options.pool ? { "x-paseo-sandbox-profile": options.pool } : {}),
    ":path": `/v1/gateway/sandboxes/${encodeURIComponent(options.workspace)}/exec`,
    authorization: `Bearer ${token}`,
    "content-type": "application/octet-stream",
  });
  const attempt = stream;
  stream.on("error", (error) => connectionError("connection to the Gateway failed", error));
  stream.once("close", () => {
    if (stream === attempt && !exited) connectionError("the Gateway closed the stream early");
  });
  stream.write(frame(REQUEST.START, json({ command, cwd: options.cwd, env, tty, ...(tty ? size() : {}) })));
  httpStatus = 0;
  errorBody.length = 0;
  buffer = Buffer.alloc(0);
  let rolloutRefusal = false;
  clearTimeout(responseTimer);
  responseTimer = setTimeout(() => connectionError("timed out waiting for the Gateway"),
    rolloutDeadline ? Math.max(1, rolloutDeadline - performance.now()) : 45_000).unref();

  stream.on("response", (headers) => {
    clearTimeout(responseTimer);
    const served = headers["x-paseo-sandbox-api"];
    if (served !== undefined && !(/^[1-9][0-9]{0,3}$/.test(served) && supportedWorkspaceApis.includes(Number(served)))) {
      process.stderr.write(`KubePools: the Gateway speaks workspace API ${served}, but this plugin supports ` +
        `${supportedWorkspaceApis.join(", ")}. Install the plugin release that matches the Gateway.\n`);
      stream.close();
      return leave(125);
    }
    httpStatus = headers[":status"];
    rolloutRefusal = httpStatus === 503 && headers[rolloutRetryHeader] === "1";
    if (httpStatus === 200) {
      if (tty) process.stdin.setRawMode(true);
      process.stdin.resume();
    }
  });
  stream.on("data", (chunk) => {
    if (httpStatus !== 200) return void errorBody.push(chunk);
    buffer = Buffer.concat([buffer, chunk]);
    while (buffer.length >= 5) {
      const length = buffer.readUInt32BE(1);
      if (buffer.length < 5 + length) return;
      const type = buffer[0];
      const payload = buffer.subarray(5, 5 + length);
      buffer = buffer.subarray(5 + length);
      if (type === RESPONSE.STDOUT || type === RESPONSE.STDERR) {
        const output = type === RESPONSE.STDOUT ? process.stdout : process.stderr;
        if (!output.write(payload)) {
          stream.pause();
          output.once("drain", () => stream?.resume());
        }
      } else if (type === RESPONSE.EXIT) return leave(payload[0] ?? 255);
    }
  });
  stream.on("end", () => {
    if (exited) return;
    if (httpStatus !== 200) {
      let message = `the Gateway answered ${httpStatus || "nothing"}`;
      try { message = JSON.parse(Buffer.concat(errorBody).toString()).error || message; } catch {}
      if (rolloutRefusal) {
        rolloutDeadline ??= performance.now() + rolloutRetryMs;
        if (performance.now() + 500 < rolloutDeadline) {
          closeRefusedStream();
          void wait(500).then(() => !exited && reconnect(rolloutDeadline)).catch((error) => {
            process.stderr.write(`KubePools: ${error.message}\n`);
            leave(125);
          });
          return;
        }
      }
      message = message.replace(/^Sandbox is not ready\./, "Workspace is not ready.");
      if (httpStatus === 409 && restartable(message) && options.ensureSocket && !retried) {
        retried = true;
        process.stderr.write(`KubePools: ${message} Starting the workspace again…\n`);
        closeRefusedStream();
        void ensureInstance(capacityRoute).catch((error) => {
          if (!error.retry || !capacityRoute) throw error;
          return waitForStackCapacity(() => !exited);
        }).then(() => !exited && reconnect(performance.now() + rolloutRetryMs)).catch((error) => {
          process.stderr.write(`KubePools: could not start the workspace again: ${error.message}\n`);
          leave(125);
        });
        return;
      }
      process.stderr.write(`KubePools: ${message}\n`);
      return leave(httpStatus === 401 || httpStatus === 403 ? 77 : 125);
    }
    process.stderr.write("KubePools: the Gateway ended the stream early\n");
    leave(255);
  });
}

startExec();

// Input: a terminal is raw (every key goes to the workspace, including ^C); otherwise plain pipes.
process.stdin.on("data", (chunk) => {
  for (let offset = 0; offset < chunk.length; offset += 65536) {
    if (!stream.write(frame(REQUEST.STDIN, chunk.subarray(offset, offset + 65536)))) {
      process.stdin.pause();
      stream.once("drain", () => process.stdin.resume());
    }
  }
});
process.stdin.pause();
process.stdin.on("end", () => { if (!exited) stream?.write(frame(REQUEST.EOF)); });
process.stdin.on("error", () => {});
if (tty) process.stdout.on("resize", () => stream?.write(frame(REQUEST.RESIZE, json(size()))));

// Stop signals reach the workspace process; if it does not end, leave with the conventional status.
for (const [signal, number] of [["SIGTERM", 15], ["SIGINT", 2], ["SIGHUP", 1]]) {
  process.on(signal, () => {
    if (stream && !stream.writableEnded) stream.write(frame(REQUEST.SIGNAL, json({ signal: signal.slice(3) })));
    setTimeout(() => { stream?.close(); leave(128 + number); }, 3000).unref();
  });
}

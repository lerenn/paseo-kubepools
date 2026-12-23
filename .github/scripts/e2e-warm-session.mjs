// End-to-end test of the warm pod lifecycle with workspace session persistence, on a disposable
// single-node kind cluster. For the Standard and the Docker backend it:
//   1. publishes one reserved checkout and waits for its warm pod,
//   2. launches a workspace on that checkout and checks it claims the same Ready pod (same UID),
//   3. writes Claude and Codex session files through the controller's exec path,
//   4. checks the pool replenishes with a new reservation while the assigned pod stays untouched,
//   5. replaces the workspace pod (stop, finalizer-fenced retirement, relaunch cold),
//   6. checks the same Claude and Codex session IDs are back at the harness paths, and that the
//      replenished warm pod's private slot holds nothing from the workspace.
// The repository and its linked worktrees are real Git metadata, laid out as the plugin prepares and
// parks them, and every workspace is checked to be unable to write the Git paths that would run code as
// the daemon, while commit, fetch and gc keep working.
// E2E_FIXTURE_PREFIX isolates namespaces and shared paths when reusing a disposable kind cluster.
// Usage: node e2e-warm-session.mjs <kubeconfig> <kind node container> <controller image>
// Harness binaries are not run (no provider credentials in CI); the test exercises the exact
// directories Claude (~/.claude/projects/<project>/<id>.jsonl) and Codex
// (~/.codex/sessions/YYYY/MM/DD/rollout-*-<id>.jsonl) resume from.
import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { createHash, randomBytes } from "node:crypto";
import { cpSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { once } from "node:events";
import { connect } from "node:http2";
import { acknowledgedWriter, api2, assertOwner, bounded, checkParking, checkProfile, closeChildren,
  commandOptions, drainListener, jsonCall, listen, parseReply, profileConnection, stopOnce, verifiedWrite } from "./e2e-guards.mjs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { fileURLToPath } from "node:url";
import { mappedWorkspace, workspaceName } from "./workspace-fixtures.mjs";

const [kubeconfig, node, controllerImage] = process.argv.slice(2);
const upgradedVersion = "999.0.0";
if (!kubeconfig || !node || !controllerImage) throw new Error("Usage: e2e-warm-session.mjs <kubeconfig> <kind node> <controller image>");
const runtime = process.env.CONTAINER_RUNTIME ?? "docker";
const fixturePrefix = process.env.E2E_FIXTURE_PREFIX ?? "";
assert.match(fixturePrefix, /^(?:[a-z][a-z0-9-]{0,18}[a-z0-9]|[a-z])?$/);
const namespaceFor = (role) => fixturePrefix ? `${fixturePrefix}-${role}` : role;
const backendService = (namespace) => `${fixturePrefix ? namespace.slice(fixturePrefix.length + 1) : namespace}-pool-controller`;
const fixtureStorage = fixturePrefix ? `/e2e/${fixturePrefix}` : "/e2e";
const chart = fileURLToPath(new URL("../../charts/paseo-kubepools", import.meta.url));
// Debian with Git, ssh and bash, and a paseo user (UID 1000, home /home/paseo) as workspace images have,
// since ssh finds ~/.ssh through the user's passwd entry: .github/e2e/workspace.Dockerfile.
const workspaceImage = process.env.E2E_WORKSPACE_IMAGE ?? "paseo-e2e-workspace:1";
const dockerImage = process.env.E2E_DOCKER_IMAGE ?? "docker:28.5.2-dind";
const home = "/tmp/paseo-home";
const worktrees = "/home/paseo/.paseo/worktrees";
const gitDir = "/home/paseo/src/repo/.git";
const work = mkdtempSync(join(tmpdir(), "warm-session-e2e-"));
const gatewayIdentity = "gateway.warm-session.test";
const backends = new Map();
const peers = new Map();
const children = [];

function run(command, args, { input, allowFailure = false } = {}) {
  const result = spawnSync(command, args, { input, encoding: "utf8", ...commandOptions(600_000) });
  if (result.error) throw result.error;
  if (!allowFailure) assert.equal(result.status, 0, `${command} ${args.join(" ")}\n${result.stderr}`);
  return result;
}
const kubectl = (...args) => run("kubectl", ["--kubeconfig", kubeconfig, ...args]).stdout;
const onNode = (script) => run(runtime, ["exec", node, "sh", "-c", script]);
const apply = (object) => run("kubectl", ["--kubeconfig", kubeconfig, "apply", "-f", "-"], { input: JSON.stringify(object) });

async function eventually(what, check, timeoutMs = 300_000) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    let last;
    try {
      const value = await check();
      if (value) return value;
    } catch (error) {
      if (error.writeFailed || error.invalidObservation) throw error;
      last = error;
    }
    if (Date.now() > deadline) throw new Error(`Timed out waiting for ${what}${last ? `: ${last.message}` : ""}`);
    await delay(1000);
  }
}

function pods(namespace, selector) {
  return JSON.parse(kubectl("-n", namespace, "get", "pods", "-l", selector, "-o", "json")).items;
}
const ready = (pod) => !pod.metadata.deletionTimestamp &&
  pod.status?.conditions?.some(({ type, status }) => type === "Ready" && status === "True");

function certificates(namespace, service) {
  const dir = join(work, namespace);
  run("mkdir", ["-p", dir]);
  const ssl = (...args) => run("openssl", args, {});
  ssl("req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-days", "2",
    "-subj", "/CN=e2e-ca", "-keyout", join(dir, "ca.key"), "-out", join(dir, "ca.crt"));
  writeFileSync(join(dir, "ext"), `subjectAltName=DNS:${service},DNS:${service}.${namespace}.svc,DNS:localhost\n`);
  ssl("req", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-subj", `/CN=${service}`,
    "-keyout", join(dir, "tls.key"), "-out", join(dir, "tls.csr"));
  ssl("x509", "-req", "-in", join(dir, "tls.csr"), "-CA", join(dir, "ca.crt"), "-CAkey", join(dir, "ca.key"),
    "-CAcreateserial", "-days", "2", "-extfile", join(dir, "ext"), "-out", join(dir, "tls.crt"));
  kubectl("-n", namespace, "create", "secret", "tls", "serving", "--cert", join(dir, "tls.crt"), "--key", join(dir, "tls.key"));
  kubectl("-n", namespace, "create", "secret", "generic", "client-ca", "--from-file", `ca.crt=${join(dir, "ca.crt")}`);

  // Exercise the controller as its trusted Gateway peer, including during a
  // drain when the test must address a particular leader via port-forward.
  writeFileSync(join(dir, "ext"), `subjectAltName=DNS:${gatewayIdentity}\nextendedKeyUsage=clientAuth\n`);
  ssl("req", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-subj", `/CN=${gatewayIdentity}`,
    "-keyout", join(dir, "client.key"), "-out", join(dir, "client.csr"));
  ssl("x509", "-req", "-in", join(dir, "client.csr"), "-CA", join(dir, "ca.crt"), "-CAkey", join(dir, "ca.key"),
    "-CAcreateserial", "-days", "2", "-extfile", join(dir, "ext"), "-out", join(dir, "client.crt"));
  return { ca: readFileSync(join(dir, "ca.crt")), servername: `${service}.${namespace}.svc`,
    cert: readFileSync(join(dir, "client.crt")), key: readFileSync(join(dir, "client.key")) };
}

// A stand-in for the daemon's private /mcp/agents route: HTTPS with its own CA, answering 401 without
// credentials, as Paseo does, and echoing the credentials otherwise. Every workspace relays to it.
const mcp = { namespace: namespaceFor("mcp"), service: "mcp-mock" };
function mcpUpstream() {
  const dir = join(work, "mcp");
  run("mkdir", ["-p", dir]);
  const ssl = (...args) => run("openssl", args, {});
  const host = `${mcp.service}.${mcp.namespace}.svc`;
  ssl("req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-days", "2",
    "-subj", "/CN=mcp-ca", "-keyout", join(dir, "ca.key"), "-out", join(dir, "ca.crt"));
  writeFileSync(join(dir, "ext"), `subjectAltName=DNS:${host}\n`);
  ssl("req", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-subj", `/CN=${host}`,
    "-keyout", join(dir, "tls.key"), "-out", join(dir, "tls.csr"));
  ssl("x509", "-req", "-in", join(dir, "tls.csr"), "-CA", join(dir, "ca.crt"), "-CAkey", join(dir, "ca.key"),
    "-CAcreateserial", "-days", "2", "-extfile", join(dir, "ext"), "-out", join(dir, "tls.crt"));
  kubectl("create", "namespace", mcp.namespace);
  kubectl("-n", mcp.namespace, "create", "secret", "tls", "mcp-mock", "--cert", join(dir, "tls.crt"), "--key", join(dir, "tls.key"));
  const server = `const fs = require("fs");
    require("https").createServer({ key: fs.readFileSync("/tls/tls.key"), cert: fs.readFileSync("/tls/tls.crt") }, (req, res) => {
      if (req.url.split("?")[0] !== "/mcp/agents") { res.writeHead(404); return res.end(); }
      if (!req.headers.authorization) { res.writeHead(401); return res.end("unauthenticated"); }
      res.writeHead(200, { "content-type": "text/plain" }); res.end("mcp-ok " + req.headers.authorization);
    }).listen(8443);`;
  apply({ apiVersion: "apps/v1", kind: "Deployment", metadata: { name: mcp.service, namespace: mcp.namespace },
    spec: { selector: { matchLabels: { app: mcp.service } }, template: { metadata: { labels: { app: mcp.service } }, spec: {
      containers: [{ name: "mcp", image: process.env.E2E_FIXTURE_IMAGE ?? "node:22-bookworm-slim", imagePullPolicy: "IfNotPresent", command: ["node", "-e", server],
        ports: [{ containerPort: 8443 }], volumeMounts: [{ name: "tls", mountPath: "/tls", readOnly: true }] }],
      volumes: [{ name: "tls", secret: { secretName: "mcp-mock" } }] } } } });
  apply({ apiVersion: "v1", kind: "Service", metadata: { name: mcp.service, namespace: mcp.namespace },
    spec: { selector: { app: mcp.service }, ports: [{ port: 8443, targetPort: 8443 }] } });
  kubectl("-n", mcp.namespace, "rollout", "status", `deployment/${mcp.service}`, "--timeout=180s");
  return { upstreamURL: `https://${host}:8443/mcp/agents`, ca: join(dir, "ca.crt") };
}

function storage(namespace) {
  onNode(`set -e
    mkdir -p ${fixtureStorage}/${namespace}/sessions/data ${fixtureStorage}/data/worktrees/abcd1234 ${fixtureStorage}/data/src
    # Only data/ is initialized; the claim root is world-writable, as Longhorn's share manager leaves it.
    chmod 0777 ${fixtureStorage}/${namespace}/sessions
    chown 10001:1000 ${fixtureStorage}/${namespace}/sessions/data && chmod 2700 ${fixtureStorage}/${namespace}/sessions/data
    chown 1000:1000 ${fixtureStorage}/data ${fixtureStorage}/data/src ${fixtureStorage}/data/worktrees ${fixtureStorage}/data/worktrees/abcd1234`);
  // Separate claims, as in real installations: a pod cannot mount one claim as two volumes.
  for (const [name, path] of [["sessions", `${fixtureStorage}/${namespace}/sessions`], ["worktrees", `${fixtureStorage}/data`], ["repositories", `${fixtureStorage}/data`],
    ["home", `${fixtureStorage}/home`]]) {
    apply({
      apiVersion: "v1", kind: "PersistentVolume", metadata: { name: `e2e-${namespace}-${name}` },
      spec: {
        capacity: { storage: "1Gi" }, accessModes: ["ReadWriteMany"], storageClassName: "",
        persistentVolumeReclaimPolicy: "Retain", hostPath: { path, type: "Directory" },
        claimRef: { namespace, name },
      },
    });
    apply({
      apiVersion: "v1", kind: "PersistentVolumeClaim", metadata: { name, namespace },
      spec: { accessModes: ["ReadWriteMany"], storageClassName: "", volumeName: `e2e-${namespace}-${name}`,
        resources: { requests: { storage: "1Gi" } } },
    });
  }
}

async function install(id, port) {
  const namespace = namespaceFor(id);
  const service = `${id}-pool-controller`;
  kubectl("create", "namespace", namespace);
  if (id === "docker") kubectl("label", "namespace", namespace, "pod-security.kubernetes.io/enforce=privileged");
  storage(namespace);
  backends.set(namespace, { id, tls: certificates(namespace, service) });
  kubectl("-n", namespace, "create", "secret", "generic", "mcp-ca", "--from-file", `ca.crt=${relay.ca}`);
  const security = { runAsNonRoot: true, runAsUser: 1000, runAsGroup: 1000 };
  const values = {
    installation: { role: "backend" },
    namespace: { create: false },
    image: controllerImage,
    controller: {
      image: workspaceImage,
      tlsSecretName: "serving",
      gatewayClientCASecretName: "client-ca",
      sessionStorage: { claimName: "sessions", accessMode: "ReadWriteMany", claudeConfigDir: `${home}/.claude`, codexConfigDir: `${home}/.codex` },
      // Pool-wide settings, shared by both backends; each pool adds only what differs.
      poolDefaults: {
        mcpRelay: { upstreamURL: relay.upstreamURL, caSecretName: "mcp-ca" },
        worktree: { claimName: "worktrees", basePath: worktrees, subPath: "worktrees", pathDepth: 2 },
        repository: { claimName: "repositories", basePath: "/home/paseo/src", subPath: "src" },
        warmPoolCount: 1,
        idleMinutes: 0,
        container: { securityContext: security },
        // The daemon's home, with its SSH keys (poolDefaults.ssh is on by default; these hosts go over SSH).
        sharedHome: { claimName: "home", mounts: [{ subPath: ".e2e-marker", mountPath: "/home/paseo/.e2e-marker", access: "ro" }] },
        ssh: { hosts: [sshServer.host, sshServer.alias] },
      },
      pool: {
        id,
        description: `E2E ${id} workspace`,
        // A limit the crash-recovery step can exceed.
        container: { resources: { limits: { memory: "256Mi" } } },
        ...(id === "docker" && {
          docker: { enabled: true, image: dockerImage, socketGroup: 1000 },
          podSpec: { securityContext: { supplementalGroups: [1000] } },
        }),
      },
      principals: { e2e: { gatewayIdentity, pools: [id] } },
    },
  };
  run("helm", ["--kubeconfig", kubeconfig, "install", id, chart, "-n", namespace, "-f", "-"], { input: JSON.stringify(values) });
  kubectl("-n", namespace, "rollout", "status", `deployment/${service}`, "--timeout=300s");
  await forward(namespace, port);
}

// A port-forward follows one controller pod; start a new one after a controller restart.
const forwards = new Map();
async function forward(namespace, port, podName, remotePort = podName ? 8443 : 443, backend = namespace, drain) {
  assert.ok(backends.has(backend));
  const previous = forwards.get(port);
  if (previous && !previous.closed) {
    const closed = once(previous.child, "close", { signal: AbortSignal.timeout(10_000) });
    previous.child.kill();
    await closed;
  }
  drain?.signal.throwIfAborted();
  const target = podName ? `pod/${podName}` : `service/${backendService(namespace)}`;
  const child = spawn("kubectl", ["--kubeconfig", kubeconfig, "-n", namespace, "port-forward",
    "--address", "127.0.0.1", target, `:${remotePort}`], { stdio: ["ignore", "pipe", "inherit"] });
  children.push(child);
  if (drain) drain.forward = child;
  const listener = await listen(child, target, drain);
  forwards.set(port, listener);
  peers.set(port, backends.get(backend));
  if (drain) {
    checkProfile(peers.get(port).id, await call(port, "GET", "/v1/profiles"));
  } else {
    await eventually("the controller port-forward", () => call(port, "GET", "/v1/profiles").then(() => true), 120_000);
  }
  assertOwner(forwards, port, listener);
}

// Forward through a fixture Pod that stays alive during the controller rollout. A Kubernetes
// port-forward attached directly to the terminating controller may disappear before its TCP listener.
async function forwardDrainingController(pod, port) {
  const fixture = pods(mcp.namespace, `app=${mcp.service}`).find(ready);
  assert.ok(fixture && pod.status?.podIP);
  const proxy = `const net = require("node:net");
    const server = net.createServer((client) => {
      const upstream = net.connect(8443, ${JSON.stringify(pod.status.podIP)});
      upstream.on("error", () => client.destroy());
      client.on("error", () => upstream.destroy());
      client.pipe(upstream).pipe(client);
    });
    process.stdin.resume();
    process.stdin.on("end", () => process.exit(0));
    server.listen(${port}, "127.0.0.1", () => {
      const { address, port } = server.address();
      console.log("Listening on " + address + ":" + port);
    });`;
  const child = spawn("kubectl", ["--kubeconfig", kubeconfig, "-n", mcp.namespace, "exec", "-i", fixture.metadata.name,
    "--", "node", "-e", proxy], { stdio: ["pipe", "pipe", "inherit"] });
  children.push(child);
  let drain;
  const stop = () => {
    drain?.forward?.kill();
    child.stdin.end();
  };
  try {
    drain = await drainListener(child, port);
    await forward(mcp.namespace, port, fixture.metadata.name, port, pod.metadata.namespace, drain);
    return stop;
  } catch (error) {
    stop();
    throw error;
  }
}

function controllerRequest(id, method, path, body) {
  const headers = { "x-paseo-backend-principal": "e2e", "x-paseo-sandbox-api": "2" };
  const instance = /^\/v1\/sandboxes\/([^/]+)(\/exec)?$/.exec(path);
  if (instance) {
    const [, workspace, suffix = ""] = instance;
    const target = mappedWorkspace("e2e", workspace, id);
    path = `/v1/sandboxes/${target}${suffix}`;
    headers["x-paseo-lifecycle-workspace"] = createHash("sha256").update(workspace).digest("hex");
    if (method === "PUT" && !suffix) {
      // Only a mapped launch carries the target, never a warm inventory PUT.
      assert.equal(body.profile, id);
      assert.equal(body.privileged, id === "docker");
      headers["x-paseo-parking-target"] = target;
      const { launchId, ...launch } = body;
      if (launchId) headers["x-paseo-lifecycle-launch"] = launchId;
      body = launch;
    }
  }
  if (path.endsWith("/exec") || path === "/v1/parking/status") {
    headers["x-paseo-sandbox-profile"] = id;
    headers["x-paseo-sandbox-privileged"] = String(id === "docker");
  }
  return { path, headers, body };
}

async function call(port, method, route, input, beforeWrite) {
  const peer = peers.get(port);
  const { id, tls } = peer;
  const listener = forwards.get(port);
  const { path, headers, body } = controllerRequest(id, method, route, input);
  const options = {
    host: "127.0.0.1", port: listener.port, method, path, ...tls, agent: false, timeout: 20_000,
    headers: { ...headers, ...(body && { "content-type": "application/json" }) },
  };
  if (method === "GET") {
    assertOwner(forwards, port, listener);
    if (listener.drain) options.signal = AbortSignal.any([listener.drain.signal, AbortSignal.timeout(20_000)]);
    return jsonCall(options, body);
  }
  if (route === "/v1/parking/status") {
    try {
      assertOwner(forwards, port, listener);
      const status = await jsonCall(options, body);
      checkParking(status);
      assert.equal(status.workspaceId, body.workspaceId);
      assert.equal(status.state, "running");
      return status;
    } catch (error) {
      error.invalidObservation = true;
      throw error;
    }
  }
  let phase = "profiles";
  try {
    assertOwner(forwards, port, listener);
    if (id !== "docker" && route !== "/v1/warm-pool") {
      phase = "dispatch";
      return await jsonCall(options, body);
    }
    const result = await verifiedWrite(id, options, body, () => {
      phase = "target";
      beforeWrite?.();
      assertOwner(forwards, port, listener);
      phase = "dispatch";
    }, controllerRequest(id, "GET", "/v1/profiles").headers);
    // All forwards for one backend share the same writer pins. A pending
    // acknowledgement already identifies the pod. Only a confirmed Stop
    // permits a fresh UID on the next launch.
    if (route.startsWith("/v1/sandboxes/")) {
      const writers = peer.writers ??= new Map();
      if (method === "PUT") {
        const uid = result.sandbox.podUid;
        if (writers.has(route)) assert.equal(uid, writers.get(route), "Docker launch changed writer");
        writers.set(route, uid);
      } else if (method === "DELETE") {
        writers.delete(route);
      }
    }
    return result;
  } catch (error) {
    // Propagate the original refusal and never let eventually replay an
    // uncertain write. A probe rejection is not a launch refusal.
    if (error.beforeWrite) phase = "profiles";
    if (phase !== "dispatch" || error instanceof DOMException) error = new Error(error.message, { cause: error });
    error.message = `${id === "docker" ? "Docker" : "Standard"} ${method} ${route} (${phase}, ${listener.target}, pid ${listener.child.pid}): ${error.message}`;
    error.writeFailed = true;
    error.beforeWrite = phase !== "dispatch";
    throw error;
  }
}

// Stop resolves the current writer by name. Never send a second DELETE after
// losing the response. Observe the original identity through Kubernetes only.
async function stopWriter(id, port, workspace, original) {
  const route = `/v1/sandboxes/${workspace}`;
  if (id !== "docker") return call(port, "DELETE", route);
  acknowledgedWriter(peers.get(port), workspace, original);
  const namespace = namespaceFor(id);
  const key = workspaceName("e2e", mappedWorkspace("e2e", workspace, id), backendService(namespace));
  const { name } = original.metadata;
  const inspect = () => {
    const raw = kubectl("-n", namespace, "get", "pod", name, "--ignore-not-found", "-o", "json");
    return raw.trim() ? JSON.parse(raw) : null;
  };
  const inode = () => run(runtime, ["exec", node, "stat", "-c", "%d:%i",
    `${fixtureStorage}/${namespace}/sessions/data/slots/${name}/${key}`]).stdout.trim();
  await stopOnce(original, key, inspect, inode, (check) => call(port, "DELETE", route, undefined, check));
}

// One command through the controller's HTTP/2 exec path, which activates the session slot.
async function exec(port, workspace, cwd, script, env = {}, { onStdout } = {}) {
  const { id, tls } = peers.get(port);
  const listener = forwards.get(port);
  assertOwner(forwards, port, listener);
  const profile = id === "docker" || listener.drain ? profileConnection(listener.port, tls) : undefined;
  const session = connect(`https://127.0.0.1:${listener.port}`,
    profile ? { ...tls, createConnection: profile.createConnection } : tls);
  const failed = new Promise((_, reject) => {
    session.on("error", reject);
    session.once("close", () => reject(new Error("exec connection closed")));
  });
  let phase = "profiles";
  const deadline = setTimeout(() => session.destroy(new Error("exec timed out")), 120_000);
  const signal = listener.drain?.signal;
  const abort = () => session.destroy(signal.reason);
  signal?.addEventListener("abort", abort, { once: true });
  try {
    // Both backends must verify the held exec on its actual HTTP/2 session.
    if (profile) {
      const probe = session.request({ ":method": "GET", ":path": "/v1/profiles",
        ...controllerRequest(id, "GET", "/v1/profiles").headers });
      const [response] = await Promise.race([
        once(probe, "response"), failed,
        once(probe, "close").then(() => { throw new Error("exec probe closed without a response"); }),
      ]);
      assert.equal(response[":status"], 200);
      assert.equal(response["x-paseo-sandbox-api"], "2");
      api2(response);
      const chunks = [];
      for await (const chunk of probe) chunks.push(chunk);
      assert.ok(!probe.aborted && !probe.rstCode, "exec probe interrupted");
      profile.verify(probe.id);
      checkProfile(id, parseReply(Buffer.concat(chunks)));
      assertOwner(forwards, port, listener);
      assert.ok(!session.closed && !session.destroyed, "exec probe connection closed");
    }
    phase = "dispatch";
    return await Promise.race([runExec(session, id, workspace, cwd, script, env, onStdout), failed]);
  } catch (error) {
    error.writeFailed = true;
    error.message = `${id} exec ${workspace} (${phase}, ${listener.target}, pid ${listener.child.pid}): ${error.message}`;
    throw error;
  } finally {
    signal?.removeEventListener("abort", abort);
    clearTimeout(deadline);
    session.destroy();
    profile?.close();
  }
}

function runExec(session, id, workspace, cwd, script, env, onStdout) {
  return new Promise((resolve, reject) => {
    const { path, headers } = controllerRequest(id, "POST", `/v1/sandboxes/${workspace}/exec`);
    const stream = session.request({
      ":method": "POST", ":path": path, ...headers, "content-type": "application/octet-stream",
    });
    stream.on("error", reject);
    const frame = (type, payload = Buffer.alloc(0)) => {
      const header = Buffer.alloc(5);
      header[0] = type;
      header.writeUInt32BE(payload.length, 1);
      return Buffer.concat([header, payload]);
    };
    stream.write(frame(0, Buffer.from(JSON.stringify({
      command: ["sh", "-c", script], cwd, env: { HOME: home, ...env }, tty: false,
    }))));
    stream.end(frame(3));
    let buffer = Buffer.alloc(0);
    let status = 0;
    const output = { stdout: "", stderr: "" };
    // A buffered connection can deliver headers and exit bytes together.
    // Decode only after the response status and API version are verified.
    stream.pause();
    stream.on("response", (headers) => {
      try { api2(headers); } catch (error) { reject(error); return; }
      status = headers[":status"];
      stream.resume();
    });
    stream.on("data", (chunk) => {
      buffer = Buffer.concat([buffer, chunk]);
      if (status !== 200) return;
      while (buffer.length >= 5) {
        const length = buffer.readUInt32BE(1);
        if (buffer.length < 5 + length) return;
        const [type] = buffer;
        const payload = buffer.subarray(5, 5 + length);
        buffer = buffer.subarray(5 + length);
        if (type === 1) {
          output.stdout += payload;
          onStdout?.(output.stdout);
        }
        if (type === 2) output.stderr += payload;
        if (type === 3) {
          session.close();
          return resolve({ code: payload[0], ...output });
        }
      }
    });
    stream.on("end", () => {
      session.close();
      reject(new Error(`exec ended without exit (HTTP ${status}): ${buffer.toString()}`));
    });
  });
}

async function scenario(id, port) {
  const stops = [];
  let refreshError;
  try {
    await steps(id, port, stops);
  } finally {
    for (const stop of stops) refreshError = await stop();
  }
  if (refreshError) throw refreshError;
}

// Real Git metadata at the paths the daemon and the workspaces share, made as UID 1000 by a helper pod
// that mounts the storage where the daemon would.
const gitHelper = { namespace: namespaceFor("e2e-git"), name: "git" };
const git = (script) => run("kubectl", ["--kubeconfig", kubeconfig, "-n", gitHelper.namespace, "exec", gitHelper.name, "--",
  "sh", "-c", `set -e; cd ${gitDir.slice(0, -5)} 2>/dev/null || true; ${script}`]).stdout.trim();
async function gitFixture() {
  onNode(`mkdir -p ${fixtureStorage}/data/src ${fixtureStorage}/data/worktrees/abcd1234 && chown 1000:1000 ${fixtureStorage}/data ${fixtureStorage}/data/src ${fixtureStorage}/data/worktrees ${fixtureStorage}/data/worktrees/abcd1234`);
  kubectl("create", "namespace", gitHelper.namespace);
  apply({
    apiVersion: "v1", kind: "Pod", metadata: { name: gitHelper.name, namespace: gitHelper.namespace },
    spec: {
      securityContext: { runAsUser: 1000, runAsGroup: 1000 },
      containers: [{ name: "git", image: workspaceImage, command: ["sleep", "infinity"], env: [{ name: "HOME", value: "/tmp" }],
        volumeMounts: [{ name: "src", mountPath: "/home/paseo/src" }, { name: "worktrees", mountPath: worktrees }] }],
      volumes: [{ name: "src", hostPath: { path: `${fixtureStorage}/data/src`, type: "Directory" } },
        { name: "worktrees", hostPath: { path: `${fixtureStorage}/data/worktrees`, type: "Directory" } }],
    },
  });
  kubectl("-n", gitHelper.namespace, "wait", "--for=condition=Ready", `pod/${gitHelper.name}`, "--timeout=300s");
  git(`git config --global user.email e2e@example.invalid && git config --global user.name e2e
    git init -q -b main ${gitDir.slice(0, -5)} && cd ${gitDir.slice(0, -5)}
    # The source checkout ($PASEO_SOURCE_CHECKOUT_PATH) with a project setup script, as in paseo.json.
    mkdir .paseo
    printf '%s\\n' 'set -eu' 'cat "$PASEO_SOURCE_CHECKOUT_PATH/marker"' \\
      'if touch "$PASEO_SOURCE_CHECKOUT_PATH/written" 2>/dev/null; then echo source-writable; else echo source-read-only; fi' \\
      'if touch "$PASEO_SOURCE_CHECKOUT_PATH/.git/written" 2>/dev/null; then echo git-writable; else echo git-read-only; fi' \\
      'cd "$PASEO_WORKTREE_PATH" && cat README' > .paseo/setup.sh
    echo source-checkout > marker
    printf 'README\\n' > .gitignore
    git add -A && git commit -qm init
    # A remote the workspace can fetch from, inside the read-only source checkout.
    git clone -q --bare . .remote.git && echo .remote.git >> .git/info/exclude
    git remote add origin ${gitDir.slice(0, -5)}/.remote.git && git fetch -q origin
    # What the plugin creates before a launch, so the kubelet never creates them as root.
    mkdir -p .git/hooks .git/info .git/modules .git/worktrees .git/paseo-sandbox-reserved .git/refs/replace`);
}
// A prepared checkout, parked the way the plugin reserves it; unpark() is the plugin's claim.
function preparedCheckout(name) {
  git(`git worktree add -q --detach ${worktrees}/abcd1234/${name}
    echo ${name} > ${worktrees}/abcd1234/${name}/README
    mv .git/worktrees/${name} .git/paseo-sandbox-reserved/${name}`);
  return { id: name, root: `${worktrees}/abcd1234/${name}`, gitDir };
}
const unpark = (name) => git(`mv .git/paseo-sandbox-reserved/${name} .git/worktrees/${name}`);

// From inside the workspace: the Git directory is read-only except objects, refs, logs and the
// workspace's own admin directory, other worktrees' metadata never reaches the daemon's disk, and
// ordinary Git work (commit, fetch, branch, status) still succeeds.
async function gitChecks(id, port, root, name) {
  const writes = [
    `${gitDir}/config`, `${gitDir}/hooks/post-checkout`, `${gitDir}/info/attributes`, `${gitDir}/modules/x`,
    `${gitDir}/commondir`, `${gitDir}/HEAD`, `${gitDir}/packed-refs`, `${gitDir}/paseo-sandbox-reserved/other`,
    `${gitDir}/worktrees/${name}/commondir`, `${gitDir}/worktrees/${name}/gitdir`, `${root}/.git`,
    // Replace refs would swap the objects the daemon's Git reads.
    `${gitDir}/refs/replace/${"0".repeat(40)}`,
  ];
  const planted = `planted-${randomBytes(4).toString("hex")}`;
  const result = await exec(port, "ws", root, `set -u
    for path in ${writes.join(" ")}; do
      if (printf '' >> "$path") 2>/dev/null || touch "$path" 2>/dev/null; then echo "writable $path"; fi
    done
    mv ${gitDir} ${gitDir}.moved 2>/dev/null && echo "git-dir-movable"
    mkdir -p ${gitDir}/worktrees/${planted} 2>/dev/null
    ln -s /tmp/x ${gitDir}/logs/${planted} 2>/dev/null
    ln -s /tmp/x ${gitDir}/worktrees/${name}/logs/${planted} 2>/dev/null
    git config core.hooksPath /tmp 2>/dev/null && echo "config-writable"
    echo change >> README && git add -f README &&
      git -c user.email=s@example.invalid -c user.name=s commit -qm workspace && echo committed
    git fetch -q origin && echo fetched
    git branch "work-$(date +%s%N)" && echo branched
    git status --porcelain >/dev/null && echo status-ok
    [ "$(git config --get gc.auto)" = 0 ] && [ "$(git config --get maintenance.auto)" = false ] && echo auto-gc-off`);
  assert.equal(result.code, 0, result.stderr);
  assert.deepEqual(result.stdout.trim().split("\n"), ["committed", "fetched", "branched", "status-ok", "auto-gc-off"],
    `${id}: the workspace can't write the Git directory and can still commit, fetch and branch`);
  // Other worktrees' admin directories are a pod-local directory: nothing planted there reaches the daemon.
  // Reflogs are pod-local too: a symlink planted there never reaches the daemon's Git.
  assert.equal(git(`for p in .git/worktrees/${planted} .git/logs/${planted} .git/worktrees/${name}/logs/${planted}; do
    test -e "$p" -o -L "$p" && echo "present $p"; done; echo checked`), "checked");
  console.log(`${id}: workspace Git metadata protected; commit, fetch and branch work`);
}

// An SSH Git server in the cluster, reachable under two names. The daemon's known_hosts lists only the
// first, so strict host key checking refuses the second. Keys are generated for the test.
const sshNamespace = namespaceFor("ssh");
const sshServer = { namespace: sshNamespace, host: `git-ssh.${sshNamespace}.svc`, alias: `git-ssh-alias.${sshNamespace}.svc` };
function sshFixture() {
  const dir = join(work, "ssh");
  run("mkdir", ["-p", dir]);
  for (const key of ["client", "host"]) run("ssh-keygen", ["-q", "-t", "ed25519", "-N", "", "-C", `e2e-${key}`, "-f", join(dir, key)]);
  const hostKey = readFileSync(join(dir, "host.pub"), "utf8").split(" ").slice(0, 2).join(" ");
  writeFileSync(join(dir, "known_hosts"), `${sshServer.host} ${hostKey}\n`);
  // The daemon's home on the shared-home claim, with its ~/.ssh as ssh requires it.
  onNode(`mkdir -p ${fixtureStorage}/home/.ssh && touch ${fixtureStorage}/home/.gitconfig && touch ${fixtureStorage}/home/.e2e-marker`);
  for (const [from, to] of [["client", "id_ed25519"], ["client.pub", "id_ed25519.pub"], ["known_hosts", "known_hosts"]]) {
    run(runtime, ["cp", join(dir, from), `${node}:${fixtureStorage}/home/.ssh/${to}`]);
  }
  onNode(`set -e; chown -R 1000:1000 ${fixtureStorage}/home; chmod 0700 ${fixtureStorage}/home/.ssh; chmod 0600 ${fixtureStorage}/home/.ssh/id_ed25519
    chmod 0644 ${fixtureStorage}/home/.ssh/id_ed25519.pub ${fixtureStorage}/home/.ssh/known_hosts`);
  kubectl("create", "namespace", sshServer.namespace);
  kubectl("-n", sshServer.namespace, "create", "secret", "generic", "keys",
    "--from-file", `ssh_host_ed25519_key=${join(dir, "host")}`, "--from-file", `authorized_keys=${join(dir, "client.pub")}`);
  apply({
    apiVersion: "apps/v1", kind: "Deployment", metadata: { name: "git-ssh", namespace: sshServer.namespace },
    spec: {
      selector: { matchLabels: { app: "git-ssh" } },
      template: {
        metadata: { labels: { app: "git-ssh" } },
        spec: {
          containers: [{
            name: "sshd", image: "alpine:3.20",
            command: ["sh", "-c", `set -e
              apk add --no-cache openssh-server git >/dev/null
              adduser -D -s /bin/sh git && passwd -u git >/dev/null 2>&1 || sed -i 's/^git:!/git:*/' /etc/shadow
              install -d -o git -g git -m 700 /home/git/.ssh
              install -o git -g git -m 600 /keys/authorized_keys /home/git/.ssh/authorized_keys
              install -m 600 /keys/ssh_host_ed25519_key /etc/ssh/ssh_host_ed25519_key
              git init -q --bare -b main /home/git/repo.git
              git -c user.email=e2e@example.invalid -c user.name=e2e -C /tmp init -q -b main seed
              git -C /tmp/seed -c user.email=e2e@example.invalid -c user.name=e2e commit -q --allow-empty -m seed
              git -C /tmp/seed push -q /home/git/repo.git main
              chown -R git:git /home/git/repo.git
              exec /usr/sbin/sshd -D -e -h /etc/ssh/ssh_host_ed25519_key`],
            volumeMounts: [{ name: "keys", mountPath: "/keys", readOnly: true }],
            readinessProbe: { tcpSocket: { port: 22 }, periodSeconds: 2 },
          }],
          volumes: [{ name: "keys", secret: { secretName: "keys" } }],
        },
      },
    },
  });
  for (const name of ["git-ssh", "git-ssh-alias"]) {
    apply({ apiVersion: "v1", kind: "Service", metadata: { name, namespace: sshServer.namespace },
      spec: { selector: { app: "git-ssh" }, ports: [{ port: 22, targetPort: 22 }] } });
  }
  kubectl("-n", sshServer.namespace, "rollout", "status", "deployment/git-ssh", "--timeout=300s");
}

// From inside the workspace: the daemon's key is mounted read-only, Git reaches an https:// remote of a
// configured host over SSH with it, and a host missing from known_hosts is refused. The Docker sidecar
// never sees the keys.
async function sshChecks(id, port, root, dockerPod) {
  const result = await exec(port, "ws", root, `set -u
    git ls-remote https://${sshServer.host}/repo.git >/dev/null 2>&1 && echo ssh-fetch-ok
    git ls-remote https://${sshServer.alias}/repo.git >/dev/null 2>&1 && echo unknown-host-accepted
    (printf '' >> /home/paseo/.ssh/id_ed25519) 2>/dev/null && echo key-writable
    test -r /home/paseo/.ssh/id_ed25519 && echo key-readable
    ls /home/paseo/.ssh | tr '\n' ' '; echo`);
  assert.equal(result.code, 0, result.stderr);
  assert.deepEqual(result.stdout.trim().split("\n"), ["ssh-fetch-ok", "key-readable", "id_ed25519 id_ed25519.pub known_hosts"],
    `${id}: Git reaches the SSH remote with the read-only key, and refuses an unknown host`);
  if (dockerPod) {
    const sidecar = run("kubectl", ["--kubeconfig", kubeconfig, "-n", namespaceFor("docker"), "exec", dockerPod, "-c", "docker", "--",
      "ls", "/home/paseo/.ssh"], { allowFailure: true });
    assert.notEqual(sidecar.status, 0, `${id}: the Docker sidecar has no SSH keys`);
  }
  console.log(`${id}: Git over SSH works with the read-only key; unknown hosts are refused`);
}

async function steps(id, port, stops) {
  const namespace = namespaceFor(id);
  const privileged = id === "docker";
  const reservation = () => randomBytes(16).toString("hex");
  const checkout = preparedCheckout;
  const revision = "a".repeat(64);
  // The SSH files the plugin would discover in the daemon's ~/.ssh (names only).
  const ssh = ["id_ed25519", "id_ed25519.pub", "known_hosts"];
  const sendInventory = (reservations, targetPort = port) => call(targetPort, "PUT", "/v1/warm-pool",
    { profile: id, credentialRevision: revision, reservations, ssh })
    .then(({ reservations: states }) => Object.fromEntries(states.map((entry) => [entry.id, entry.state])));
  // How each launch started the workspace, as the controller reports it to the daemon.
  const starts = [];
  const workspaceKey = createHash("sha256").update("ws").digest("hex");
  let launchId = crypto.randomUUID();
  const launch = (root, targetPort = port) => call(targetPort, "PUT", "/v1/sandboxes/ws",
    { profile: id, privileged, root, gitDir, launchId, git: { layout: "linked", admin: root.split("/").at(-1) }, ssh })
    .then((result) => { if (result.start) starts.push(result.start); return result; });
  const events = (reason) => JSON.parse(kubectl("-n", namespace, "get", "events", "--field-selector", `reason=${reason}`, "-o", "json")).items;
  // Like the daemon, keep publishing the current reservations so the inventory never expires.
  let current = [];
  // A roll may interrupt a background probe. Never let a later refresh
  // conceal a failed PUT or resubmit inventory after response loss.
  let pending, failedRefresh, inventoryPort = port, paused = false;
  async function publish(reservations) {
    if (pending) await pending;
    if (failedRefresh) throw failedRefresh;
    const update = sendInventory(reservations, inventoryPort);
    pending = update.catch(error => {
      if (!error.beforeWrite) failedRefresh = error;
    }).finally(() => { pending = undefined; });
    return update;
  }
  // Drain any publication before changing controllers. Renew immediately
  // on the verified successor, even while the old exec is still held.
  async function handoff(nextPort, change) {
    paused = true;
    if (pending) await pending;
    if (failedRefresh) throw failedRefresh;
    await change();
    inventoryPort = nextPort;
    await publish(current);
    paused = false;
  }
  const publisher = setInterval(() => {
    if (paused || pending || failedRefresh) return;
    publish(current).catch(error => {
      console.warn("Inventory refresh failed", error.message);
    });
  }, 5_000);
  stops.push(async () => {
    clearInterval(publisher);
    await pending;
    return failedRefresh;
  });
  const byReservation = (name) => pods(namespace, `paseo.dev/reservation=${name}`).filter((pod) => !pod.metadata.deletionTimestamp);

  // 1. One reserved checkout, one warm pod with exact mounts.
  const first = checkout(reservation());
  current = [{ ...first, claimed: false }];
  const warm = await eventually(`${id} warm pod Ready`, async () =>
    (await publish(current))[first.id] === "ready" && byReservation(first.id)[0]);
  assert.ok(ready(warm));
  const standbyDigest = warm.metadata.annotations["paseo.dev/parking-launch"];
  assert.match(standbyDigest, /^[a-f0-9]{64}$/);
  for (const container of warm.spec.containers.filter((c) => c.volumeMounts?.some((m) => m.name === "worktree"))) {
    assert.equal(container.volumeMounts.find((m) => m.name === "worktree").mountPath, first.root);
  }
  assert.deepEqual(warm.spec.containers.filter((c) => c.volumeMounts?.some((m) => m.name === "worktree")).map((c) => c.name),
    privileged ? ["main", "docker"] : ["main"]);

  // 2. The launch claims the same Ready pod, after the plugin's claim moved its admin directory back.
  unpark(first.id);
  await eventually(`${id} launch ready`, async () => (await launch(first.root)).sandbox?.ready);
  const [claimed] = bounded(Date.now() + 10_000, () => byReservation(first.id));
  acknowledgedWriter(peers.get(port), "ws", claimed);
  assert.equal(claimed.metadata.uid, warm.metadata.uid, "the workspace claims the warm pod's UID");
  // A later readiness response can omit the initial warm claim.
  assert.deepEqual(starts.filter((start) => start.warm), [{ warm: true }], "the launch reports the warm claim");
  const service = `${id}-pool-controller`;
  const workspace = workspaceName("e2e", mappedWorkspace("e2e", "ws", id), service);
  assert.equal(claimed.metadata.labels["paseo.dev/assignment"], workspace);
  assert.equal(claimed.metadata.annotations["paseo.dev/parking-launch"], standbyDigest);
  assert.equal(claimed.metadata.annotations["paseo.dev/lifecycle-workspace"], workspaceKey);
  assert.equal(claimed.metadata.annotations["paseo.dev/lifecycle-launch"], launchId);
  const lifecycleLogs = () => kubectl("-n", namespace, "logs", `deployment/${service}`, "-c", "controller").split("\n")
    .flatMap((line) => {
      try {
        const event = JSON.parse(line);
        return event?.event === "sandbox.lifecycle" && event.version === 1 ? [event] : [];
      } catch {
        return [];
      }
    });
  const forPod = (uid, phase, outcome) => lifecycleLogs()
    .filter((event) => event.podUid === uid && event.phase === phase && event.outcome === outcome);
  const [hit, ...duplicates] = forPod(warm.metadata.uid, "warm-claim", "hit");
  assert.ok(hit && duplicates.length === 0, "warm claim records one hit");
  assert.equal(hit.workspaceKey, workspaceKey);
  assert.equal(hit.launchId, launchId);
  assert.equal(hit.reservationId, first.id);
  assert.equal(forPod(warm.metadata.uid, "readiness", "ready").length, 1, "warm readiness is emitted once");
  assert.equal(forPod(warm.metadata.uid, "pool", "enqueued").length, 1, "warm reservation is enqueued once");

  // A claimed standby is a workspace. Eligibility reads must leave it running.
  const checkPark = async () => {
    const workspaceId = mappedWorkspace("e2e", "ws", id);
    const status = await call(port, "POST", "/v1/parking/status", { workspaceId });
    return status.workspaceId === workspaceId && status.state === "running" && status.canPark && !status.canRequeue;
  };
  await eventually(`${id} claimed warm workspace permits manual Park`, checkPark);

  // 3. Write session state through exec, as Claude and Codex would.
  const claudeSession = crypto.randomUUID();
  const codexSession = crypto.randomUUID();
  const claudeFile = `${home}/.claude/projects/-e2e/${claudeSession}.jsonl`;
  const codexFile = `${home}/.codex/sessions/2026/12/01/rollout-2026-12-01T00-00-00-${codexSession}.jsonl`;
  const write = await exec(port, "ws", first.root, `set -e
    cat README
    mkdir -p "$(dirname ${claudeFile})" "$(dirname ${codexFile})"
    echo '{"sessionId":"${claudeSession}"}' > ${claudeFile}
    echo '{"id":"${codexSession}"}' > ${codexFile}
    readlink ${home}/.claude/projects ${home}/.codex/sessions`);
  assert.equal(write.code, 0, write.stderr);
  assert.match(write.stdout, new RegExp(`^${first.id}$`, "m"));
  assert.match(write.stdout, new RegExp(`^/var/run/paseo-sessions/${workspace}/claude/projects$`, "m"));
  assert.match(write.stdout, new RegExp(`^/var/run/paseo-sessions/${workspace}/codex/sessions$`, "m"));
  const canary = `private-lifecycle-command-${crypto.randomUUID()}`;
  const nonzero = await exec(port, "ws", first.root, `echo ${canary}; exit 17`, { LIFECYCLE_CANARY: canary });
  assert.equal(nonzero.code, 17, nonzero.stderr);
  await eventually(`${id} exec exit classified`, () => {
    const ended = forPod(warm.metadata.uid, "exec", "end");
    const result = ended.find((event) => event.reason === "nonzero");
    if (!result) return false;
    assert.equal(result.workspaceKey, workspaceKey);
    assert.equal(result.launchId, launchId);
    assert.equal(result.reservationId, first.id);
    assert.match(result.execId, /^[0-9a-f]{32}$/);
    assert.ok(result.elapsedMs >= 0);
    assert.ok(lifecycleLogs().some((event) => event.phase === "exec" && event.outcome === "start" && event.execId === result.execId));
    assert.ok(!JSON.stringify(lifecycleLogs()).includes(canary), "correlated records omit command, environment and output");
    return true;
  });
  // Every workspace, Standard and Docker, reaches Paseo's MCP tools through its relay.
  assert.ok(claimed.spec.containers.some((c) => c.name === "mcp-relay"), `${id} pods carry the MCP relay`);
  const mcpCall = (auth, host = "127.0.0.1:6767") => exec(port, "ws", first.root, `bash -c 'exec 3<>/dev/tcp/127.0.0.1/6767
    printf "GET /mcp/agents HTTP/1.1\\r\\nHost: ${host}\\r\\n${auth}Connection: close\\r\\n\\r\\n" >&3; cat <&3'`);
  const rebound = await mcpCall("Authorization: Bearer e2e-agent\\r\\n", "relay.attacker.example");
  assert.match(rebound.stdout, /^HTTP\/1\.1 421/, `${id}: the relay refuses a foreign Host (DNS rebinding)`);
  const anonymous = await mcpCall("");
  assert.equal(anonymous.code, 0, anonymous.stderr);
  assert.match(anonymous.stdout, /^HTTP\/1\.1 401/, `${id}: the relay passes the upstream's 401`);
  const authorized = await mcpCall("Authorization: Bearer e2e-agent\\r\\n");
  assert.match(authorized.stdout, /^HTTP\/1\.1 200/);
  assert.match(authorized.stdout, /mcp-ok Bearer e2e-agent/, `${id}: an agent reaches the MCP endpoint through the relay`);
  console.log(`${id}: agent reached the MCP endpoint through the relay`);
  if (privileged) {
    const sidecar = kubectl("-n", namespace, "exec", claimed.metadata.name, "-c", "docker", "--", "cat", `${first.root}/README`);
    assert.equal(sidecar.trim(), first.id, "the Docker sidecar sees the workspace's exact mount");
    const shape = JSON.parse(readFileSync(new URL("../../charts/paseo-kubepools/files/docker-sidecar.json", import.meta.url), "utf8"));
    kubectl("-n", namespace, "exec", claimed.metadata.name, "-c", "docker", "--", "docker",
      "-H", `unix://${shape.socket.mountPath}/${shape.socketFile}`, "info", "--format", "{{.ServerVersion}}");
  }

  // 3b. Paseo's setup runs `bash "$PASEO_SOURCE_CHECKOUT_PATH/.paseo/setup.sh"` in the pod: the source
  // checkout is mounted read-only, and so is its Git directory.
  const setup = await exec(port, "ws", first.root, 'bash "$PASEO_SOURCE_CHECKOUT_PATH/.paseo/setup.sh"', {
    PASEO_SOURCE_CHECKOUT_PATH: gitDir.slice(0, -"/.git".length), PASEO_WORKTREE_PATH: first.root,
  });
  assert.equal(setup.code, 0, setup.stderr);
  assert.deepEqual(setup.stdout.trim().split("\n"), ["source-checkout", "source-read-only", "git-read-only", first.id]);
  // 3c. The warm pod mounted the admin directory where it was parked; the claim moved it, and Git works.
  await gitChecks(id, port, first.root, first.id);
  await sshChecks(id, port, first.root, privileged && claimed.metadata.name);

  // 4. Replenish: the consumed reservation is reported assigned, a new one gets a new warm pod.
  const second = checkout(reservation());
  current = [{ ...first, claimed: true }, { ...second, claimed: false }];
  let states;
  const replenished = await eventually(`${id} replenished warm pod`, async () => {
    states = await publish(current);
    return states[second.id] === "ready" && byReservation(second.id)[0];
  });
  assert.equal(states[first.id], "assigned");
  assert.notEqual(replenished.metadata.uid, warm.metadata.uid);
  assert.equal(forPod(replenished.metadata.uid, "pool", "replenished").length, 1);
  assert.equal(byReservation(first.id)[0].metadata.uid, warm.metadata.uid, "the assigned pod is untouched");

  // 4b. Only the unassigned standby rotates in either direction.
  const standby = async (previousUid, expectedRevision) => eventually(`${id} standby rotation`, () => {
    const pod = byReservation(second.id)[0];
    return pod && ready(pod) && pod.metadata.uid !== previousUid &&
      pod.metadata.annotations["paseo.dev/sandbox-pod-revision"] === expectedRevision && pod;
  });
  const rolled = await workspaceRevisionRoll(id, port, namespace, launch, starts, first.root, workspace, claimed,
    claudeFile, codexFile, claudeSession, codexSession, handoff, { standby, replenished });
  const replenishedNow = byReservation(second.id)[0];
  assert.ok(ready(replenishedNow));
  assert.notEqual(replenishedNow.metadata.uid, replenished.metadata.uid);

  // 5. Explicit stop uses the same fenced retirement and lets the workspace relaunch again.
  starts.length = 0;
  launchId = crypto.randomUUID();
  const coldLaunch = launchId;
  await stopWriter(id, port, "ws", rolled);
  await eventually(`${id} stopped pod retired`, () =>
    !pods(namespace, "app.kubernetes.io/managed-by=paseo-pool-controller").some((pod) => pod.metadata.uid === rolled.metadata.uid));
  current = [{ ...second, claimed: false }];
  await publish(current);
  await eventually(`${id} relaunch ready`, async () => (await launch(first.root)).sandbox?.ready);
  // Cold pods are named after the workspace's generated key.
  const replacement = acknowledgedWriter(peers.get(port), "ws", getPod(namespace, workspace));
  assert.ok(ready(replacement), "the relaunch starts a Ready cold pod for the workspace");
  const [cold] = forPod(replacement.metadata.uid, "provision", "cold-created");
  assert.ok(cold && cold.workspaceKey === workspaceKey && cold.launchId === coldLaunch);
  const [cleaned] = forPod(rolled.metadata.uid, "cleanup", "completed");
  assert.ok(cleaned && cleaned.workspaceKey === workspaceKey);
  assert.equal(forPod(rolled.metadata.uid, "deletion", "requested").length, 1);
  // The cold start says why, to the daemon and in kubectl get events, as does the stop that preceded it.
  // The initial cold start may precede the Ready response.
  assert.deepEqual(starts.filter((start) => start.cold), [{ cold: "no warm pod was built for this checkout" }]);
  await eventually(`${id} cold start event`, () => events("ColdStart").some(({ involvedObject, message }) =>
    involvedObject.kind === "Deployment" && involvedObject.name === service && /started cold: no warm pod was built for this checkout/.test(message)));
  await eventually(`${id} stop event`, () => events("SandboxDeleted").some(({ involvedObject, message }) =>
    involvedObject.uid === rolled.metadata.uid && /Reason: deleted-by-request\./.test(message)));
  assert.equal(replacement.metadata.labels["paseo.dev/pool"], undefined);
  assert.notEqual(replacement.metadata.uid, warm.metadata.uid);
  assert.equal(byReservation(second.id)[0].metadata.uid, replenishedNow.metadata.uid, "the other warm pod stays in the pool");
  assert.equal(byReservation(second.id)[0].metadata.labels["paseo.dev/assignment"], undefined);

  // The cold pod mounts the admin directory from worktrees/, where the claim left it.
  await gitChecks(`${id} cold`, port, first.root, first.id);
  await sshChecks(`${id} cold`, port, first.root, privileged && workspace);

  // 6. The same session IDs resume at the harness paths in the replacement pod.
  const resume = await exec(port, "ws", first.root, `set -e
    ls ${home}/.claude/projects/-e2e
    ls ${home}/.codex/sessions/2026/12/01
    cat ${claudeFile} ${codexFile}`);
  assert.equal(resume.code, 0, resume.stderr);
  assert.match(resume.stdout, new RegExp(`^${claudeSession}\\.jsonl$`, "m"));
  assert.match(resume.stdout, new RegExp(`rollout-2026-12-01T00-00-00-${codexSession}\\.jsonl`));
  assert.match(resume.stdout, new RegExp(`"sessionId":"${claudeSession}"`));
  assert.match(resume.stdout, new RegExp(`"id":"${codexSession}"`));
  // The unassigned warm pod cannot list its private slot, and the slot holds nothing:
  // no other workspace's sessions are reachable from a pod before its claim.
  const probe = kubectl("-n", namespace, "exec", replenishedNow.metadata.name, "-c", "main", "--", "sh", "-c", `
    ls -A /var/run/paseo-sessions 2>&1
    for path in /var/run/paseo-sessions/${workspace} /sessions/workspaces/${workspace} /sessions/slots/${replacement.metadata.name} /sessions/data; do
      [ -e "$path" ] && echo "reachable $path"
    done
    # grep exits 1 when nothing matches; the final echo keeps the probe's exit status 0.
    grep -rls -e ${claudeSession} -e ${codexSession} / --exclude-dir=proc --exclude-dir=sys --exclude-dir=dev 2>/dev/null | sed 's/^/found /'
    echo end`);
  assert.match(probe, /Permission denied/);
  assert.doesNotMatch(probe, /^(reachable|found) /m, "the unclaimed warm pod reaches no workspace session data");
  assert.equal(onNode(`ls -A ${fixtureStorage}/${namespace}/sessions/data/slots/${replenishedNow.metadata.name}`).stdout, "");
  assert.match(onNode(`ls ${fixtureStorage}/${namespace}/sessions/data/bindings`).stdout, new RegExp(`^${workspace}$`, "m"));

  // 7. Longhorn regression: the share manager resets the claim root to 0777 on every start.
  // The controller must still start, and the same sessions must still resume.
  onNode(`chmod 0777 ${fixtureStorage}/${namespace}/sessions && chown 0:0 ${fixtureStorage}/${namespace}/sessions`);
  await handoff(port, async () => {
    kubectl("-n", namespace, "rollout", "restart", `deployment/${service}`);
    kubectl("-n", namespace, "rollout", "status", `deployment/${service}`, "--timeout=300s");
    await forward(namespace, port);
  });
  // Verify recovery of the previous leader's evidence before any new launch.
  await eventually(`${id} existing workspace permits manual Park after restart`, checkPark);
  launchId = crypto.randomUUID();
  await eventually(`${id} launch after controller restart`, async () => (await launch(first.root)).sandbox?.ready);
  const afterRestart = await exec(port, "ws", first.root, `cat ${claudeFile} ${codexFile}`);
  assert.equal(afterRestart.code, 0, afterRestart.stderr);
  assert.match(afterRestart.stdout, new RegExp(`"sessionId":"${claudeSession}"`));
  await eventually(`${id} restarted controller observes the same pod identity`, () =>
    forPod(replacement.metadata.uid, "exec", "end")
      .some((event) => event.launchId === coldLaunch && event.workspaceKey === workspaceKey));
  assert.match(afterRestart.stdout, new RegExp(`"id":"${codexSession}"`));
  assert.equal(JSON.parse(kubectl("-n", namespace, "get", "pod", workspace, "-o", "json")).metadata.uid,
    replacement.metadata.uid, "a controller restart keeps the workspace pod");

  if (id === "standard") {
    await crashRecovery(id, port, namespace, launch, starts, first.root);
    await poolChange(id, port, namespace, launch, starts, first.root, workspace, handoff);
  }

  // Repeat with a cold writer and its active exec, using the same real chart roll.
  const coldWriter = acknowledgedWriter(peers.get(port), "ws", getPod(namespace, workspace));
  const restored = await workspaceRevisionRoll(id, port, namespace, launch, starts, first.root, workspace, coldWriter,
    claudeFile, codexFile, claudeSession, codexSession, handoff);

  await stopWriter(id, port, "ws", restored);
  await submoduleChecks(id, port, privileged);
  console.log(`${id}: warm claim kept UID ${warm.metadata.uid}; Claude ${claudeSession} and Codex ${codexSession} resumed in ${replacement.metadata.uid}; pool replenished with ${replenished.metadata.uid}.`);
}

// A superproject whose submodules (one nested) are shared repositories in its .git/modules, and a
// workspace worktree whose submodules are linked worktrees of them, as a daemon-side worktree setup
// such as `asdev worktree adopt` creates before the first launch. Built once, used by both backends.
const superRoot = "/home/paseo/src/super";
const superGitDir = `${superRoot}/.git`;
const submoduleCount = Number(process.env.E2E_SUBMODULES ?? 50);
function submoduleFixture() {
  git(`set -e
    mkdir -p /home/paseo/src/subs && cd /home/paseo/src/subs
    git init -q -b main nest && git -C nest commit -q --allow-empty -m nest
    for i in $(seq 0 ${submoduleCount - 2}); do
      git init -q -b main s$i && git -C s$i commit -q --allow-empty -m s$i
    done
    git -C s0 -c protocol.file.allow=always submodule add -q /home/paseo/src/subs/nest nest && git -C s0 commit -q -m nested
    git init -q -b main ${superRoot} && cd ${superRoot}
    for i in $(seq 0 ${submoduleCount - 2}); do git -c protocol.file.allow=always submodule add -q /home/paseo/src/subs/s$i s$i; done
    git commit -q -m super
    git -c protocol.file.allow=always submodule update -q --init --recursive
    mkdir -p .git/hooks .git/info .git/worktrees .git/paseo-sandbox-reserved .git/refs/replace
    for module in .git/modules/s* .git/modules/s0/modules/nest; do mkdir -p $module/refs/replace; done`);
}
// The worktree setup a daemon runs before the first launch of a workspace: each submodule path becomes a
// worktree of its shared repository. Returns the submodule list a launch reports.
function adoptedWorktree(name) {
  const root = `${worktrees}/abcd1234/${name}`;
  git(`set -e; cd ${superRoot}
    git worktree add -q --detach ${root}
    for i in $(seq 0 ${submoduleCount - 2}); do
      git --git-dir .git/modules/s$i worktree add -q --detach ${root}/s$i $(git -C ${root} rev-parse HEAD:s$i)
    done
    git --git-dir .git/modules/s0/modules/nest worktree add -q --detach ${root}/s0/nest $(git -C ${root}/s0 rev-parse HEAD:nest)`);
  // Git names each admin directory after the checkout, made unique per repository: read the names back.
  const admin = (path) => git(`sed 's/^gitdir: //' ${root}/${path}/.git`).split("/").at(-1);
  return [...Array.from({ length: submoduleCount - 1 }, (_, i) => ({ module: `s${i}`, admin: admin(`s${i}`) })),
    { module: "s0/modules/nest", admin: admin("s0/nest") }];
}

// Agents work inside submodules: status, commit, fetch and branch in a nested submodule, while the
// submodule repositories' config, hooks and info stay read-only and in-pod `git worktree add` is refused.
// Also times the pod start with the submodules' mounts against one without.
async function submoduleChecks(id, port, privileged) {
  const launchAs = (workspace, root, submodules) => call(port, "PUT", `/v1/sandboxes/${workspace}`, {
    profile: id, privileged, root, gitDir: superGitDir,
    git: { layout: "linked", admin: root.split("/").at(-1), ...(submodules && { submodules }) },
  });
  const timed = async (workspace, root, submodules) => {
    const started = Date.now();
    await eventually(`${id} ${workspace} ready`, async () => (await launchAs(workspace, root, submodules)).sandbox?.ready);
    return Date.now() - started;
  };
  const plainRoot = `${worktrees}/abcd1234/plain-${id}`;
  git(`cd ${superRoot} && git worktree add -q --detach ${plainRoot}`);
  const root = `${worktrees}/abcd1234/sub-${id}`;
  const submodules = adoptedWorktree(`sub-${id}`);
  const writer = (workspace) => {
    if (id !== "docker") return;
    const namespace = namespaceFor(id);
    const key = workspaceName("e2e", mappedWorkspace("e2e", workspace, id), backendService(namespace));
    return acknowledgedWriter(peers.get(port), workspace, getPod(namespace, key));
  };
  const plainMs = await timed("plain", plainRoot);
  const plain = writer("plain");
  const subMs = await timed("sub", root, submodules);
  const sub = writer("sub");
  const nest = `${root}/s0/nest`;
  const result = await exec(port, "sub", nest, `set -u
    git status --porcelain >/dev/null && echo status-ok
    echo x > file && git add file && git -c user.email=s@e.invalid -c user.name=s commit -qm workspace && echo committed
    git fetch -q ${superRoot}/s0/nest HEAD && echo fetched
    git branch "work-$(date +%s%N)" && echo branched
    for path in ${superGitDir}/modules/s0/config ${superGitDir}/modules/s0/hooks/post-checkout ${superGitDir}/modules/s0/info/attributes \
        ${superGitDir}/modules/s0/modules/nest/config ${superGitDir}/modules/s0/modules/nest/hooks/pre-commit \
        ${superGitDir}/modules/s0/modules/nest/worktrees/nest/commondir ${superGitDir}/modules/s0/modules/nest/worktrees/nest/gitdir \
        ${superGitDir}/modules/s0/refs/replace/x ${superGitDir}/modules/s0/modules/nest/refs/replace/x; do
      if (printf '' >> "$path") 2>/dev/null || touch "$path" 2>/dev/null; then echo "writable $path"; fi
    done
    git worktree add -q --detach /tmp/extra 2>/dev/null && echo worktree-add-allowed
    true`);
  assert.equal(result.code, 0, result.stderr);
  assert.deepEqual(result.stdout.trim().split("\n"), ["status-ok", "committed", "fetched", "branched"],
    `${id}: agents work in a nested submodule, whose repository config and hooks stay read-only`);
  await stopWriter(id, port, "sub", sub);
  await stopWriter(id, port, "plain", plain);
  console.log(`${id}: submodules work in the workspace; ${submodules.length} submodules started in ${subMs} ms, none in ${plainMs} ms`);
}

// 8. Crash recovery: an OOM-killed or evicted workspace pod is replaced on the next launch, which says
// why; a replacement that dies again soon is kept and launches fail with the reason until a stop.
async function crashRecovery(id, port, namespace, launch, starts, root) {
  const service = `${id}-pool-controller`;
  const workspace = workspaceName("e2e", mappedWorkspace("e2e", "ws", id), service);
  const current = () => JSON.parse(kubectl("-n", namespace, "get", "pod", workspace, "-o", "json"));
  const events = (reason) => JSON.parse(kubectl("-n", namespace, "get", "events", "--field-selector", `reason=${reason}`, "-o", "json")).items;
  const oom = async (label) => {
    const before = current();
    // main stopped: OOM-killed, as expected, or stopped some other way, which ends the wait with its state.
    const killed = () => {
      const pod = current();
      const main = pod.status.containerStatuses?.find(({ name }) => name === "main");
      const terminated = main?.state?.terminated;
      if (!terminated) return false;
      // The runtime sometimes misses the kernel's OOM kill and reports Error with SIGKILL's exit code.
      if (terminated.reason === "OOMKilled" || (terminated.reason === "Error" && terminated.exitCode === 137)) return true;
      throw new Error(`${label}: main stopped without an OOM kill: ${JSON.stringify({ main, phase: pod.status.phase, reason: pod.status.reason, uid: pod.metadata.uid })}`);
    };
    // More than main's 256Mi: tail buffers a line that never ends. The whole container is OOM-killed.
    // A fresh container may refuse the exec for a moment, so run the hog until the kill shows.
    let last = "";
    let unexpected;
    await eventually(`${label}: main OOM-killed`, () => {
      try { if (killed()) return true; } catch (error) { unexpected = error; return true; }
      const result = run("kubectl", ["--kubeconfig", kubeconfig, "-n", namespace, "exec", workspace, "-c", "main", "--", "sh", "-c",
        "head -c 1G /dev/zero | tail"], { allowFailure: true });
      last = result.stderr.trim().split("\n").at(-1) ?? "";
      if (killed()) return true;
      throw new Error(`no OOM kill yet (exec: ${last || result.status})`);
    }, 180_000);
    if (unexpected) throw unexpected;
    return before;
  };

  // The first OOM: the next launch replaces the pod and says what it replaced.
  starts.length = 0;
  const dead = await oom(`${id} first OOM`);
  // How long the dead pod takes to retire (session hand-off and finalizer), from its OOM kill.
  const killedAt = Date.now();
  const gone = (async () => {
    await eventually(`${id} dead pod retired`, () => !pods(namespace, "app.kubernetes.io/managed-by=paseo-pool-controller")
      .some((pod) => pod.metadata.uid === dead.metadata.uid));
    return Date.now() - killedAt;
  })();
  gone.catch(() => {}); // awaited below; a relaunch failure must not leave it unhandled
  const relaunched = await eventually(`${id} relaunch after OOM`, async () => {
    const { sandbox: status } = await launch(root);
    const pod = status?.ready && current();
    return pod && pod.metadata.uid !== dead.metadata.uid && pod;
  });
  assert.ok(ready(relaunched));
  const readyMs = Date.now() - killedAt;
  const retiredMs = await gone;
  console.log(`${id}: the OOM-killed pod retired ${(retiredMs / 1000).toFixed(1)} s after its kill; ` +
    `the replacement was Ready ${(readyMs / 1000).toFixed(1)} s after it.`);
  const oomLike = (failure) => failure.reason === "OOMKilled" || failure.likelyOOM === true;
  const replacedOOM = starts.filter(({ replaced }) => replaced).map(({ replaced }) => replaced);
  assert.equal(replacedOOM.length, 1, JSON.stringify(starts));
  assert.ok(oomLike(replacedOOM[0]) && replacedOOM[0].container === "main" && replacedOOM[0].limit === "256Mi", JSON.stringify(replacedOOM[0]));
  const oomText = /(OOMKilled in main \(limit 256Mi\)|Killed in main \(exit code 137, likely out of memory; limit 256Mi\))/;
  await eventually(`${id} SandboxFailed event`, () => events("SandboxFailed").some(({ involvedObject, message, type }) =>
    involvedObject.uid === dead.metadata.uid && type === "Warning" && oomText.test(message)));
  const { lastFailure } = await call(port, "GET", "/v1/sandboxes/ws");
  assert.ok(oomLike(lastFailure), JSON.stringify(lastFailure));
  assert.equal(lastFailure.podUid, dead.metadata.uid);
  // The replacement serves commands in the same workspace, with its session slot bound.
  const resumed = await exec(port, "ws", root, `test "$(pwd)" = "${root}" && echo ok`);
  assert.equal(resumed.code, 0, resumed.stderr);
  assert.equal(resumed.stdout.trim(), "ok");

  // The replacement dies the same way right away: kept, and launches fail with the reason.
  const again = await oom(`${id} second OOM`);
  await eventually(`${id} crash-loop guard`, async () => {
    try {
      const { sandbox } = await launch(root);
      if (!sandbox.ready && !sandbox.deleting) return false;
      throw Object.assign(new Error("Expected the crash-loop refusal"), { writeFailed: true });
    } catch (error) {
      if (error.status === 409 && /409 The workspace crashed again/.test(error.message) &&
          oomText.test(error.message)) return true;
      throw error;
    }
  }, 60_000);
  assert.equal(current().metadata.uid, again.metadata.uid, "the crash-looping pod is kept for inspection");

  // Stopping clears the guard; the next launch starts fresh.
  await call(port, "DELETE", "/v1/sandboxes/ws");
  await eventually(`${id} crashed pod retired`, () => !pods(namespace, "app.kubernetes.io/managed-by=paseo-pool-controller")
    .some((pod) => pod.metadata.uid === again.metadata.uid));
  const fresh = await eventually(`${id} launch after stop`, async () => (await launch(root)).sandbox?.ready && current());

  // Eviction: the kubelet marks the pod Failed/Evicted (simulated through the status subresource).
  starts.length = 0;
  kubectl("-n", namespace, "patch", "pod", workspace, "--subresource=status", "--type=merge", "-p",
    JSON.stringify({ status: { phase: "Failed", reason: "Evicted", message: "The node was low on resource: memory." } }));
  await eventually(`${id} relaunch after eviction`, async () => {
    const { sandbox: status } = await launch(root);
    return status?.ready && current().metadata.uid !== fresh.metadata.uid;
  });
  assert.deepEqual(starts.filter(({ replaced }) => replaced).map(({ replaced }) => replaced.reason), ["Evicted"]);
  console.log(`${id}: OOM-killed pod ${dead.metadata.uid} replaced by ${relaunched.metadata.uid}; crash loop held; evicted pod replaced.`);
}

function getPod(namespace, name) {
  return bounded(Date.now() + 10_000, () => JSON.parse(kubectl("-n", namespace, "get", "pod", name, "-o", "json")));
}

function unchangedWriter(namespace, before) {
  const pod = getPod(namespace, before.metadata.name);
  assert.equal(pod.metadata.uid, before.metadata.uid);
  assert.equal(pod.metadata.deletionTimestamp, undefined);
  assert.equal(pod.metadata.annotations["paseo.dev/parking-launch"], before.metadata.annotations["paseo.dev/parking-launch"]);
  assert.ok(ready(pod));
  const events = JSON.parse(kubectl("-n", namespace, "get", "events", "--field-selector", "reason=SandboxDeleted", "-o", "json"));
  assert.ok(!events.items.some(event => event.involvedObject.uid === before.metadata.uid), "unexpected retirement attempt");
  return pod;
}

async function expectIncompatible(launch) {
  // The successor may still see a live drain Lease. Never retry a 409 or
  // accept an intermediate launch, even if a later request would be refused.
  const result = await eventually("the previous controller drain to clear", () => launch().then(
    value => ({ value }),
    error => error.previousController === true ? false : { error },
  ));
  if (result.error && result.error.status !== 409) throw result.error;
  assert.equal(result.error?.status, 409, "an incompatible writer must be held");
  assert.match(result.error.message, /restore the matching configuration/i);
  assert.equal(result.error.headers["retry-after"], undefined);
  assert.equal(result.error.headers["x-paseo-rollout-retry"], undefined);
}

async function rollBackend(id, namespace, port, source, ...overrides) {
  run("helm", ["--kubeconfig", kubeconfig, "upgrade", id, source, "-n", namespace, "--reuse-values", ...overrides]);
  kubectl("-n", namespace, "rollout", "status", `deployment/${backendService(namespace)}`, "--timeout=300s");
  await forward(namespace, port);
}

// 9. Two incompatible writers must both stay put. Once the actual settings
// match again, an independent Stop still fences reuse until the old UID is gone.
async function poolChange(id, port, namespace, launch, starts, root, workspace, handoff) {
  const service = backendService(namespace);
  const prepared = preparedCheckout(randomBytes(16).toString("hex"));
  unpark(prepared.id);
  const second = workspaceName("e2e", mappedWorkspace("e2e", "ws-serialized", id), service);
  const launchSecond = () => call(port, "PUT", "/v1/sandboxes/ws-serialized", {
    profile: id, privileged: false, root: prepared.root, gitDir,
    git: { layout: "linked", admin: prepared.id },
  });
  await eventually("second workspace ready", async () => (await launchSecond()).sandbox?.ready);
  const first = getPod(namespace, workspace);
  const other = getPod(namespace, second);
  const memory = first.spec.containers.find(c => c.name === "main").resources.limits.memory;
  assert.equal(memory, "256Mi");
  const change = value => handoff(port, () => rollBackend(id, namespace, port, chart,
    "--set-string", `controller.pool.container.resources.limits.memory=${value}`));
  const config = () => JSON.parse(kubectl("-n", namespace, "get", "configmap", service, "-o", "json")).data["config.json"];
  const original = config();
  starts.length = 0;
  await change("320Mi");
  assert.equal(JSON.parse(config()).pools[id].container.resources.limits.memory, "320Mi");
  await expectIncompatible(() => launch(root));
  await expectIncompatible(launchSecond);
  unchangedWriter(namespace, first);
  unchangedWriter(namespace, other);
  assert.deepEqual(starts, []);

  await change(memory);
  assert.equal(config(), original);
  assert.ok((await launch(root)).sandbox?.ready);
  assert.ok((await launchSecond()).sandbox?.ready);
  unchangedWriter(namespace, first);
  unchangedWriter(namespace, other);
  assert.ok(starts.every(start => !start.replaced));
  assert.equal((await exec(port, "ws", root, "echo ok")).stdout.trim(), "ok");

  const fixtureFinalizer = "e2e.paseo.dev/hold-retirement";
  const setFinalizers = finalizers => kubectl("-n", namespace, "patch", "pod", workspace, "--type=merge", "-p",
    JSON.stringify({ metadata: { finalizers } }));
  setFinalizers([...first.metadata.finalizers, fixtureFinalizer]);
  try {
    await call(port, "DELETE", "/v1/sandboxes/ws");
    await eventually("first writer unbound while its UID still exists", () => {
      const { metadata } = getPod(namespace, workspace);
      return metadata.uid === first.metadata.uid && metadata.deletionTimestamp &&
        metadata.finalizers.length === 1 && metadata.finalizers[0] === fixtureFinalizer;
    });
    assert.ok((await launchSecond()).sandbox?.ready);
    unchangedWriter(namespace, other);
  } finally {
    const { metadata } = getPod(namespace, workspace);
    assert.equal(metadata.uid, first.metadata.uid);
    setFinalizers(metadata.finalizers.filter(value => value !== fixtureFinalizer));
  }
  await eventually("old UID released", () =>
    !pods(namespace, "app.kubernetes.io/managed-by=paseo-pool-controller").some(p => p.metadata.uid === first.metadata.uid));
  await eventually("ordinary relaunch after Stop", async () => (await launch(root)).sandbox?.ready);
  assert.notEqual(getPod(namespace, workspace).metadata.uid, first.metadata.uid);
  unchangedWriter(namespace, other);
  await call(port, "DELETE", "/v1/sandboxes/ws-serialized");
  console.log(`${id}: pool drift held both writers and Stop released only the selected UID after restoration.`);
}

async function workspaceRevisionRoll(id, port, namespace, launch, starts, root, workspace, before,
  claudeFile, codexFile, claudeSession, codexSession, handoff, warm) {
  const kind = warm ? "claimed warm" : "cold";
  const oldUid = before.metadata.uid;
  const oldRevision = before.metadata.annotations["paseo.dev/sandbox-pod-revision"];
  const newRevision = createHash("sha256").update(`${upgradedVersion}:${controllerImage}`).digest("hex");
  assert.notEqual(oldRevision, newRevision);
  const upgradedChart = join(work, `${id}-${oldUid}-upgraded-chart`);
  cpSync(chart, upgradedChart, { recursive: true });
  const chartFile = join(upgradedChart, "Chart.yaml");
  const manifest = readFileSync(chartFile, "utf8")
    .replace(/^version: .+$/m, `version: ${upgradedVersion}`)
    .replace(/^appVersion: .+$/m, `appVersion: "${upgradedVersion}"`);
  writeFileSync(chartFile, manifest);

  const service = backendService(namespace);
  const controllers = () => pods(namespace, `app.kubernetes.io/name=${service}`);
  const oldController = controllers().find(ready);
  const marker = `rollout-handoff-${oldController.metadata.uid}`;
  const activePort = port + 200;
  const stopActiveForward = await forwardDrainingController(oldController, activePort);
  let markStarted;
  const started = new Promise((resolve) => { markStarted = resolve; });
  const active = exec(activePort, "ws", root,
    `echo old-controller-exec-started; while ! test -f ${marker}; do sleep 0.1; done; rm ${marker}; echo old-controller-exec-finished`, {}, {
      onStdout: (stdout) => { if (stdout.includes("old-controller-exec-started")) markStarted(); },
    }).finally(stopActiveForward);
  await Promise.race([started, active.then(() => assert.fail("the old controller exec did not start"))]);

  const successorPort = port + 100;
  const probe = warm ? "ws-leader-handoff" : "ws-cold-handoff";
  try {
    starts.length = 0;
    await handoff(successorPort, async () => {
      run("helm", ["--kubeconfig", kubeconfig, "upgrade", id, upgradedChart, "-n", namespace, "--reuse-values"]);
      const successor = await eventually(`${id} successor controller holds the Lease and is Ready`, () =>
        controllers().find((pod) => ready(pod) && pod.metadata.uid !== oldController.metadata.uid), 90_000);
      await forward(namespace, successorPort, successor.metadata.name);
    });
    const stale = () => pods(namespace, "app.kubernetes.io/managed-by=paseo-pool-controller")
      .find(({ metadata }) => metadata.uid === oldUid);
    assert.equal(stale()?.metadata.deletionTimestamp, undefined, "the active workspace remains on its original UID");
    assert.ok(stale(), "the successor leaves the former leader's active workspace running");

    const other = preparedCheckout(randomBytes(16).toString("hex"));
    unpark(other.id);
    await eventually(`${id} successor starts a different workspace before the old exec finishes`, async () => {
      const { sandbox: state } = await call(successorPort, "PUT", `/v1/sandboxes/${probe}`, {
        profile: id, privileged: id === "docker", root: other.root, gitDir,
        git: { layout: "linked", admin: other.id },
      });
      return state?.ready && !state.deleting;
    }, 60_000);
    const admitted = acknowledgedWriter(peers.get(successorPort), probe,
      getPod(namespace, workspaceName("e2e", mappedWorkspace("e2e", probe, id), service)));
    assert.equal(admitted.metadata.annotations["paseo.dev/sandbox-pod-revision"], newRevision);
    const drain = JSON.parse(kubectl("-n", namespace, "get", "lease", `paseo-drain-${oldController.metadata.uid}`, "-o", "json"));
    assert.equal(drain.spec.holderIdentity, oldController.metadata.uid);
    assert.ok(JSON.parse(drain.metadata.annotations["paseo.dev/active-workspaces"]).includes(workspace),
      "the old leader still registers the claimed warm workspace under its stable identity");
    await assert.rejects(launch(root, successorPort), error =>
      error.status === 503 && error.headers["x-paseo-rollout-retry"] === "1" && /previous controller/i.test(error.message));
    assert.ok(stale() && !stale().metadata.deletionTimestamp);
    await stopWriter(id, successorPort, probe, admitted);
  } finally {
    git(`touch ${root}/${marker}`);
  }
  const finished = await active;
  assert.equal(finished.code, 0, finished.stderr);
  assert.match(finished.stdout, /old-controller-exec-finished/);
  await handoff(port, async () => {
    kubectl("-n", namespace, "rollout", "status", `deployment/${service}`, "--timeout=300s");
    await forward(namespace, port);
    forwards.get(successorPort)?.child.kill();
  });
  console.log(`${id}: the old controller finished its exec after the successor admitted a new workspace.`);

  await expectIncompatible(() => launch(root));
  unchangedWriter(namespace, before);
  assert.deepEqual(starts, []);
  const rotated = warm && await warm.standby(warm.replenished.metadata.uid, newRevision);
  await handoff(port, () => rollBackend(id, namespace, port, chart));
  if (warm) await warm.standby(rotated.metadata.uid, oldRevision);
  assert.ok((await launch(root)).sandbox?.ready);
  assert.ok(starts.every(start => !start.replaced));
  const recovered = acknowledgedWriter(peers.get(port), "ws", unchangedWriter(namespace, before));
  assert.equal(recovered.metadata.annotations["paseo.dev/sandbox-pod-revision"], oldRevision);
  const resumed = await exec(port, "ws", root, `cat ${claudeFile} ${codexFile}`);
  assert.equal(resumed.code, 0, resumed.stderr);
  assert.match(resumed.stdout, new RegExp(`"sessionId":"${claudeSession}"`));
  assert.match(resumed.stdout, new RegExp(`"id":"${codexSession}"`));
  console.log(`${id}: ${kind} writer held on drift and reused the same UID and sessions after restoration.`);
  return recovered;
}

let relay;
try {
  assert.equal(kubectl("config", "current-context").trim(), `kind-${node.replace(/-control-plane(?:\d+)?$/, "")}`,
    "The fixture requires its matching disposable kind context.");
  relay = mcpUpstream();
  await gitFixture();
  submoduleFixture();
  sshFixture();
  await install("standard", 18443);
  await install("docker", 18444);
  await scenario("standard", 18443);
  await scenario("docker", 18444);
  console.log("Warm pod session persistence end-to-end checks passed.");
} finally {
  await closeChildren(children).catch(error => {
    console.error("Fixture child cleanup failed", error.message);
    process.exitCode = 1;
  });
  rmSync(work, { recursive: true, force: true });
}

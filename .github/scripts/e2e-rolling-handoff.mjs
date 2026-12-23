// Run against a disposable kind cluster with the controller and workspace images loaded.
// Use a rollback chart that supports canonical workspace keys and Lease leadership.
// E2E_CANDIDATE_CHART and E2E_CANDIDATE_VERSION select and verify an unpublished chart.
import assert from "node:assert/strict";
import { api2, bounded, checkParking, closeChildren, commandOptions, parkHistory, parkSettled, parseReply } from "./e2e-guards.mjs";
import { spawn, spawnSync } from "node:child_process";
import { createHash, randomBytes, randomUUID } from "node:crypto";
import { once } from "node:events";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { connect } from "node:http2";
import { request } from "node:https";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createInterface } from "node:readline";
import { setTimeout as delay } from "node:timers/promises";
import { mappedWorkspace, workspaceName } from "./workspace-fixtures.mjs";

const [kubeconfig, node, image] = process.argv.slice(2);
assert.ok(kubeconfig && node && image, "Expected the kind kubeconfig, node container, and controller image.");
const namespace = process.env.E2E_NAMESPACE ?? "rolling-handoff";
const fixtureImage = process.env.E2E_FIXTURE_IMAGE ?? "node:22-bookworm-slim";
assert.match(namespace, /^[a-z0-9-]+$/);
const backend = "standard-pool-controller";
const gateway = "edge-kubepools-gateway";
const chart = process.env.E2E_CANDIDATE_CHART ?? "charts/paseo-kubepools";
const candidateVersion = process.env.E2E_CANDIDATE_VERSION;
const rollbackChart = process.env.E2E_ROLLBACK_CHART;
const rollbackImage = process.env.E2E_ROLLBACK_IMAGE;
assert.equal(Boolean(rollbackChart), Boolean(rollbackImage), "Set both the rollback chart and image, or neither.");
assert.ok(!process.env.E2E_FORWARD_FROM_LEGACY && !process.env.E2E_NODE_GATEWAY_CHART && !process.env.E2E_NODE_GATEWAY_IMAGE,
  "Historical fixtures must run from the matching release checkout.");
const containerRuntime = process.env.E2E_CONTAINER_RUNTIME ?? "docker";
const root = "/home/paseo/worktrees/checkout";
const identity = "gateway.rolling-handoff.test";
const token = randomBytes(32).toString("base64url");
const digest = (value) => createHash("sha256").update(value).digest("hex");
const auth = { authorization: `Bearer ${token}` };
const children = [];
const sessions = [];
const temp = mkdtempSync(join(tmpdir(), "rolling-handoff-"));
const retryHeader = "x-paseo-rollout-retry";

function run(command, args, input) {
  const result = spawnSync(command, args, { input, encoding: "utf8", ...commandOptions(90_000) });
  if (result.error) throw result.error;
  assert.equal(result.status, 0, `${command} ${args.join(" ")}\n${result.stderr}`);
  return result.stdout;
}
const k = (...args) => run("kubectl", ["--kubeconfig", kubeconfig, "-n", namespace, ...args]);
const onNode = (...args) => run(containerRuntime, ["exec", node, ...args]);
const kubectlApply = (object) => run("kubectl", ["--kubeconfig", kubeconfig, "-n", namespace, "apply", "-f", "-"], JSON.stringify(object));
const get = (kind, ...args) => JSON.parse(k("get", kind, ...args, "-o", "json"));
const ssl = (...args) => run("openssl", args);
const file = (name) => join(temp, name);

function certificates() {
  ssl("req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-days", "2",
    "-subj", "/CN=e2e-ca", "-keyout", file("ca.key"), "-out", file("ca.crt"));
  for (const [name, host, usage] of [["backend-serving", `${backend}.${namespace}.svc`, "serverAuth"],
    ["gateway-serving", "localhost", "serverAuth"], ["gateway-client", identity, "clientAuth"],
    ["relay-serving", `relay.${namespace}.svc`, "serverAuth"]]) {
    const key = file(`${name}.key`);
    const cert = file(`${name}.crt`);
    const csr = file(`${name}.csr`);
    writeFileSync(file("ext"), `subjectAltName=DNS:${host}\nextendedKeyUsage=${usage}\n`);
    ssl("req", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes", "-subj", `/CN=${host}`, "-keyout", key, "-out", csr);
    ssl("x509", "-req", "-in", csr, "-CA", file("ca.crt"), "-CAkey", file("ca.key"), "-CAcreateserial",
      "-days", "2", "-extfile", file("ext"), "-out", cert);
    if (name === "gateway-client") {
      k("create", "secret", "generic", name, "--from-file", `tls.key=${key}`, "--from-file", `tls.crt=${cert}`, "--from-file", `ca.crt=${file("ca.crt")}`);
    } else k("create", "secret", "tls", name, "--key", key, "--cert", cert);
  }
  k("create", "secret", "generic", "ca", "--from-file", `ca.crt=${file("ca.crt")}`);
}

function provision() {
  k("create", "namespace", namespace);
  certificates();
  onNode("sh", "-ec", `
    mkdir -p /e2e/${namespace}/sessions/data /e2e/${namespace}/routes /e2e/${namespace}/worktrees/checkout
    chown 10001:1000 /e2e/${namespace}/sessions/data
    chmod 2700 /e2e/${namespace}/sessions/data
    chown -R 1000:1000 /e2e/${namespace}/routes /e2e/${namespace}/worktrees
  `);
  const claims = [["sessions", "ReadWriteMany"], ["routes", "ReadWriteOnce"], ["worktrees", "ReadWriteMany"]];
  for (const [claim, accessMode] of claims) {
    const name = `${namespace}-${claim}`;
    kubectlApply({
      apiVersion: "v1", kind: "PersistentVolume", metadata: { name },
      spec: { capacity: { storage: "1Gi" }, accessModes: [accessMode], storageClassName: "", claimRef: { namespace, name: claim },
        persistentVolumeReclaimPolicy: "Retain", hostPath: { path: `/e2e/${namespace}/${claim}`, type: "Directory" } },
    });
    kubectlApply({ apiVersion: "v1", kind: "PersistentVolumeClaim", metadata: { namespace, name: claim },
      spec: { accessModes: [accessMode], storageClassName: "", volumeName: name, resources: { requests: { storage: "1Gi" } } } });
  }
  // The relay needs a real TCP/TLS listener for its startup checks. These execs do not call it.
  const relay = `const fs=require('node:fs');require('node:https').createServer({key:fs.readFileSync('/tls/tls.key'),cert:fs.readFileSync('/tls/tls.crt')},(req,res)=>{res.statusCode=401;res.end();}).listen(8443);`;
  kubectlApply({ apiVersion: "v1", kind: "Pod", metadata: { namespace, name: "relay", labels: { app: "relay" } }, spec: {
    containers: [{ name: "relay", image: fixtureImage, imagePullPolicy: "IfNotPresent", command: ["node", "-e", relay],
      volumeMounts: [{ name: "tls", mountPath: "/tls", readOnly: true }] }],
    volumes: [{ name: "tls", secret: { secretName: "relay-serving" } }],
  } });
  kubectlApply({ apiVersion: "v1", kind: "Service", metadata: { namespace, name: "relay" },
    spec: { selector: { app: "relay" }, ports: [{ port: 8443, targetPort: 8443 }] } });
}

const helm = (verb, name, values, selectedChart = chart) => run("helm", ["--kubeconfig", kubeconfig,
  verb, name, selectedChart, "-n", namespace, ...(verb === "upgrade" ? ["--reset-values"] : []), "-f", "-"], JSON.stringify(values));
const initial = {
  installation: { role: "backend" }, image, namespace: { create: false }, controller: {
    image: process.env.E2E_WORKSPACE_IMAGE ?? "paseo-e2e-workspace:1",
    tlsSecretName: "backend-serving", gatewayClientCASecretName: "ca", rollingUpdate: { enabled: true, bootstrap: true },
    drainGraceMs: 60_000,
    sessionStorage: { claimName: "sessions", claudeConfigDir: "/home/paseo/.claude", codexConfigDir: "/home/paseo/.codex" },
    principals: { operator: { gatewayIdentity: identity, pools: ["standard"] } },
    poolDefaults: {
      mcpRelay: { upstreamURL: `https://relay.${namespace}.svc:8443/mcp/agents`, caSecretName: "ca" },
      worktree: { claimName: "worktrees", basePath: "/home/paseo/worktrees", pathDepth: 1 },
      idleMinutes: 0, container: { securityContext: { runAsNonRoot: true, runAsUser: 1000, runAsGroup: 1000 } },
    },
    pool: { id: "standard", container: { resources: { limits: { memory: "256Mi" } } } },
  },
};
const edge = {
  installation: { role: "gateway" }, image, namespace: { create: false }, gateway: {
    tlsSecretName: "gateway-serving", credentialsSecretName: "gateway-client", clientIdentity: identity, stateClaimName: "routes",
    rollingUpdate: { enabled: true, bootstrap: true }, drainGraceMs: 60_000,
    backends: { standard: { url: `https://${backend}.${namespace}.svc` } },
    principals: { operator: { tokenSha256: digest(token), pools: ["standard"], backendPrincipals: { standard: "operator" } } },
  },
};

function rejectUpgrade(name, values, failure) {
  const result = spawnSync("helm", ["--kubeconfig", kubeconfig, "upgrade", name, chart, "-n", namespace,
    "--reset-values", "--dry-run=server", "-f", "-"], { input: JSON.stringify(values), encoding: "utf8", timeout: 90_000 });
  if (result.error) throw result.error;
  assert.notEqual(result.status, 0, `Helm accepted a forbidden change to ${name}`);
  assert.match(result.stderr, failure);
}

async function until(description, check, { retryErrors = true } = {}) {
  const deadline = Date.now() + 90_000;
  let last;
  while (Date.now() < deadline) {
    try {
      const value = await check();
      if (value) return value;
    } catch (error) {
      if (!retryErrors) throw error;
      last = error;
    }
    await delay(250);
  }
  throw new Error(`Timed out waiting for ${description}.`, { cause: last });
}

const holder = (name) => get("lease", name).spec.holderIdentity;
const podsFor = (name) => get("pods", "-l", `app.kubernetes.io/name=${name}`).items;
const ready = (pod) => !pod.metadata.deletionTimestamp && pod.status?.conditions?.some(({ type, status }) => type === "Ready" && status === "True");
const active = (name) => podsFor(name).find((pod) => ready(pod) && pod.metadata.uid === holder(name));
const endpoint = (name, uid) => get("endpointslices", "-l", `kubernetes.io/service-name=${name}`).items
  .some(({ endpoints }) => endpoints.some(({ targetRef, conditions }) => targetRef?.uid === uid && conditions.ready));

async function forward(pod, opts = {}) {
  const child = spawn("kubectl", ["--kubeconfig", kubeconfig, "-n", namespace, "port-forward", "--address", "127.0.0.1",
    `pod/${pod.metadata.name}`, ":8443"]);
  children.push(child);
  const lines = createInterface({ input: child.stdout });
  let stderr = "";
  child.stderr.setEncoding("utf8").on("data", (chunk) => { stderr += chunk; });
  let timer;
  try {
    const port = await new Promise((resolve, reject) => {
      child.once("error", reject);
      child.once("close", (code) => reject(new Error(`kubectl port-forward exited ${code}: ${stderr.trim()}`)));
      timer = setTimeout(() => reject(new Error(`kubectl port-forward timed out: ${stderr.trim()}`)), 10_000);
      lines.on("line", (line) => {
        const address = /^Forwarding from 127\.0\.0\.1:(\d+) -> 8443$/.exec(line);
        if (address) resolve(Number(address[1]));
      });
    });
    return { port, ...opts };
  } finally {
    clearTimeout(timer);
    lines.close();
  }
}

function jsonRequest({ port, ...tls }, method, path, body, hold = false) {
  let req;
  const result = new Promise((resolve, reject) => {
    const data = body && JSON.stringify(body);
    req = request({ host: "127.0.0.1", port, method, path, agent: false, ...tls, headers: {
      ...auth, ...(path.startsWith("/v1/gateway/parking/") && { "x-paseo-sandbox-api": "2" }),
      ...(data && { "content-type": "application/json", "content-length": Buffer.byteLength(data) }),
    } }, async (response) => {
      try {
        const chunks = [];
        for await (const chunk of response) chunks.push(chunk);
        const bytes = Buffer.concat(chunks);
        const parsed = path.startsWith("/v1/gateway/parking/") ? parseReply(bytes) : JSON.parse(bytes.toString());
        resolve({ status: response.statusCode, headers: response.headers, body: parsed });
      } catch (error) { reject(error); }
    });
    req.on("error", reject);
    req.setTimeout(60_000, () => req.destroy(new Error("request timed out")));
    if (hold) req.write(data.slice(0, -1));
    else req.end(data);
  });
  return { result, release: () => req.end("}") };
}
const call = (server, method, path, data) => jsonRequest(server, method, path, data).result;
const path = (workspace) => `/v1/gateway/sandboxes/${workspace}`;
const settings = { profile: "standard", privileged: false, root, git: { layout: "none" } };

class RolloutRefusal extends Error {}

function exec(server, workspace, script, onOutput = () => {}) {
  const { port, ...tls } = server;
  const session = connect(`https://127.0.0.1:${port}`, tls);
  sessions.push(session);
  const stream = session.request({ ":method": "POST", ":path": path(workspace) + "/exec", ...auth, "x-paseo-sandbox-api": "2" });
  const frame = (type, payload = Buffer.alloc(0)) => {
    const header = Buffer.alloc(5);
    header[0] = type;
    header.writeUInt32BE(payload.length, 1);
    return Buffer.concat([header, payload]);
  };
  const result = (async () => {
    const [headers] = await once(stream, "response");
    if (headers[":status"] === 503 && headers[retryHeader] === "1") {
      const chunks = [];
      for await (const chunk of stream) chunks.push(chunk);
      throw new RolloutRefusal(Buffer.concat(chunks).toString());
    }
    assert.equal(headers[":status"], 200);
    let buffer = Buffer.alloc(0);
    let stdout = "";
    for await (const chunk of stream) {
      buffer = Buffer.concat([buffer, chunk]);
      while (buffer.length >= 5) {
        const length = buffer.readUInt32BE(1);
        if (buffer.length < 5 + length) break;
        const type = buffer[0];
        const payload = buffer.subarray(5, 5 + length);
        buffer = buffer.subarray(5 + length);
        if (type === 1) { stdout += payload; onOutput(stdout); }
        if (type === 3) return { code: payload[0], stdout };
      }
    }
    throw new Error("exec ended without an exit frame");
  })().finally(() => session.close());
  result.catch(() => {});
  stream.end(Buffer.concat([frame(0, Buffer.from(JSON.stringify({ command: ["sh", "-ec", script], cwd: root, tty: false }))), frame(3)]));
  return result;
}
const workspacePod = (workspace) => {
  return workspaceName("operator", mappedWorkspace("operator", workspace, "standard"), backend);
};
const tls = () => ({ ca: readFileSync(file("ca.crt")), servername: "localhost" });

function claimIdentity(name) {
  const claim = get("pvc", name);
  return { uid: claim.metadata.uid, volume: claim.spec.volumeName };
}

// Park the successor's cold workspace while "long" still has an active exec.
async function parkAcrossRoll(server) {
  const name = workspacePod("new");
  const services = [backend, gateway];
  const storage = () => ({
    services: services.map(s => get("service", s).metadata.uid),
    claims: ["sessions", "worktrees", "routes"].map(claimIdentity),
  });
  const retained = storage();
  const original = get("pod", name);
  assert.match(original.metadata.annotations["paseo.dev/parking-launch"], /^[a-f0-9]{64}$/);
  const slot = `slots/${name}/${name}`;
  const inode = dir => onNode("stat", "-c", "%d:%i", `/e2e/${namespace}/sessions/data/${dir}`).trim();
  const session = inode(slot);
  const file = '"$HOME/.claude/projects/parked.jsonl"';
  assert.deepEqual(await exec(server, "new", `echo retained > ${file}`), { code: 0, stdout: "" });

  async function rpc(edge, action, operationId, expectedRevision) {
    const { status, headers, body } = await call(edge, "POST", `/v1/gateway/parking/${action}`, {
      workspaceId: "new", expectedProfile: settings.profile, expectedPrivileged: false, operationId, expectedRevision,
    });
    assert.equal(status, 200, JSON.stringify(body));
    assert.equal(headers["x-paseo-sandbox-api"], "2");
    api2(headers);
    assert.equal(body.workspaceId, "new");
    if (operationId) {
      assert.equal(body.operationId, operationId);
      assert.equal(body.canPark, false);
      assert.equal(body.canRequeue, false);
    }
    checkParking(body, operationId, expectedRevision);
    return body;
  }
  const eligible = await until("the idle workspace to allow Park", async () => {
    const s = await rpc(server, "status");
    assert.equal(s.state, "running");
    return s.canPark && s;
  }, { retryErrors: false });
  // Mutations are each issued once. Only passive status reads may repeat.
  const parkId = randomUUID();
  const ack = await rpc(server, "park", parkId, eligible.revision);
  assert.ok(["parking", "parked"].includes(ack.state), JSON.stringify(ack));
  assert.match(ack.revision, /^[a-f0-9]{64}$/);
  assert.notEqual(ack.revision, eligible.revision);
  const parked = await until("the original writer to retire", async () => {
    const s = await rpc(server, "status", parkId);
    return parkSettled(ack, s) && s;
  }, { retryErrors: false });
  assert.match(parked.revision, /^[a-f0-9]{64}$/);
  function absent() {
    assert.equal(k("get", "pod", name, "--ignore-not-found", "-o", "name").trim(), "");
    assert.equal(inode(`workspaces/${name}`), session);
  }
  absent();

  return async (edge, controllerPod, gatewayPod, { compatible = true, restore = false } = {}) => {
    function guard() {
      absent();
      assert.deepEqual(storage(), retained);
      for (const [service, pod] of [[backend, controllerPod], [gateway, gatewayPod]]) {
        const uid = pod.metadata.uid;
        assert.equal(holder(service), uid);
        assert.deepEqual(podsFor(service).filter(ready).map(p => p.metadata.uid), [uid]);
        assert.ok(endpoint(service, uid));
      }
    }
    const history = await parkHistory(parkId, guard, (id, signal) =>
      rpc({ ...edge, signal }, "status", id));
    assert.equal(history.state, "parked");
    assert.equal(history.revision, parked.revision);
    if (compatible) assert.deepEqual(history, parked);
    else assert.deepEqual(history, { ...parked, holdReason: "queue_unavailable" });
    const current = await rpc(edge, "status");
    assert.equal(current.state, "parked");
    assert.equal(current.operationId, parkId);
    assert.equal(current.revision, parked.revision);
    assert.equal(current.canPark, false);
    assert.equal(current.canRequeue, compatible);
    if (!compatible) assert.equal(current.holdReason, "queue_unavailable");
    else assert.equal(current.holdReason, undefined);
    bounded(Date.now() + 30_000, guard);
    if (!restore) return;

    const returnId = randomUUID();
    const accepted = await rpc(edge, "requeue", returnId, current.revision);
    assert.equal(accepted.state, "restoring", JSON.stringify(accepted));
    await until("explicit Requeue to restore the workspace", async () => {
      const status = await rpc(edge, "status", returnId);
      assert.ok(["restoring", "running"].includes(status.state));
      return status.state === "running";
    }, { retryErrors: false });
    const replacement = get("pod", name);
    assert.notEqual(replacement.metadata.uid, original.metadata.uid);
    assert.match(replacement.metadata.annotations["paseo.dev/parking-launch"], /^[a-f0-9]{64}$/);
    assert.ok(ready(replacement));
    assert.deepEqual(storage(), retained);
    assert.equal(inode(slot), session);
    assert.deepEqual(await exec(edge, "new", `cat ${file}`), { code: 0, stdout: "retained\n" });
    console.log("Kind kept the workspace parked across both rolls and restored its session only on explicit Requeue.");
  };
}

async function stopWorkspace(server, workspace) {
  const stopped = await call(server, "DELETE", path(workspace));
  assert.equal(stopped.status, 202, JSON.stringify(stopped.body));
  await until(`graceful retirement of ${workspace}`, () =>
    k("get", "pod", workspacePod(workspace), "--ignore-not-found", "-o", "name").trim() === "");
}

async function verifyManagedGatewayState() {
  const release = "managed";
  const deployment = `${release}-kubepools-gateway`;
  const claimName = `${deployment}-state`;
  const className = `${namespace}-gateway-rwx`;
  const volume = `/e2e/${namespace}/managed-routes`;
  onNode("sh", "-ec", `mkdir -p ${volume} && chown 1000:1000 ${volume}`);
  // The hostPath fixture supplies RWX access in kind without installing a cloud CSI driver.
  kubectlApply({ apiVersion: "storage.k8s.io/v1", kind: "StorageClass", metadata: { name: className },
    provisioner: "kubernetes.io/no-provisioner" });
  kubectlApply({ apiVersion: "v1", kind: "PersistentVolume", metadata: { name: className }, spec: {
    capacity: { storage: "1Gi" }, accessModes: ["ReadWriteMany"], storageClassName: className,
    persistentVolumeReclaimPolicy: "Retain", claimRef: { namespace, name: claimName },
    hostPath: { path: volume, type: "Directory" },
  } });

  const values = structuredClone(edge);
  delete values.gateway.serviceName;
  delete values.gateway.stateClaimName;
  delete values.gateway.rollingUpdate;
  values.gateway.stateStorage = { storageClassName: className };
  values.image = image;
  values.gateway.replicas = 0;
  helm("install", release, values);
  const claim = await until("the chart-created RWX claim while Gateway is at zero", () => {
    const pvc = get("pvc", claimName);
    return pvc.status?.phase === "Bound" && pvc;
  });
  assert.deepEqual(claim.spec.accessModes, ["ReadWriteMany"]);
  assert.equal(claim.metadata.annotations["helm.sh/resource-policy"], "keep");
  assert.equal(get("deployment", deployment).spec.strategy.type, "RollingUpdate");
  assert.equal(get("deployment", deployment).spec.replicas, 0);
  assert.deepEqual(podsFor(deployment), []);

  // A Lease-capable Deployment template is insufficient while an older Pod still exists.
  const legacyPod = "legacy-gateway-fixture";
  kubectlApply({ apiVersion: "v1", kind: "Pod", metadata: { name: legacyPod, namespace,
    labels: { "app.kubernetes.io/name": deployment } }, spec: {
    containers: [{ name: "legacy", image: fixtureImage, command: ["sleep", "120"] }],
  } });
  rejectUpgrade(release, values, /Lease-unaware Pod legacy-gateway-fixture still exists/);
  k("delete", "pod", legacyPod, "--grace-period=1");

  delete values.gateway.replicas;
  helm("upgrade", release, values);
  const first = await until("the chart-managed Gateway leader", () => active(deployment));
  values.gateway.drainGraceMs = 45_000;
  helm("upgrade", release, values);
  await until("a new Gateway leader on the same chart-managed claim", () => {
    const successor = active(deployment);
    return successor && successor.metadata.uid !== first.metadata.uid && successor;
  });
  assert.equal(get("pvc", claimName).metadata.uid, claim.metadata.uid);

  const swapped = structuredClone(values);
  swapped.gateway.stateStorage.claimName = "another-route-claim";
  rejectUpgrade(release, swapped, /Retire the existing state writers before switching/);
  kubectlApply({ apiVersion: "v1", kind: "PersistentVolumeClaim", metadata: { name: "legacy-route-claim", namespace }, spec: {
    accessModes: ["ReadWriteOncePod"], storageClassName: "", resources: { requests: { storage: "1Gi" } },
  } });
  const legacyClaim = get("pvc", "legacy-route-claim");
  swapped.gateway.replicas = 0;
  swapped.gateway.stateStorage.claimName = "legacy-route-claim";
  rejectUpgrade(release, swapped, /already exists with different ownership, storage class or access modes/);
  assert.equal(get("pvc", "legacy-route-claim").metadata.uid, legacyClaim.metadata.uid);
  assert.deepEqual(get("pvc", "legacy-route-claim").spec.accessModes, ["ReadWriteOncePod"]);
  console.log("Kind staged a retained chart-managed RWX claim at zero replicas, then started and rolled its Gateway without replacing the claim.");
}

// Isolate the historical reader test. A candidate workspace launch, even
// followed by Stop, can leave state that this old binary cannot interpret.
async function verifyCanonicalRollback() {
  const identities = () => ({
    claims: ["sessions", "worktrees", "routes"].map(claimIdentity),
    services: [backend, gateway].map((name) => get("service", name).metadata.uid),
  });
  const retainedRoutes = () => onNode("ls", `/e2e/${namespace}/routes`).trim().split("\n");
  const noJournal = () => assert.equal(onNode("ls", `/e2e/${namespace}/sessions/data`).split("\n")
    .some(entry => entry.startsWith("parking-")), false, "refuse an old reader on an extended store");

  async function stage(verb, source, binary) {
    const roll = async (release, name, values) => {
      const before = verb === "upgrade" && active(name).metadata.uid;
      helm(verb, release, { ...values, image: binary }, source);
      return until("the exclusive leader for " + name, () => {
        const pod = active(name);
        return pod && pod.metadata.uid !== before && pod.spec.containers[0].image === binary &&
          endpoint(name, pod.metadata.uid) && podsFor(name).every(({ metadata }) => metadata.uid !== before) && pod;
      });
    };
    await roll("standard", backend, initial);
    return forward(await roll("edge", gateway, edge), tls());
  }
  noJournal();
  const previous = await stage("install", rollbackChart, rollbackImage);
  const retained = identities();
  await until("a historical workspace", async () => (await call(previous, "PUT", path("long"), settings)).body.sandbox?.ready);
  assert.deepEqual(await exec(previous, "long", 'echo transcript > "$HOME/.claude/projects/rollout.jsonl"'), { code: 0, stdout: "" });
  await stopWorkspace(previous, "long");
  const routes = retainedRoutes();
  assert.deepEqual(routes, [digest(JSON.stringify(["operator", "long"])) + ".json"]);
  noJournal();

  // No candidate launch, claim or parking write is allowed in this window.
  initial.controller.rollingUpdate.bootstrap = false;
  edge.gateway.rollingUpdate.bootstrap = false;
  const candidate = await stage("upgrade", chart, image);
  await until("candidate access to the prior pool", async () => (await call(candidate, "GET", "/v1/gateway/profiles")).status === 200);
  assert.deepEqual(identities(), retained);
  assert.deepEqual(retainedRoutes(), routes);
  noJournal();
  const rolledBack = await stage("upgrade", rollbackChart, rollbackImage);
  await until("the historical workspace to resume after rollback", async () => {
    const response = await call(rolledBack, "PUT", path("long"), settings);
    return response.body.sandbox?.ready && !response.body.sandbox.deleting;
  });
  assert.equal(get("pod", workspacePod("long")).metadata.labels["app.kubernetes.io/managed-by"], "paseo-pool-controller");
  assert.deepEqual(await exec(rolledBack, "long", 'cat "$HOME/.claude/projects/rollout.jsonl"'), { code: 0, stdout: "transcript\n" });
  assert.deepEqual(identities(), retained);
  assert.deepEqual(retainedRoutes(), routes);
  console.log("Pre-write rollback preserved Service UIDs, claims, routes and the workspace transcript.");
}

async function verifyHandoff() {
  helm("install", "standard", initial);
  helm("install", "edge", edge);
  // A stale release must fail before either component can be upgraded.
  const staleBackend = structuredClone(initial);
  staleBackend.controller.manualParking = { enabled: false };
  rejectUpgrade("standard", staleBackend, /Removed manualParking/);
  const staleEdge = structuredClone(edge);
  staleEdge.gateway.principals.operator.manualParking = { new: "standard" };
  rejectUpgrade("edge", staleEdge, /Removed manualParking/);
  const previousBackend = await until("the bootstrap backend leader", () => active(backend));
  const previousGateway = await until("the bootstrap Gateway leader", () => active(gateway));
  initial.controller.rollingUpdate.bootstrap = false;
  edge.gateway.rollingUpdate.bootstrap = false;
  helm("upgrade", "standard", initial);
  // RWO placement becomes part of the Gateway Pod template. RWX does not
  // change its Pod template when switching the Deployment strategy.
  helm("upgrade", "edge", edge);
  const oldBackend = await until("the stamped rolling backend leader's Ready Service endpoint", () => {
    const pod = active(backend);
    return pod && pod.metadata.uid !== previousBackend.metadata.uid && endpoint(backend, pod.metadata.uid) && pod;
  });
  const oldGateway = await until("the Gateway leader's Ready Service endpoint", () => {
    const pod = active(gateway);
    return pod && pod.metadata.uid !== previousGateway.metadata.uid && endpoint(gateway, pod.metadata.uid) && pod;
  });
  const oldEdge = await forward(oldGateway, tls());
  await until("the initial workspace", async () => (await call(oldEdge, "PUT", path("long"), settings)).body.sandbox?.ready);
  const oldWorkspace = get("pod", workspacePod("long"));
  let started = false;
  const long = exec(oldEdge, "long", `printf 'started\\n'; echo transcript > "$HOME/.claude/projects/rollout.jsonl"; while [ ! -e /tmp/rollout-release ]; do sleep 0.1; done; printf 'finished\\n'`,
    (output) => { if (output.includes("started")) started = true; });
  await until("an active exec on the old Gateway and backend", () => started);

  initial.controller.pool.container.resources.limits.memory = "320Mi";
  helm("upgrade", "standard", initial);
  const newBackend = await until("the successor backend endpoint", () => {
    const pod = active(backend);
    return pod && pod.metadata.uid !== oldBackend.metadata.uid && endpoint(backend, pod.metadata.uid) && pod;
  });
  const protection = get("lease", `paseo-drain-${oldBackend.metadata.uid}`);
  assert.ok(JSON.parse(protection.metadata.annotations["paseo.dev/active-workspaces"]).includes(oldWorkspace.metadata.name));
  await until("the successor protecting the previous controller's active workspace", async () => {
    const response = await call(oldEdge, "PUT", path("long"), settings);
    assert.equal(response.status, 503, JSON.stringify(response.body));
    return response.headers[retryHeader] === "1" && /previous controller/.test(response.body.error);
  });
  assert.equal(get("pod", oldWorkspace.metadata.name).metadata.uid, oldWorkspace.metadata.uid);
  await until("a new workspace created by the successor backend", async () => (await call(oldEdge, "PUT", path("new"), settings)).body.sandbox?.ready);
  assert.equal(get("pod", workspacePod("new")).spec.containers.find(({ name }) => name === "main").resources.limits.memory, "320Mi");
  assert.equal(holder(backend), newBackend.metadata.uid);

  const checkParked = await parkAcrossRoll(oldEdge);
  const pending = jsonRequest(oldEdge, "PUT", path("contended"), settings, true);
  pending.result.catch(() => {});
  await delay(1_000);
  k("rollout", "restart", `deployment/${gateway}`);
  await until("the old Gateway refusing new work", async () => {
    const response = await call(oldEdge, "GET", "/v1/gateway/profiles");
    return response.status === 503 && response.headers[retryHeader] === "1";
  });
  assert.equal(holder(gateway), oldGateway.metadata.uid, "Gateway cannot hand off while its old request can still mutate the claim");
  assert.ok(podsFor(gateway).some((pod) => pod.metadata.uid !== oldGateway.metadata.uid && !ready(pod)));
  pending.release();
  assert.equal((await pending.result).status, 200);
  const newGateway = await until("the successor Gateway endpoint", () => {
    const pod = active(gateway);
    return pod && pod.metadata.uid !== oldGateway.metadata.uid && endpoint(gateway, pod.metadata.uid) && pod;
  });
  assert.equal(newGateway.spec.nodeName, oldGateway.spec.nodeName, "RWO Pods share the claim on the same node");
  assert.equal(newGateway.spec.containers[0].image, image);
  assert.deepEqual(newGateway.spec.containers[0].command, ["/paseo-gateway"]);
  const newEdge = await forward(newGateway, tls());
  await until("the successor seeing the held request's route", async () => (await call(newEdge, "GET", path("contended"))).body.sandbox?.ready);
  const routeFiles = onNode("ls", `/e2e/${namespace}/routes`).trim().split("\n");
  assert.equal(routeFiles.length, 3);
  assert.ok(routeFiles.every((name) => /^[0-9a-f]{64}\.json$/.test(name)));

  k("exec", oldWorkspace.metadata.name, "-c", "main", "--", "touch", "/tmp/rollout-release");
  assert.deepEqual(await long, { code: 0, stdout: "started\nfinished\n" });
  const held = await until("the previous controller drain to clear", async () => {
    const response = await call(newEdge, "PUT", path("long"), settings);
    return response.status === 503 && response.headers[retryHeader] === "1" ? false : response;
  });
  assert.equal(held.status, 409);
  assert.match(held.body.error, /restore the matching configuration/i);
  assert.equal(held.headers["retry-after"], undefined);
  assert.equal(held.headers[retryHeader], undefined);
  const unchanged = () => {
    const pod = get("pod", oldWorkspace.metadata.name);
    assert.equal(pod.metadata.uid, oldWorkspace.metadata.uid);
    assert.equal(pod.metadata.deletionTimestamp, undefined);
    assert.ok(ready(pod));
  };
  unchanged();
  await checkParked(newEdge, newBackend, newGateway);
  {
    // Restore the exact inputs of the retained writer. The parked workspace
    // created under 320Mi remains protected until its own inputs match.
    initial.controller.pool.container.resources.limits.memory = "256Mi";
    initial.controller.drainDeadlineMs = 12_000;
    helm("upgrade", "standard", initial);
    const deadlineBackend = await until("the deadline-enabled controller", () => {
      const pod = active(backend);
      return pod && pod.metadata.uid !== newBackend.metadata.uid && endpoint(backend, pod.metadata.uid) && pod;
    });
    await until("the workspace accepting exec on the deadline-enabled backend", async () => {
      const response = await call(newEdge, "PUT", path("long"), settings);
      if (!response.body.sandbox?.ready || response.body.sandbox.deleting) return false;
      const probe = await exec(newEdge, "long", "echo deadline-ready");
      return probe.code === 0 && probe.stdout === "deadline-ready\n";
    });
    unchanged();
    await checkParked(newEdge, deadlineBackend, newGateway, { compatible: false });
    console.log("Kind controller and Gateway rolling handoff preserved HTTP/2 exec and the session transcript.");
    const retainedPod = get("pod", workspacePod("long"));
    const interrupted = (await until("an attached exec on the deadline-enabled controller", async () => {
      let attached;
      const started = new Promise((resolve) => { attached = resolve; });
      const running = exec(newEdge, "long", "echo deadline-started; sleep 180",
        (output) => { if (output.includes("deadline-started")) attached(); });
      const result = await Promise.race([
        started.then(() => ({ running })),
        running.then(() => ({ error: new Error("Held exec exited before its start marker") }), (error) => ({ error })),
        delay(20_000, undefined, { ref: false }).then(() => ({ error: new Error("Held exec missed its start marker") })),
      ]);
      if (result.error instanceof RolloutRefusal) return false;
      return result;
    }));
    if (interrupted.error) throw interrupted.error;
    const rolloutStarted = Date.now();
    k("rollout", "restart", `deployment/${backend}`);
    const afterDrain = await until("a ready successor holding leadership during the deadline drain", () => {
      const pod = active(backend);
      return pod && pod.metadata.uid !== deadlineBackend.metadata.uid && endpoint(backend, pod.metadata.uid) && pod;
    });
    const interruptedExit = await Promise.race([
      interrupted.running.then(({ code }) => code, () => 255),
      delay(45_000, undefined, { ref: false }).then(() => { throw new Error("Controller missed its drain deadline"); }),
    ]);
    assert.notEqual(interruptedExit, 0, "the held exec was interrupted at the deadline");
    assert.ok(Date.now() - rolloutStarted >= initial.controller.drainDeadlineMs, "the controller honored its drain deadline");
    await until("the old controller to exit at its deadline", () =>
      podsFor(backend).every(({ metadata }) => metadata.uid !== deadlineBackend.metadata.uid));
    assert.equal(get("pod", workspacePod("long")).metadata.uid, retainedPod.metadata.uid);
    const afterDeadline = await until("the successor to clear its cached drain record and accept exec", async () =>
      exec(newEdge, "long", 'cat "$HOME/.claude/projects/rollout.jsonl"'));
    assert.deepEqual(afterDeadline, { code: 0, stdout: "transcript\n" });
    console.log("The controller drain deadline cut off the held exec and preserved its workspace pod.");
    initial.controller.pool.container.resources.limits.memory = "320Mi";
    helm("upgrade", "standard", initial);
    const compatible = await until("the original parked workspace settings", () => {
      const pod = active(backend);
      return pod && pod.metadata.uid !== afterDrain.metadata.uid && endpoint(backend, pod.metadata.uid) && pod;
    });
    await checkParked(newEdge, compatible, newGateway, { restore: true });
    unchanged();
  }
  await verifyManagedGatewayState();
  const swappedBackend = structuredClone(initial);
  swappedBackend.controller.sessionStorage.claimName = "another-session-claim";
  swappedBackend.controller.sessionStorage.accessMode = "ReadWriteMany";
  rejectUpgrade("standard", swappedBackend, /Retire the existing state writers before switching/);
}

try {
  if (candidateVersion) {
    const version = /^version: (.+)$/m.exec(run("helm", ["show", "chart", chart]))?.[1];
    assert.equal(version, candidateVersion, "Candidate Helm chart version differs from the requested release.");
  }
  assert.equal(run("kubectl", ["--kubeconfig", kubeconfig, "config", "current-context"]).trim(),
    `kind-${node.replace(/-control-plane(?:\d+)?$/, "")}`, "The fixture requires its matching disposable kind context.");
  provision();
  if (rollbackChart) await verifyCanonicalRollback();
  else await verifyHandoff();
} finally {
  for (const session of sessions) session.destroy();
  await closeChildren(children).catch(error => {
    console.error("Fixture child cleanup failed", error.message);
    process.exitCode = 1;
  });
  rmSync(temp, { recursive: true, force: true });
}

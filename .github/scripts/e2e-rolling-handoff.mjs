// Run against a disposable kind cluster with the controller and workspace images loaded.
// E2E_FORWARD_FROM_LEGACY=1 uses the rollback chart/image as the migration source.
// E2E_CANDIDATE_CHART and E2E_CANDIDATE_VERSION select and verify an unpublished chart.
import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { createHash, randomBytes } from "node:crypto";
import { once } from "node:events";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { connect } from "node:http2";
import { request } from "node:https";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { poll, rolloutRefusal, sandboxReady, stopForRollback, watchForward, writeOnce, writerProtected } from "./rolling-forward.mjs";
import { setTimeout as delay } from "node:timers/promises";
import { sandboxName } from "./sandbox-fixtures.mjs";

const [kubeconfig, node, image] = process.argv.slice(2);
assert.ok(kubeconfig && node && image, "Expected the kind kubeconfig, node container, and controller image.");
const namespace = process.env.E2E_NAMESPACE ?? "rolling-handoff";
const fixtureImage = process.env.E2E_FIXTURE_IMAGE ?? "node:22-bookworm-slim";
assert.match(namespace, /^[a-z0-9-]+$/);
const backend = "standard-sandbox-controller";
const gateway = "edge-sandbox-gateway";
const chart = process.env.E2E_CANDIDATE_CHART ?? "charts/paseo-sandboxes";
const candidateVersion = process.env.E2E_CANDIDATE_VERSION;
const nodeGatewayChart = process.env.E2E_NODE_GATEWAY_CHART;
const nodeGatewayImage = process.env.E2E_NODE_GATEWAY_IMAGE;
assert.equal(Boolean(nodeGatewayChart), Boolean(nodeGatewayImage), "Set both the v0.8.20 Node Gateway chart and image, or neither.");
const rollbackChart = process.env.E2E_ROLLBACK_CHART;
const rollbackImage = process.env.E2E_ROLLBACK_IMAGE;
const forwardFromLegacy = process.env.E2E_FORWARD_FROM_LEGACY === "1";
assert.equal(Boolean(rollbackChart), Boolean(rollbackImage), "Set both the rollback chart and image, or neither.");
assert.ok(!forwardFromLegacy || rollbackChart, "The forward migration needs the legacy chart and image.");
assert.ok(!forwardFromLegacy || !nodeGatewayChart, "Run the legacy migration and mixed runtime as separate fixtures.");
const containerRuntime = process.env.E2E_CONTAINER_RUNTIME ?? "docker";
const root = "/home/paseo/worktrees/checkout";
const identity = "gateway.rolling-handoff.test";
const token = randomBytes(32).toString("base64url");
const digest = (value) => createHash("sha256").update(value).digest("hex");
const auth = { authorization: `Bearer ${token}` };
const forwards = [];
const sessions = [];
const temp = mkdtempSync(join(tmpdir(), "rolling-handoff-"));
const retryHeader = "x-paseo-rollout-retry";

function run(command, args, input) {
  const result = spawnSync(command, args, { input, encoding: "utf8", timeout: 90_000 });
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
    mkdir -p /e2e/${namespace}/sessions/data /e2e/${namespace}/routes /e2e/${namespace}/legacy-routes /e2e/${namespace}/worktrees/checkout
    chown 10001:1000 /e2e/${namespace}/sessions/data
    chmod 2700 /e2e/${namespace}/sessions/data
    chown -R 1000:1000 /e2e/${namespace}/routes /e2e/${namespace}/legacy-routes /e2e/${namespace}/worktrees
  `);
  const claims = [["sessions", "ReadWriteMany"], ["routes", forwardFromLegacy ? "ReadWriteMany" : "ReadWriteOnce"], ["worktrees", "ReadWriteMany"]];
  if (forwardFromLegacy) claims.push(["legacy-routes", "ReadWriteOncePod"]);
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
    principals: { operator: { gatewayIdentity: identity, profiles: ["standard"] } },
    sandbox: {
      mcpRelay: { upstreamURL: `https://relay.${namespace}.svc:8443/mcp/agents`, caSecretName: "ca" },
      worktree: { claimName: "worktrees", basePath: "/home/paseo/worktrees", pathDepth: 1 },
      idleMinutes: 0, container: { securityContext: { runAsNonRoot: true, runAsUser: 1000, runAsGroup: 1000 } },
    },
    profile: { id: "standard", container: { resources: { limits: { memory: "256Mi" } } } },
  },
};
const edge = {
  installation: { role: "gateway" }, image: nodeGatewayImage ?? image, namespace: { create: false }, gateway: {
    tlsSecretName: "gateway-serving", credentialsSecretName: "gateway-client", clientIdentity: identity, stateClaimName: "routes",
    rollingUpdate: { enabled: true, bootstrap: true }, drainGraceMs: 60_000,
    backends: { standard: { url: `https://${backend}.${namespace}.svc` } },
    principals: { operator: { tokenSha256: digest(token), profiles: ["standard"], backendPrincipals: { standard: "operator" } } },
  },
};

function rejectUpgrade(name, values, failure) {
  const result = spawnSync("helm", ["--kubeconfig", kubeconfig, "upgrade", name, chart, "-n", namespace,
    "--reset-values", "--dry-run=server", "-f", "-"], { input: JSON.stringify(values), encoding: "utf8", timeout: 90_000 });
  if (result.error) throw result.error;
  assert.notEqual(result.status, 0, `Helm accepted a forbidden change to ${name}`);
  assert.match(result.stderr, failure);
}

async function until(description, check) {
  return poll(description, check, 90_000, 250);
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
  const server = await watchForward(child, pod, opts);
  forwards.push(server);
  return server;
}

function jsonRequest({ port, tls }, method, path, body, hold = false) {
  let req;
  const result = new Promise((resolve, reject) => {
    const data = body && JSON.stringify(body);
    req = request({ host: "127.0.0.1", port, method, path, agent: false, ...tls, headers: {
      ...auth, ...(data && { "content-type": "application/json", "content-length": Buffer.byteLength(data) }),
    } }, async (response) => {
      try {
        const chunks = [];
        for await (const chunk of response) chunks.push(chunk);
        resolve({ status: response.statusCode, headers: response.headers, body: JSON.parse(Buffer.concat(chunks).toString()) });
      } catch (error) { reject(error); }
    });
    req.on("error", reject);
    req.setTimeout(60_000, () => req.destroy(new Error("request timed out")));
    if (hold) req.write(data.slice(0, -1));
    else req.end(data);
  });
  return { result, release: () => req.end("}") };
}
function call(server, method, path, data, identity) {
  const send = () => jsonRequest(server, method, path, data).result;
  return method === "GET" ? send() : writeOnce(method, path, send, identity);
}
const path = (workspace) => `/v1/gateway/sandboxes/${workspace}`;
const settings = { profile: "standard", privileged: false, root, git: { layout: "none" } };

const current = (workspace) => ({ currentUid: () => get("pod", workspacePod(workspace)).metadata.uid });
const legacy = { legacy: true };

// Keep the first non-retiring UID across polls. Only an explicit replacement may switch writers.
function launch(server, workspace, identity = current(workspace)) {
  const expected = { ...identity };
  return async () => {
    const response = await call(server, "PUT", path(workspace), settings, expected);
    const sandbox = response.body.sandbox;
    if (response.ready) return sandbox;
    if (sandbox && !sandbox.deleting && !response.body.pending) expected.heldUid = sandbox.podUid;
    return false;
  };
}

function exec(server, workspace, script, onOutput = () => {}) {
  const { port, tls } = server;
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
const workspacePod = (workspace) => sandboxName("operator", `gw-${digest(JSON.stringify([digest(JSON.stringify(["operator", workspace])), "standard"]))}`, backend);
const tls = () => ({ ca: readFileSync(file("ca.crt")), servername: "localhost" });

function legacyValues() {
  const backendValues = structuredClone(initial);
  backendValues.image = rollbackImage;
  delete backendValues.controller.rollingUpdate;
  delete backendValues.controller.drainGraceMs;
  const gatewayValues = structuredClone(edge);
  gatewayValues.image = rollbackImage;
  delete gatewayValues.gateway.rollingUpdate;
  delete gatewayValues.gateway.drainGraceMs;
  if (forwardFromLegacy) gatewayValues.gateway.stateClaimName = "legacy-routes";
  return { backendValues, gatewayValues };
}

function claimIdentity(name) {
  const claim = get("pvc", name);
  return { uid: claim.metadata.uid, volume: claim.spec.volumeName };
}

function routeChecksums(claim) {
  return onNode("sh", "-ec", `cd /e2e/${namespace}/${claim} && sha256sum -- *.json`).trim().split("\n").sort();
}

function copyRouteState(from, to, { copyBack = false } = {}) {
  assert.ok(podsFor(gateway).length === 0 && podsFor(backend).length === 0, "All storage writers must be stopped before copying state.");
  const files = (claim) => onNode("ls", `/e2e/${namespace}/${claim}`).trim().split("\n").filter(Boolean);
  const destination = files(to);
  if (copyBack) {
    const source = new Set(files(from));
    assert.ok(destination.every((name) => source.has(name)), "The reverse-copy fixture must have no stale route files.");
  } else {
    assert.deepEqual(destination, [], "The migration destination must be empty.");
  }
  onNode("cp", "-a", `/e2e/${namespace}/${from}/.`, `/e2e/${namespace}/${to}/`);
  assert.deepEqual(routeChecksums(to), routeChecksums(from));
}

async function fenceDeployments() {
  k("scale", `deployment/${gateway}`, `deployment/${backend}`, "--replicas=0");
  try {
    await until("the controller and Gateway processes to finish", () =>
      podsFor(backend).length === 0 && podsFor(gateway).length === 0);
  } catch (error) {
    const remaining = [...podsFor(backend), ...podsFor(gateway)].map(({ metadata, status }) => ({
      name: metadata.name, uid: metadata.uid, deletionTimestamp: metadata.deletionTimestamp,
      phase: status?.phase, containers: status?.containerStatuses?.map(({ name, state }) => ({ name, state })),
    }));
    console.error("Pods still present at the maintenance fence:", JSON.stringify(remaining));
    throw error;
  }
  k("delete", `deployment/${gateway}`, `deployment/${backend}`, "--cascade=foreground");
}

async function stageSessionGuard(values, selectedChart) {
  const render = (template) => run("helm", ["--kubeconfig", kubeconfig, "template", "standard",
    selectedChart, "-n", namespace, "-f", "-", "--show-only", template], JSON.stringify(values));
  const guard = render("templates/session-admission.yaml");
  const deployed = run("kubectl", ["--kubeconfig", kubeconfig, "-n", namespace, "apply", "-f", "-", "-o", "name"], guard);
  const policy = deployed.split("\n").find((name) => name.startsWith("validatingadmissionpolicy."));
  assert.ok(policy);
  await until("the target session guard has no CEL warnings", () => {
    const current = get(policy);
    return current.status?.observedGeneration === current.metadata.generation &&
      current.status?.typeChecking && (current.status.typeChecking.expressionWarnings ?? []).length === 0;
  });
  const rawJob = render("templates/session-bootstrap.yaml");
  const job = JSON.parse(run("kubectl", ["--kubeconfig", kubeconfig, "-n", namespace, "create", "-f", "-",
    "--dry-run=client", "-o", "json"], rawJob));
  const probe = {
    apiVersion: "v1", kind: "Pod", metadata: {
      name: "paseo-bootstrap-policy-proof", namespace,
      ownerReferences: [{apiVersion:"batch/v1", kind:"Job", name:job.metadata.name,
        uid:"3bb88083-a82b-4adc-8f02-d2063b0a735f", controller:true}],
    }, spec: job.spec.template.spec,
  };
  const submit = (pod) => spawnSync("kubectl", ["--kubeconfig", kubeconfig, "-n", namespace,
    "create", "--dry-run=server", "--as", "system:serviceaccount:kube-system:job-controller",
    "-f", "-", "-o", "name"], {input: JSON.stringify(pod), encoding: "utf8", timeout: 10_000});
  const wrongCommand = structuredClone(probe);
  wrongCommand.spec.containers[0].command = ["/wrong-bootstrap-command"];
  await until("the exact bootstrap shape is admitted while a different command is denied", () => {
    const positive = submit(probe);
    const negative = submit(wrongCommand);
    if (positive.error || negative.error) throw positive.error ?? negative.error;
    if (positive.status !== 0 && positive.stderr.includes("ValidatingAdmissionPolicy")) return false;
    if (positive.status !== 0) throw new Error(positive.stderr);
    return negative.status !== 0 && negative.stderr.includes("ValidatingAdmissionPolicy");
  });
}

async function stopWorkspace(server, workspace) {
  const stopped = await call(server, "DELETE", path(workspace));
  assert.equal(stopped.status, 202, JSON.stringify(stopped.body));
  await until(`graceful retirement of ${workspace}`, () =>
    k("get", "pod", workspacePod(workspace), "--ignore-not-found", "-o", "name").trim() === "");
}

async function startLegacyForwardFixture() {
  const { backendValues, gatewayValues } = legacyValues();
  helm("install", "standard", backendValues, rollbackChart);
  await until("the legacy controller", () => podsFor(backend).find(ready));
  helm("install", "edge", gatewayValues, rollbackChart);
  const legacyGateway = await until("the legacy Gateway", () => podsFor(gateway).find(ready));
  const legacyEndpoint = await forward(legacyGateway, tls());
  await until("a legacy sandbox with a stored route", launch(legacyEndpoint, "long", legacy));
  const recorded = await exec(legacyEndpoint, "long", `printf 'legacy transcript\\n' > "$HOME/.claude/projects/pre-migration.jsonl"`);
  assert.deepEqual(recorded, { code: 0, stdout: "" });
  await stopWorkspace(legacyEndpoint, "long");
  const identities = ["sessions", "legacy-routes", "routes"].map(claimIdentity);
  await fenceDeployments();
  copyRouteState("legacy-routes", "routes");
  return identities;
}

async function verifyForwardMigration(currentGateway, identities) {
  const currentEdge = await forward(currentGateway, tls());
  assert.deepEqual(["sessions", "legacy-routes", "routes"].map(claimIdentity), identities);
  assert.deepEqual(routeChecksums("routes"), routeChecksums("legacy-routes"));
  // The migrated-route proof depends on backend profile discovery. Confirm
  // routing from this Gateway before probing the route, without creating it.
  await until("the Gateway to discover the standard profile from its backend", async () => {
    const response = await call(currentEdge, "GET", "/v1/gateway/profiles");
    if (rolloutRefusal(response)) return false;
    assert.equal(response.status, 200, JSON.stringify(response.body));
    assert.ok(Array.isArray(response.body.profiles));
    return response.body.profiles.some(({ id, controller }) => id === settings.profile && controller === "standard");
  });
  // Every attempt is read-only and the route must still produce an exact
  // profile-mismatch refusal. A rollout retry means the probe has not run yet.
  await until("the copied route to reject an incompatible profile", async () => {
    const { port, tls: credentials } = currentEdge;
    const session = connect(`https://127.0.0.1:${port}`, credentials);
    try {
      const stream = session.request({ ":method": "POST", ":path": path("long") + "/exec", ...auth,
        "x-paseo-sandbox-api": "2", "x-paseo-sandbox-profile": "different-profile" });
      stream.setTimeout(45_000, () => stream.destroy(new Error("Migrated route probe timed out after Gateway profile discovery succeeded.")));
      stream.end();
      const [headers] = await once(stream, "response");
      const chunks = [];
      for await (const chunk of stream) chunks.push(chunk);
      const body = JSON.parse(Buffer.concat(chunks).toString());
      const status = headers[":status"];
      const retry = headers[retryHeader];
      const details = JSON.stringify({ gateway: currentGateway.metadata.name, status, retry, body });
      if (rolloutRefusal({ status, headers, body })) {
        console.log("Migrated route probe received a rollout retry:", details);
        return false;
      }
      return { status, body, details };
    } finally { session.destroy(); }
  }).then(({ status, body, details }) => {
    assert.equal(status, 409, details);
    assert.match(body.error, /profile changed/i, details);
  });
  await until("the migrated workspace to resume", launch(currentEdge, "long"));
  assert.deepEqual(await exec(currentEdge, "long", 'cat "$HOME/.claude/projects/pre-migration.jsonl"'),
    { code: 0, stdout: "legacy transcript\n" });
  console.log(`Kind forward migration from v0.8.19 to ${candidateVersion ?? "the candidate"} preserved the stored route, both route claims and the workspace transcript.`);
}

async function verifyManagedGatewayState() {
  const release = "managed";
  const deployment = `${release}-sandbox-gateway`;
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

async function verifyMaintenanceRollback(routeFiles, expectedGateway) {
  const claims = () => (forwardFromLegacy ? ["sessions", "legacy-routes", "routes"] : ["sessions", "routes"]).map(claimIdentity);
  const existingClaims = claims();
  await stopForRollback(expectedGateway, {
    active: () => active(gateway), endpoint: (uid) => endpoint(gateway, uid),
    open: (pod) => forward(pod, tls()), call, stop: stopWorkspace,
  });
  // Stop accepting launches, then wait for all current and draining Pods before starting any
  // Lease-unaware binaries on the same claims. This is native kind, with no translated vCluster Pods.
  await fenceDeployments();
  if (forwardFromLegacy) copyRouteState("routes", "legacy-routes", { copyBack: true });
  const { backendValues, gatewayValues } = legacyValues();

  // The target bootstrap is a pre-upgrade hook, so Helm has not updated the guard yet.
  await stageSessionGuard(backendValues, rollbackChart);
  helm("upgrade", "standard", backendValues, rollbackChart);
  await until("the v0.8.19 controller", () => podsFor(backend).find(ready));
  helm("upgrade", "edge", gatewayValues, rollbackChart);
  const oldVersion = await until("the v0.8.19 Gateway", () => podsFor(gateway).find(ready));
  assert.equal(oldVersion.spec.serviceAccountName, "default");
  const rolledBack = await forward(oldVersion, tls());
  await until("the workspace to resume after maintenance rollback", launch(rolledBack, "long", legacy));
  assert.deepEqual(await exec(rolledBack, "long", 'cat "$HOME/.claude/projects/rollout.jsonl"'), { code: 0, stdout: "transcript\n" });
  if (forwardFromLegacy) {
    assert.deepEqual(await exec(rolledBack, "long", 'cat "$HOME/.claude/projects/pre-migration.jsonl"'),
      { code: 0, stdout: "legacy transcript\n" });
    assert.deepEqual(routeChecksums("legacy-routes"), routeChecksums("routes"));
  }
  assert.deepEqual(claims(), existingClaims);
  assert.deepEqual(onNode("ls", `/e2e/${namespace}/routes`).trim().split("\n"), routeFiles);
  rejectUpgrade("standard", initial, /configured without Lease leadership/);
  rejectUpgrade("edge", edge, /configured without Lease leadership/);
  console.log("Kind maintenance rollback to v0.8.19 preserved both claims, routes and the workspace transcript.");
}

try {
  if (candidateVersion) {
    const version = /^version: (.+)$/m.exec(run("helm", ["show", "chart", chart]))?.[1];
    assert.equal(version, candidateVersion, "Candidate Helm chart version differs from the requested release.");
  }
  assert.equal(run("kubectl", ["--kubeconfig", kubeconfig, "config", "current-context"]).trim(),
    `kind-${node.replace(/-control-plane(?:\d+)?$/, "")}`, "The fixture requires its matching disposable kind context.");
  provision();
  const legacyIdentities = forwardFromLegacy ? await startLegacyForwardFixture() : null;
  const bootstrap = forwardFromLegacy ? "upgrade" : "install";
  if (forwardFromLegacy) await stageSessionGuard(initial, chart);
  helm(bootstrap, "standard", initial);
  helm(bootstrap, "edge", edge, nodeGatewayChart ?? chart);
  const previousBackend = await until("the bootstrap backend leader", () => active(backend));
  const previousGateway = await until("the bootstrap Gateway leader", () => active(gateway));
  initial.controller.rollingUpdate.bootstrap = false;
  edge.gateway.rollingUpdate.bootstrap = false;
  helm("upgrade", "standard", initial);
  // RWO placement becomes part of the Gateway Pod template. RWX does not
  // change its Pod template when switching the Deployment strategy.
  helm("upgrade", "edge", edge, nodeGatewayChart ?? chart);
  const oldBackend = await until("the stamped rolling backend leader's Ready Service endpoint", () => {
    const pod = active(backend);
    const previousRetired = !forwardFromLegacy || podsFor(backend).every(({ metadata }) => metadata.uid !== previousBackend.metadata.uid);
    return pod && pod.metadata.uid !== previousBackend.metadata.uid && previousRetired && endpoint(backend, pod.metadata.uid) && pod;
  });
  const oldGateway = await until("the Gateway leader's Ready Service endpoint", () => {
    const pod = active(gateway);
    return pod && (forwardFromLegacy || pod.metadata.uid !== previousGateway.metadata.uid) && endpoint(gateway, pod.metadata.uid) && pod;
  });
  if (legacyIdentities) await verifyForwardMigration(oldGateway, legacyIdentities);
  const oldEdge = await forward(oldGateway, tls());
  const launched = await until("the initial sandbox", launch(oldEdge, "long"));
  const oldWorkspace = get("pod", workspacePod("long"));
  assert.equal(launched.podUid, oldWorkspace.metadata.uid);
  let started = false;
  const long = exec(oldEdge, "long", `printf 'started\\n'; echo transcript > "$HOME/.claude/projects/rollout.jsonl"; while [ ! -e /tmp/rollout-release ]; do sleep 0.1; done; printf 'finished\\n'`,
    (output) => { if (output.includes("started")) started = true; });
  await until("an active exec on the old Gateway and backend", () => started);

  initial.controller.profile.container.resources.limits.memory = "320Mi";
  helm("upgrade", "standard", initial);
  const newBackend = await until("the successor backend endpoint", () => {
    const pod = active(backend);
    return pod && pod.metadata.uid !== oldBackend.metadata.uid && endpoint(backend, pod.metadata.uid) && pod;
  });
  const protection = get("lease", `paseo-drain-${oldBackend.metadata.uid}`);
  assert.ok(JSON.parse(protection.metadata.annotations["paseo.dev/active-workspaces"]).includes(oldWorkspace.metadata.name));
  await until("the successor protecting the previous controller's active workspace", async () => {
    const response = await call(oldEdge, "PUT", path("long"), settings, current("long"));
    return writerProtected(response);
  });
  assert.equal(get("pod", oldWorkspace.metadata.name).metadata.uid, oldWorkspace.metadata.uid);
  await until("a new sandbox created by the successor backend", launch(oldEdge, "new"));
  assert.equal(get("pod", workspacePod("new")).spec.containers.find(({ name }) => name === "main").resources.limits.memory, "320Mi");
  assert.equal(holder(backend), newBackend.metadata.uid);

  const pending = jsonRequest(oldEdge, "PUT", path("contended"), settings, true);
  pending.result.catch(() => {});
  await delay(1_000);
  if (nodeGatewayChart) {
    edge.image = image;
    helm("upgrade", "edge", edge);
  } else {
    k("rollout", "restart", `deployment/${gateway}`);
  }
  await until("the old Gateway refusing new work", async () => {
    const response = await call(oldEdge, "GET", "/v1/gateway/profiles");
    if (rolloutRefusal(response)) return true;
    assert.equal(response.status, 200);
    assert.ok(Array.isArray(response.body.profiles));
    return false;
  });
  assert.equal(holder(gateway), oldGateway.metadata.uid, "Gateway cannot hand off while its old request can still mutate the claim");
  assert.ok(podsFor(gateway).some((pod) => pod.metadata.uid !== oldGateway.metadata.uid && !ready(pod)));
  pending.release();
  const held = await writeOnce("PUT", path("contended"), () => pending.result, current("contended"));
  assert.equal(held.status, 200);
  const contended = { ...current("contended"), heldUid: held.body.sandbox.podUid, read: true };
  const newGateway = await until("the successor Gateway endpoint", () => {
    const pod = active(gateway);
    return pod && pod.metadata.uid !== oldGateway.metadata.uid && endpoint(gateway, pod.metadata.uid) && pod;
  });
  if (!forwardFromLegacy) assert.equal(newGateway.spec.nodeName, oldGateway.spec.nodeName, "RWO Pods share the claim on the same node");
  assert.equal(newGateway.spec.containers[0].image, image);
  assert.deepEqual(newGateway.spec.containers[0].command, ["/paseo-gateway"]);
  const newEdge = await forward(newGateway, tls());
  await until("the successor seeing the held request's route", async () => sandboxReady(await call(newEdge, "GET", path("contended")), contended));
  const routeFiles = onNode("ls", `/e2e/${namespace}/routes`).trim().split("\n");
  assert.equal(routeFiles.length, 3);
  assert.ok(routeFiles.every((name) => /^[0-9a-f]{64}\.json$/.test(name)));

  k("exec", oldWorkspace.metadata.name, "-c", "main", "--", "touch", "/tmp/rollout-release");
  assert.deepEqual(await long, { code: 0, stdout: "started\nfinished\n" });
  await until("the drained workspace being replaced",
    launch(newEdge, "long", { ...current("long"), replacing: oldWorkspace.metadata.uid }));
  assert.deepEqual(await exec(newEdge, "long", 'cat "$HOME/.claude/projects/rollout.jsonl"'), { code: 0, stdout: "transcript\n" });
  console.log("Kind controller and Gateway rolling handoff preserved HTTP/2 exec and the session transcript.");
  let rollbackGateway = newGateway;
  if (nodeGatewayChart) {
    let goStreamStarted = false;
    const goStream = exec(newEdge, "long",
      "printf 'go-started\\n'; while [ ! -e /tmp/go-rollout-release ]; do sleep 0.1; done; printf 'go-finished\\n'",
      (output) => { if (output.includes("go-started")) goStreamStarted = true; });
    await until("an attached stream on the Go Gateway", () => goStreamStarted);
    edge.image = nodeGatewayImage;
    helm("upgrade", "edge", edge, nodeGatewayChart);
    const nodeGateway = await until("the Node Gateway after rolling back from Go", () => {
      const pod = active(gateway);
      return pod && pod.metadata.uid !== newGateway.metadata.uid && endpoint(gateway, pod.metadata.uid) && pod;
    });
    assert.equal(nodeGateway.spec.containers[0].image, nodeGatewayImage);
    assert.deepEqual(nodeGateway.spec.containers[0].command, ["node"]);
    rollbackGateway = nodeGateway;
    const rollbackEdge = await forward(nodeGateway, tls());
    k("exec", workspacePod("long"), "-c", "main", "--", "touch", "/tmp/go-rollout-release");
    assert.deepEqual(await goStream, { code: 0, stdout: "go-started\ngo-finished\n" });
    assert.equal(sandboxReady(await call(rollbackEdge, "GET", path("contended")), contended), true);
    assert.deepEqual(await exec(rollbackEdge, "long", 'cat "$HOME/.claude/projects/rollout.jsonl"'), { code: 0, stdout: "transcript\n" });
    console.log("Kind rolled Node Gateway to Go and back without losing routes or session state.");
  }
  await verifyManagedGatewayState();
  const swappedBackend = structuredClone(initial);
  swappedBackend.controller.sessionStorage.claimName = "another-session-claim";
  swappedBackend.controller.sessionStorage.accessMode = "ReadWriteMany";
  rejectUpgrade("standard", swappedBackend, /Retire the existing state writers before switching/);
  if (rollbackChart) await verifyMaintenanceRollback(routeFiles, rollbackGateway);
} finally {
  for (const session of sessions) session.destroy();
  await Promise.all(forwards.map((server) => server.close()));
  rmSync(temp, { recursive: true, force: true });
}

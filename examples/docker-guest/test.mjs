// Run against a disposable cluster using an administrator kubeconfig.
// The test installs admission policy and RBAC. Every Pod request is a dry-run.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { setTimeout } from "node:timers/promises";
import { fileURLToPath } from "node:url";
import { buildPod } from "../../.github/scripts/workspace-fixtures.mjs";

const [kubeconfig, mode] = process.argv.slice(2);
const renderOnly = kubeconfig === "--render-only";
const generated = renderOnly || mode === "--chart";
if (!kubeconfig) throw new Error("Pass the kubeconfig for a disposable Kubernetes cluster.");

const fixturePrefix = process.env.E2E_FIXTURE_PREFIX ?? "";
assert.match(fixturePrefix, /^(?:[a-z][a-z0-9-]{0,18}[a-z0-9]|[a-z])?$/);
const baseGuest = generated ? "paseo-chart-guest" : "paseo-docker-guest";
const guest = fixturePrefix ? `${fixturePrefix}-${baseGuest}` : baseGuest;
const standard = guest + "-standard";
const release = generated ? "guest-fixture" : "paseo-docker";
const controller = release + "-pool-controller";
const identity = `system:serviceaccount:${guest}:${controller}`;
const replicasetController = "system:serviceaccount:kube-system:replicaset-controller";

function kubectl(args, { input, denied } = {}) {
  const result = spawnSync("kubectl", ["--kubeconfig", kubeconfig, "--request-timeout=10s", ...args], { input, encoding: "utf8" });
  if (result.error) throw result.error;
  if (denied) {
    assert.notEqual(result.status, 0, result.stdout);
    assert.match(result.stderr, denied);
  } else {
    assert.equal(result.status, 0, result.stderr);
  }
  return result.stdout;
}

// Applying and deleting admission resources can return before the evaluator sees the change.
async function eventually(check) {
  const deadline = Date.now() + 10_000;
  for (;;) {
    try {
      check();
      return;
    } catch (error) {
      if (Date.now() >= deadline) throw error;
      await setTimeout(250);
    }
  }
}

const image = (name, digit) => `registry.example.invalid/${name}@sha256:${digit.repeat(64)}`;
// Every workspace carries the MCP relay. These values match the static example guard.
const mcpRelay = {
  upstreamURL: "https://mcp.internal.example/mcp/agents", caSecretName: "paseo-mcp-ca",
  image: image("paseo-controller", "1"),
};
const relaySetting = { upstreamURL: mcpRelay.upstreamURL, caSecretName: mcpRelay.caSecretName };
const pool = {
  mcpRelay,
  image: image("paseo-workspace", "2"),
  worktree: { claimName: "docker-worktrees", basePath: "/shared/worktrees", subPath: "worktrees" },
  repository: { claimName: "docker-repositories", basePath: "/shared/repositories", subPath: "repositories" },
  docker: { enabled: true, image: image("docker-dind", "3"), sizeLimit: "10Gi" },
  podSpec: { serviceAccountName: "default" },
};
const sessionStorage = { claimName: "paseo-workspace-sessions", accessMode: "ReadWriteMany" };
const withSessionStorage = (spec) => ({
  ...spec,
  container: { ...spec.container, securityContext: { runAsUser: 1000, runAsGroup: 1000 } },
  sessionPersistence: {
    ...sessionStorage, gid: 1000,
    harnesses: { claude: { configDir: "/home/paseo/.claude" }, codex: { configDir: "/home/paseo/.codex" } },
  },
});
const poolName = generated ? "guest" : "docker";
Object.assign(pool, withSessionStorage(pool));
if (generated) {
  Object.assign(pool.worktree, { claimName: "fixture-worktree", basePath: "/fixture/trees", subPath: "nested/worktrees" });
  Object.assign(pool.repository, { claimName: "fixture-repository", basePath: "/fixture/repos", subPath: "nested/repos" });
  Object.assign(pool.docker, { socketGroup: 1000, storageDriver: "overlay2", sizeLimit: "5Gi" });
}
const gitPath = pool.repository.basePath + "/example/.git";
const pod = (gitDir, spec = pool, git = gitDir ? { layout: "linked", admin: "example" } : { layout: "none" }, name = poolName) =>
  buildPod("workspace-" + "0".repeat(32), "testing", name, spec,
  { root: pool.worktree.basePath + "/example", gitDir, git },
  { apiVersion: "v1", kind: "Service", name: controller, uid: "00000000-0000-4000-a000-000000000000" });
const controllerPod = {
  apiVersion: "v1",
  kind: "Pod",
  metadata: {
    name: controller + "-example",
    labels: { "app.kubernetes.io/name": controller },
    ownerReferences: [{ apiVersion: "apps/v1", kind: "ReplicaSet", name: controller + "-rs", uid: "fixture" }],
  },
  spec: {
    serviceAccountName: controller,
    containers: [{
      name: "controller",
      image: image("paseo-controller", "1"),
      env: [
        { name: "CONTROLLER_CONFIG", value: "/config/config.json" },
        { name: "CONTROLLER_SERVICE", value: controller },
        { name: "GATEWAY_CLIENT_CA_FILE", value: "/gateway-trust/ca.crt" },
        { name: "SANDBOX_NAMESPACE", valueFrom: { fieldRef: { fieldPath: "metadata.namespace" } } },
      ],
      securityContext: {
        allowPrivilegeEscalation: false,
        capabilities: { drop: ["ALL"] },
        seccompProfile: { type: "RuntimeDefault" },
      },
      volumeMounts: [
        { name: "config", mountPath: "/config", readOnly: true },
        { name: "tls", mountPath: "/tls", readOnly: true },
        { name: "gateway-trust", mountPath: "/gateway-trust", readOnly: true },
        { name: "tmp", mountPath: "/tmp" },
      ],
    }],
    volumes: [
      { name: "config", configMap: { name: controller } },
      { name: "tls", secret: { secretName: "serving" } },
      { name: "gateway-trust", secret: { secretName: "client-ca", items: [{ key: "ca.crt", path: "ca.crt" }] } },
      { name: "tmp", emptyDir: {} },
    ],
  },
};

const storedController = structuredClone(controllerPod);
const storedMain = storedController.spec.containers[0];
const leaseEnvironment = [
  { name: "CONTROLLER_LEADERSHIP_ENABLED", value: "true" },
  { name: "CONTROLLER_DRAIN_GRACE_MS", value: "3540000" },
  { name: "POD_NAME", valueFrom: { fieldRef: { fieldPath: "metadata.name" } } },
  { name: "POD_UID", valueFrom: { fieldRef: { fieldPath: "metadata.uid" } } },
];
if (generated) storedMain.env.push(...leaseEnvironment);
Object.assign(storedMain.securityContext, { runAsUser: 10001, runAsGroup: 1000 });
storedMain.volumeMounts.push({ name: "session-storage", mountPath: "/sessions", subPath: "data" });
storedController.spec.volumes.push({
  name: "session-storage", persistentVolumeClaim: { claimName: sessionStorage.claimName },
});

function install(args) {
  const input = kubectl([...args, "--dry-run=client", "-o", "json"]);
  kubectl(["apply", "-f", "-"], { input });
}

function helmValues(pool, ...args) {
  const values = {
    installation: { role: "backend" },
    namespace: { create: false },
    image: image("paseo-controller", "1"),
    controller: {
      tlsSecretName: "serving",
      gatewayClientCASecretName: "client-ca",
      sessionStorage,
      // The legacy layout takes the relay from the deprecated controller.mcpRelay.
      ...(!pool.poolDefaults && { mcpRelay: relaySetting }),
      ...pool,
      principals: { testing: { gatewayIdentity: "gateway.test", pools: [poolName] } },
    },
  };
  return renderValues(values, ...args);
}

// Splits a resolved pool into the shared layout: pool-wide settings in controller.poolDefaults,
// and only what a pool may set in controller.pool.
const poolKeys = ["label", "description", "image", "admission", "docker", "appendPrivilegedSuffix", "warmPoolCount",
  "idleMinutes", "mcpRelayEnabled"];
const podSpecKeys = ["nodeSelector", "tolerations", "affinity", "priorityClassName", "imagePullSecrets"];
function sharedLayout(spec) {
  const poolDefaults = { mcpRelay: relaySetting };
  const own = {};
  for (const [key, value] of Object.entries(spec)) {
    if (value === undefined) continue;
    if (key === "container") {
      const { resources, ...rest } = value;
      if (resources) own.container = { resources };
      if (Object.keys(rest).length) poolDefaults.container = rest;
    } else if (key === "podSpec") {
      const { securityContext: { supplementalGroups, ...security } = {}, ...rest } = value;
      const ownPod = Object.fromEntries(podSpecKeys.filter((k) => k in rest).map((k) => [k, rest[k]]));
      if (supplementalGroups) ownPod.securityContext = { supplementalGroups };
      const shared = Object.fromEntries(Object.entries(rest).filter(([k]) => !podSpecKeys.includes(k)));
      if (Object.keys(security).length) shared.securityContext = security;
      if (Object.keys(ownPod).length) own.podSpec = ownPod;
      if (Object.keys(shared).length) poolDefaults.podSpec = shared;
    } else {
      (poolKeys.includes(key) ? own : poolDefaults)[key] = value;
    }
  }
  return { poolDefaults, pool: own };
}

function helm(pool, ...args) {
  // The relay is a pool-wide setting in Helm values, not part of the pool.
  const { image, sessionPersistence, mcpRelay: _relay, ...spec } = withSessionStorage(pool);
  const { poolDefaults, pool: own } = sharedLayout(spec);
  return helmValues({ image, poolDefaults, pool: { id: poolName, ...own } }, ...args);
}

function renderValues(values, ...args) {
  const chart = fileURLToPath(new URL("../../charts/paseo-kubepools", import.meta.url));
  const rendered = spawnSync("helm", ["template", release, chart, "-n", guest, "-f", "-", ...args],
    { input: JSON.stringify(values), encoding: "utf8" });
  if (rendered.error) throw rendered.error;
  return rendered;
}

function installChart(pool, ...args) {
  const rendered = helm({ ...pool, admission: { enabled: true } },
    "--show-only", "templates/docker-admission.yaml", ...args);
  assert.equal(rendered.status, 0, rendered.stderr);
  return kubectl(["apply", "-f", "-"], { input: rendered.stdout });
}

if (generated) {
  const enabled = { ...pool, admission: { enabled: true } };
  const withoutStorage = helm(enabled, "--set", "controller.sessionStorage.claimName=");
  assert.notEqual(withoutStorage.status, 0);
  assert.match(withoutStorage.stderr, /dedicated, initialized session PVC/);
  // The opt-in Docker guest guard, next to the session-claim policy every backend renders.
  const dockerGuard = /^  name: paseo-docker-guest-[0-9a-f]{16}$/gm;
  const sessionGuard = /^  name: paseo-session-claim-[0-9a-f]{16}$/gm;
  const rendered = helm(enabled);
  assert.equal(rendered.status, 0, rendered.stderr);
  assert.equal(rendered.stdout.match(dockerGuard)?.length, 2);
  assert.equal(rendered.stdout.match(sessionGuard)?.length, 2);
  assert.ok(rendered.stdout.includes(`request.userInfo.username == "${replicasetController}"`));
  assert.doesNotMatch(rendered.stdout, /"admission":|MANUAL_PARKING|manualParking/);

  const username = "system:kube-controller-manager";
  const override = helm({ ...pool, admission: { enabled: true, replicaSetControllerUsername: username } });
  assert.equal(override.status, 0, override.stderr);
  assert.ok(override.stdout.includes(`request.userInfo.username == "${username}"`));

  for (const inactive of [pool, { ...pool, admission: { enabled: false } }]) {
    const disabled = helm(inactive);
    assert.equal(disabled.status, 0, disabled.stderr);
    assert.doesNotMatch(disabled.stdout, dockerGuard);
    assert.equal(disabled.stdout.match(sessionGuard)?.length, 2);
  }
  const legacyRoot = helmValues({ pools: { [poolName]: { ...pool, mcpRelay: undefined, sessionPersistence: undefined } } }, "--set-json",
    `docker.admission=${JSON.stringify({ enabled: true, pool: poolName })}`);
  const legacyScoped = helmValues({
    image: "registry.example.invalid/other-workspace:stable",
    pools: { [poolName]: { ...enabled, mcpRelay: undefined, sessionPersistence: undefined } },
  });
  for (const legacy of [legacyRoot, legacyScoped]) {
    assert.equal(legacy.status, 0, legacy.stderr);
    assert.equal(legacy.stdout, rendered.stdout);
  }

  const wrongPool = helm(pool, "--set-json", 'docker.admission={"enabled":true,"pool":"other"}');
  assert.notEqual(wrongPool.status, 0);
  assert.match(wrongPool.stderr, /docker\.admission\.pool must match/);

  const conflicting = helm(enabled, "--set-json", 'docker.admission={"enabled":false}');
  assert.notEqual(conflicting.status, 0);
  assert.match(conflicting.stderr, /Configure admission in one place/);

  const mixed = helm(enabled, "--set-json", `controller.pools.extra=${JSON.stringify(pool)}`);
  assert.notEqual(mixed.status, 0);
  assert.match(mixed.stderr, /Remove legacy pools when migrating/);

  const extraPool = helmValues({ pools: { [poolName]: enabled, extra: pool } });
  assert.notEqual(extraPool.status, 0);
  assert.match(extraPool.stderr, /Split the legacy pools map/);

  const warm = helm({ ...enabled, warmPoolCount: 2 });
  assert.equal(warm.status, 0, warm.stderr);
  assert.match(warm.stdout, /'paseo\.dev\/assignment' in object\.metadata\.labels/);
  const invalid = helm({ ...enabled, image: "registry.example.invalid/workspace:latest" });
  assert.notEqual(invalid.status, 0);
  assert.match(invalid.stderr, /requires digest-pinned/);

  // The relay can't be turned off per pool any more, and a backend without one doesn't render.
  const disabledRelay = helm({ ...enabled, mcpRelayEnabled: false });
  assert.notEqual(disabledRelay.status, 0);
  assert.match(disabledRelay.stderr, /every workspace now has the MCP relay/);
  const relayBase = { installation: { role: "backend" }, namespace: { create: false },
    image: image("paseo-controller", "1"), controller: { tlsSecretName: "serving", gatewayClientCASecretName: "client-ca",
      sessionStorage, image: pool.image, pool: { id: poolName },
      principals: { testing: { gatewayIdentity: "gateway.test", pools: [poolName] } } } };
  for (const relay of [undefined, { upstreamURL: mcpRelay.upstreamURL }, { ...relaySetting, upstreamURL: "http://mcp.internal.example/mcp/agents" }]) {
    const missingRelay = renderValues({ ...relayBase,
      controller: { ...relayBase.controller, poolDefaults: { worktree: pool.worktree, ...(relay && { mcpRelay: relay }) } } });
    assert.notEqual(missingRelay.status, 0);
    assert.match(missingRelay.stderr, /Every workspace needs the MCP relay/);
  }

  if (renderOnly) {
    const linked = pod(gitPath);
    // Keep the durable pool annotation distinct from the warm capacity label.
    assert.equal(linked.metadata.annotations["paseo.dev/profile"], poolName);
    assert.equal(linked.metadata.labels["paseo.dev/assignment"], undefined);
    const relay = linked.spec.containers.find((container) => container.name === "mcp-relay");
    assert.deepEqual(relay.command, ["/paseo-mcp-relay"]);
    assert.ok(linked.spec.containers[0].volumeMounts.some(
      (mount) => mount.mountPath === gitPath + "/refs/replace" && mount.readOnly));
    console.log("Docker guest admission Helm and Go Pod rendering checks passed.");
    process.exit(0);
  }
}

// The chart's session bootstrap Job, which every guard must admit with its exact command.
const bootstrapJob = (() => {
  const rendered = helm(pool, "--show-only", "templates/session-bootstrap.yaml");
  assert.equal(rendered.status, 0, rendered.stderr);
  return JSON.parse(spawnSync("yq", ["-o=json", "."], { input: rendered.stdout, encoding: "utf8" }).stdout);
})();
assert.equal(bootstrapJob.metadata.name, controller + "-session-bootstrap");
const staticGuard = (text) => text.replaceAll("paseo-docker-guest", guest);
assert.deepEqual(bootstrapJob.spec.template.spec.containers[0].command, ["/paseo-session-bootstrap", "1000"]);
const bootstrapPod = () => ({
  apiVersion: "v1", kind: "Pod",
  metadata: { name: bootstrapJob.metadata.name + "-abcde", ownerReferences: [
    { apiVersion: "batch/v1", kind: "Job", name: bootstrapJob.metadata.name, uid: "fixture", controller: true }] },
  spec: structuredClone(bootstrapJob.spec.template.spec),
});
const jobController = "system:serviceaccount:kube-system:job-controller";

for (const namespace of [guest, standard]) install(["create", "namespace", namespace]);
const applied = generated ? installChart(pool) :
  kubectl(["apply", "-f", "-"], { input: staticGuard(readFileSync(new URL("./admission.yaml", import.meta.url), "utf8")) });
const policyName = applied.match(/validatingadmissionpolicy.admissionregistration.k8s.io\/([^ ]+)/)[1];

for (const [namespace, username, name] of [
  [guest, identity, "docker-controller"],
  [guest, replicasetController, "replicaset-controller"],
  [guest, jobController, "job-controller"],
  [guest, "test-author", "alternate-author"],
  [standard, identity, "test-author"],
]) {
  install(["-n", namespace, "create", "role", name, "--verb=create,get,patch,delete", "--resource=pods"]);
  install(["-n", namespace, "create", "rolebinding", name, "--role=" + name, "--user=" + username]);
}
install(["-n", guest, "create", "serviceaccount", controller]);
kubectl(["label", "namespace", guest, "pod-security.kubernetes.io/enforce=baseline", "--overwrite"]);
kubectl(["label", "namespace", standard, "pod-security.kubernetes.io/enforce=baseline", "--overwrite"]);

function dryRun(object, { namespace = guest, user = identity, denied } = {}) {
  return kubectl(["--as", user, "-n", namespace, "create", "--dry-run=server", "-o", "json", "-f", "-"],
    { input: JSON.stringify(object), denied });
}

const ordinary = { apiVersion: "v1", kind: "Pod", metadata: { name: "ordinary" },
  spec: { containers: [{ name: "main", image: "registry.example.invalid/ordinary:1" }] } };
const policyDenial = /The Docker guest admits only/;
dryRun(storedController, { user: replicasetController });
dryRun(controllerPod, { user: replicasetController, denied: policyDenial });
dryRun(bootstrapPod(), { user: jobController });
dryRun(bootstrapPod(), { user: "test-author", denied: policyDenial });
for (const change of [
  (p) => { p.spec.containers[0].command = ["sh", "-c", "rm -rf /claim/data"]; },
  (p) => { p.spec.containers[0].securityContext.capabilities.add = ["DAC_OVERRIDE"]; },
  (p) => { p.spec.containers[0].securityContext.runAsUser = 0; },
  (p) => { p.spec.containers[0].volumeMounts[0].subPath = "data"; },
  (p) => { p.metadata.ownerReferences[0].name = "other-job"; },
]) {
  const pod = bootstrapPod();
  change(pod);
  dryRun(pod, { user: jobController, denied: policyDenial });
}
await eventually(() => dryRun(ordinary, { user: "test-author", denied: policyDenial }));
dryRun(pod(), { denied: /violates PodSecurity/ });
kubectl(["label", "namespace", guest, "pod-security.kubernetes.io/enforce=privileged", "--overwrite"]);
dryRun(pod());
dryRun(pod(gitPath));
const launchKey = "paseo.dev/parking-launch";
for (const digest of ["a".repeat(64), "", "A".repeat(64), "a".repeat(63), "g".repeat(64)]) {
  const candidate = pod(gitPath);
  candidate.metadata.annotations[launchKey] = digest;
  dryRun(candidate, { denied: digest === "a".repeat(64) ? undefined : /parking launch digest/ });
}
// The source checkout holding .git is mounted read-only in main, exactly.
const sourceMount = (p) => p.spec.containers[0].volumeMounts.find((m) => m.name === "repository" && m.readOnly);
assert.equal(sourceMount(pod(gitPath)).mountPath, gitPath.slice(0, -5));
for (const change of [
  (p) => { delete sourceMount(p).readOnly; },
  (p) => { p.spec.containers[0].volumeMounts.splice(p.spec.containers[0].volumeMounts.indexOf(sourceMount(p)), 1); },
  (p) => { sourceMount(p).mountPath = pool.repository.basePath; },
  (p) => { sourceMount(p).subPath = pool.repository.subPath; },
]) {
  const changed = pod(gitPath);
  change(changed);
  dryRun(changed, { denied: policyDenial });
}
// The Git directory is read-only, with only objects, refs, logs and the workspace's admin directory
// writable, exactly as the controller builds it.
dryRun(pod(gitPath, pool, { layout: "linked", admin: "example", parked: true }));
dryRun(pod(undefined, pool, { layout: "standalone" }));
const mainMounts = (p) => p.spec.containers[0].volumeMounts;
const at = (p, path) => mainMounts(p).find((m) => m.mountPath === path);
const root = pool.worktree.basePath + "/example";
for (const [git, change] of [
  [undefined, (p) => { delete at(p, gitPath).readOnly; }],
  [undefined, (p) => { at(p, gitPath + "/objects").readOnly = true; }],
  [undefined, (p) => { mainMounts(p).splice(mainMounts(p).indexOf(at(p, gitPath + "/logs")), 1);
    p.spec.volumes = p.spec.volumes.filter((v) => v.name !== "git-logs"); }],
  [undefined, (p) => { const m = at(p, gitPath + "/logs"); m.name = "repository"; m.subPath = at(p, gitPath).subPath + "/logs";
    p.spec.volumes = p.spec.volumes.filter((v) => v.name !== "git-logs"); }],
  [undefined, (p) => { mainMounts(p).splice(mainMounts(p).indexOf(at(p, gitPath + "/worktrees/example/logs")), 1);
    p.spec.volumes = p.spec.volumes.filter((v) => v.name !== "git-admin-logs"); }],
  [undefined, (p) => { at(p, gitPath + "/refs").subPath += "-elsewhere"; }],
  [undefined, (p) => { mainMounts(p).push({ name: "repository", mountPath: gitPath + "/hooks", subPath: at(p, gitPath).subPath + "/hooks" }); }],
  [undefined, (p) => { mainMounts(p).splice(mainMounts(p).indexOf(at(p, gitPath + "/worktrees")), 1);
    p.spec.volumes = p.spec.volumes.filter((v) => v.name !== "git-worktrees"); }],
  [undefined, (p) => { const m = at(p, gitPath + "/worktrees"); m.name = "repository"; m.subPath = at(p, gitPath).subPath + "/worktrees";
    p.spec.volumes = p.spec.volumes.filter((v) => v.name !== "git-worktrees"); }],
  [undefined, (p) => { delete at(p, gitPath + "/worktrees/example/commondir").readOnly; }],
  [undefined, (p) => { at(p, gitPath + "/worktrees/example").readOnly = true; }],
  [undefined, (p) => { delete at(p, root + "/.git").readOnly; }],
  [undefined, (p) => { p.metadata.annotations["paseo.dev/git-admin"] = "worktrees/other"; }],
  [undefined, (p) => { p.metadata.annotations["paseo.dev/git-admin"] = "worktrees/../x"; }],
  [undefined, (p) => { p.metadata.annotations["paseo.dev/git-layout"] = "none"; }],
  [undefined, (p) => { delete p.metadata.annotations["paseo.dev/git-layout"]; }],
  [{ layout: "standalone" }, (p) => { delete at(p, root + "/.git").readOnly; }],
  [{ layout: "standalone" }, (p) => { mainMounts(p).splice(mainMounts(p).indexOf(at(p, root + "/.git")), 1); }],
]) {
  const changed = git ? pod(undefined, pool, git) : pod(gitPath);
  change(changed);
  if (process.env.DEBUG_CASE) console.error("case", String(change));
  dryRun(changed, { denied: policyDenial });
}
// Submodule repositories: objects, refs and this workspace's admin directory writable, reflogs pod-local,
// the rest read-only; exactly eight mounts each.
const submodules = [{ module: "sub", admin: "example" }, { module: "sub/modules/nest", admin: "example" }];
const withSubmodules = () => pod(gitPath, pool, { layout: "linked", admin: "example", submodules });
dryRun(withSubmodules());
const layoutVariants = [
  { module: ".audio library (+)", admin: "worktree preview" },
  { module: ".audio library (+)/modules/nested (+)", admin: "gitdir" },
  { module: "test helper", admin: "logs" },
];
dryRun(pod(gitPath, pool, { layout: "linked", admin: "example", submodules: layoutVariants }));
// At the 128-submodule cap (nested), admission stays within the CEL cost budget.
const manyCount = Number(process.env.SUBMODULES ?? 128);
const many = Array.from({ length: manyCount }, (_, i) => ({ module: i < manyCount / 2 ? `m${i}` : `m${i - Math.floor(manyCount / 2)}/modules/n${i}`, admin: "example" }));
let started = Date.now();
dryRun(pod(gitPath, pool, { layout: "linked", admin: "example", submodules: many }));
console.log(`128 submodules admitted in ${Date.now() - started} ms`);
const subMount = (p, suffix) => p.spec.containers[0].volumeMounts.find((m) => m.mountPath === `${gitPath}/modules/${suffix}`);
for (const change of [
  (p) => { subMount(p, "sub/objects").readOnly = true; },
  (p) => { delete subMount(p, "sub/worktrees/example/commondir").readOnly; },
  (p) => { subMount(p, "sub/refs").subPath += "-elsewhere"; },
  (p) => { p.spec.containers[0].volumeMounts.splice(p.spec.containers[0].volumeMounts.indexOf(subMount(p, "sub/logs")), 1); },
  (p) => { p.spec.containers[0].volumeMounts.push({ name: "repository", mountPath: `${gitPath}/modules/sub/config`,
    subPath: `${subMount(p, "sub/objects").subPath.slice(0, -"/objects".length)}/config` }); },
  (p) => { const m = subMount(p, "sub/logs"); m.name = "repository"; m.subPath = subMount(p, "sub/objects").subPath.replace(/objects$/, "logs"); },
  (p) => { p.metadata.annotations["paseo.dev/git-submodules"] = "sub:example"; },
  (p) => {
    const prior = "sub/modules/nest";
    const overlap = "sub/refs/nest";
    p.metadata.annotations["paseo.dev/git-submodules"] =
      p.metadata.annotations["paseo.dev/git-submodules"].replace(prior, overlap);
    for (const mount of p.spec.containers[0].volumeMounts) {
      mount.mountPath = mount.mountPath.replace(prior, overlap);
      if (mount.subPath) mount.subPath = mount.subPath.replace(prior, overlap);
    }
  },
  (p) => { subMount(p, "sub/logs").mountPath = `${gitPath}/modules/sub/../sub/logs`; },
  (p) => { delete subMount(p, "sub/refs/replace").readOnly; },
  (p) => { const m = p.spec.containers[0].volumeMounts.find(({ mountPath }) => mountPath === `${gitPath}/refs/replace`); delete m.readOnly; },
  (p) => { const list = p.spec.containers[0].volumeMounts; list.splice(list.findIndex(({ mountPath }) => mountPath === `${gitPath}/refs/replace`), 1); },
  // Another admin directory than the annotation names, mounted consistently.
  (p) => { for (const m of p.spec.containers[0].volumeMounts) {
    if (m.mountPath.startsWith(`${gitPath}/modules/sub/worktrees/example`)) {
      m.mountPath = m.mountPath.replace("/sub/worktrees/example", "/sub/worktrees/other");
      if (m.subPath && m.name !== "git-submodule-logs") m.subPath = m.subPath.replace("/sub/worktrees/example", "/sub/worktrees/other");
    }
  } },
]) {
  const changed = withSubmodules();
  change(changed);
  if (process.env.DEBUG_CASE) console.error("case", String(change));
  dryRun(changed, { denied: policyDenial });
}
dryRun(pod(), { user: "test-author", denied: policyDenial });
dryRun(ordinary, { user: "test-author", denied: policyDenial });
dryRun(ordinary, { namespace: standard });
dryRun(pod(), { namespace: standard, denied: /violates PodSecurity/ });

const changedImage = pod();
changedImage.spec.containers[1].image = "registry.example.invalid/docker-dind:latest";
dryRun(changedImage, { denied: policyDenial });
const changedClaim = pod();
changedClaim.spec.volumes[0].persistentVolumeClaim.claimName = "other-claim";
dryRun(changedClaim, { denied: policyDenial });
const changedMount = pod();
changedMount.spec.containers[1].volumeMounts[0].subPath = "worktrees/other";
dryRun(changedMount, { denied: policyDenial });
const extraSidecar = pod();
extraSidecar.spec.containers.push(ordinary.spec.containers[0]);
extraSidecar.spec.containers.at(-1).name = "extra";
dryRun(extraSidecar, { denied: policyDenial });
for (const change of [
  { command: ["dockerd"] },
  { args: ["dockerd", "--version"] },
  { env: [{ name: "EXAMPLE", value: "value" }] },
  { readinessProbe: { exec: { command: ["docker", "version"] } } },
  { workingDir: "/tmp" },
]) {
  const changedExecution = pod();
  Object.assign(changedExecution.spec.containers[1], change);
  dryRun(changedExecution, { denied: policyDenial });
}
// A warm pod can gain its assignment and lifecycle identifiers on the same controller patch.
// All other protected metadata stays frozen.
const warmPod = pod(gitPath);
warmPod.metadata.name = "workspace-" + "1".repeat(32);
// The pod-private session slot follows the pod name.
const warmSlot = warmPod.spec.containers[0].volumeMounts.find((m) => m.name === "session-storage");
if (warmSlot) warmSlot.subPath = "data/slots/" + warmPod.metadata.name;
// A real owner keeps the garbage collector from deleting the fixture while it is patched.
install(["-n", guest, "create", "service", "clusterip", controller, "--clusterip=None"]);
warmPod.metadata.ownerReferences[0].uid = JSON.parse(kubectl(["-n", guest, "get", "service", controller, "-o", "json"])).metadata.uid;
Object.assign(warmPod.metadata.labels, { "paseo.dev/pool": poolName, "paseo.dev/reservation": "a".repeat(32) });
warmPod.metadata.annotations["paseo.dev/pool-revision"] = "b".repeat(64);
// Exercise immutability both with and without evidence on the standby.
if (generated) warmPod.metadata.annotations[launchKey] = "c".repeat(64);
kubectl(["--as", identity, "-n", guest, "create", "-f", "-"], { input: JSON.stringify(warmPod) });
const updateDenial = /may only gain its workspace assignment once/;
function patchWarm(patch, { user = identity, denied, dryRun = true } = {}) {
  return kubectl(["--as", user, "-n", guest, "patch", "pod", warmPod.metadata.name, "--type=merge",
    ...(dryRun ? ["--dry-run=server"] : []), "-p", JSON.stringify(patch)], { denied });
}
const assign = (value) => ({ metadata: { labels: { "paseo.dev/assignment": value } } });
patchWarm(assign("workspace-" + "2".repeat(32)));
for (const digest of generated ? ["d".repeat(64), null] : ["d".repeat(64)]) {
  const changed = assign("workspace-" + "2".repeat(32));
  changed.metadata.annotations = { [launchKey]: digest };
  patchWarm(changed, { denied: updateDenial });
}
patchWarm(assign("sbx-" + "3".repeat(32)), { denied: updateDenial });
patchWarm(assign("sbx-" + "A".repeat(32)), { denied: updateDenial });
patchWarm(assign("workspace-" + "a".repeat(31)), { denied: updateDenial });
patchWarm(assign("workspace-" + "2".repeat(32)), { user: "test-author", denied: updateDenial });
patchWarm(assign("not-a-sandbox"), { denied: updateDenial });
patchWarm({ metadata: { labels: { "paseo.dev/assignment": "workspace-" + "2".repeat(32), "paseo.dev/pool": "other" } } }, { denied: updateDenial });
patchWarm({ metadata: { labels: { "paseo.dev/assignment": "workspace-" + "2".repeat(32) },
  annotations: { "paseo.dev/worktree": pool.worktree.basePath + "/other" } } }, { denied: updateDenial });
patchWarm({ metadata: { labels: { "paseo.dev/reservation": null } } }, { denied: updateDenial });
// Labels that vCluster or a CNI back-sync may change from any identity; the controller's
// selector labels and every paseo.dev/* label stay frozen.
patchWarm({ metadata: { labels: { "topology.example.com/zone": "a" } } }, { user: "test-author" });
patchWarm({ metadata: { labels: { "app.kubernetes.io/managed-by": "other" } } }, { user: "test-author", denied: updateDenial });
patchWarm({ metadata: { labels: { "app.kubernetes.io/instance": null } } }, { denied: updateDenial });
patchWarm({ metadata: { labels: { "paseo.dev/extra": "x" } } }, { denied: updateDenial });
patchWarm({ metadata: { labels: { "paseo.dev/assignment": "workspace-" + "2".repeat(32), "topology.example.com/zone": "a" } } });
const correlation = {
  "paseo.dev/lifecycle-workspace": "c".repeat(64),
  "paseo.dev/lifecycle-launch": "e8837b8b-7584-4bd5-a772-352500e48cf4",
};
const correlatedAssignment = assign("workspace-" + "2".repeat(32));
correlatedAssignment.metadata.annotations = correlation;
patchWarm({ metadata: { annotations: correlation } }, { denied: updateDenial });
patchWarm(correlatedAssignment, { user: "test-author", denied: updateDenial });
const invalidCorrelation = structuredClone(correlatedAssignment);
invalidCorrelation.metadata.annotations["paseo.dev/lifecycle-launch"] = "invalid";
patchWarm(invalidCorrelation, { denied: updateDenial });
patchWarm(correlatedAssignment, { dryRun: false });
patchWarm({ metadata: { annotations: { "paseo.dev/lifecycle-workspace": "d".repeat(64) } } }, { denied: updateDenial });
patchWarm({ metadata: { annotations: { "paseo.dev/lifecycle-launch": null } } }, { denied: updateDenial });
patchWarm(assign("workspace-" + "3".repeat(32)), { denied: updateDenial });
patchWarm({ metadata: { labels: { "paseo.dev/assignment": null } } }, { denied: updateDenial });
kubectl(["--as", identity, "-n", guest, "delete", "pod", warmPod.metadata.name, "--wait=false"]);
// No session writer ever ran in this fixture, so release its finalizer.
if (kubectl(["-n", guest, "get", "pod", warmPod.metadata.name, "--ignore-not-found", "-o", "name"]).trim()) {
  kubectl(["-n", guest, "patch", "pod", warmPod.metadata.name, "--type=json",
    "-p", JSON.stringify([{ op: "remove", path: "/metadata/finalizers" }])]);
}
kubectl(["-n", guest, "delete", "service", controller, "--wait=false"]);

const typeChecking = JSON.parse(kubectl(["get", "validatingadmissionpolicy", policyName, "-o", "json"]));
// Standalone API servers may omit policy status when the controller manager is absent.
assert.deepEqual(typeChecking.status?.typeChecking?.expressionWarnings ?? [], []);

const sharedHome = {
  claimName: "paseo-home",
  mounts: [
    { subPath: ".codex/auth.json", mountPath: "/home/paseo/.codex/auth.json", access: "ro" },
    { subPath: "provider-fixtures/cache", mountPath: "/home/paseo/.claude/cache", access: "rw" },
    { subPath: ".gitconfig", mountPath: "/home/paseo/.gitconfig", access: "ro" },
  ],
};
if (generated) sharedHome.mounts.push(
  { subPath: ".codex/config.toml", mountPath: "/home/paseo/.codex/config.toml", access: "ro" },
  { subPath: ".codex/.credentials.json", mountPath: "/home/paseo/.codex/.credentials.json", access: "ro" },
  { subPath: ".claude/.credentials.json", mountPath: "/home/paseo/.claude/.credentials.json", access: "ro" },
  { subPath: ".claude/settings.json", mountPath: "/home/paseo/.claude/settings.json", access: "ro" },
);
// Provider files are mounted from the plugin's credential mirror, never the daemon's own files.
const providerFiles = [".claude/.credentials.json", ".claude/settings.json", ".codex/auth.json", ".codex/config.toml", ".codex/.credentials.json"];
for (const mount of sharedHome.mounts) {
  if (providerFiles.includes(mount.subPath)) mount.subPath = ".paseo-sandbox/credentials/" + mount.subPath;
}
const optedIn = { ...pool, worktree: { ...pool.worktree, pathDepth: 1 }, sharedHome };
const withHome = () => pod(gitPath, optedIn);
dryRun(withHome(), { denied: policyDenial });
const exactMounts = Object.fromEntries(sharedHome.mounts.map(({ mountPath, subPath, access }) => [mountPath, [subPath, access]]));
const admission = staticGuard(readFileSync(new URL("./admission.yaml", import.meta.url), "utf8"))
  .replace('expression: "{}"', "expression: " + JSON.stringify(JSON.stringify(exactMounts)))
  // With a shared home, the example's SSH variables: the key path and the chart's Git config name.
  .replace(/(- name: sshPath\n(?: +#.*\n)*) +expression: "''"/, `$1      expression: "'.ssh'"`)
  .replace(/(- name: gitConfigMap\n(?: +#.*\n)*) +expression: "''"/, `$1      expression: "'${controller}-workspace-git'"`);
if (generated) {
  installChart({ ...optedIn, sharedHome: {
    claimName: sharedHome.claimName, providers: { codex: true, claude: true }, mounts: [sharedHome.mounts[1]],
  } });
  const storage = helm(pool, "--show-only", "templates/storage.yaml",
    "--set", "namespace.create=true,namespace.labels.pod-security\\.kubernetes\\.io/enforce=baseline",
    "--set-json", 'persistentVolumeClaims={"paseo-home":{"size":"5Gi","volumeName":"home-alias","storageClassName":"","accessModes":["ReadWriteMany"]}}');
  assert.equal(storage.status, 0, storage.stderr);
  assert.match(storage.stdout, /pod-security.kubernetes.io\/enforce: baseline/);
  assert.match(storage.stdout, /storageClassName: ""/);
  assert.match(storage.stdout, /volumeName: "home-alias"/);
  const unsafe = helm(pool, "--set", "namespace.create=true,namespace.labels.pod-security\\.kubernetes\\.io/enforce=privileged");
  assert.notEqual(unsafe.status, 0);
  assert.match(unsafe.stderr, /after verifying its Deny binding/);
} else {
  kubectl(["apply", "-f", "-"], { input: admission });
}
await eventually(() => dryRun(withHome()));
for (const change of [
  (p) => delete p.spec.containers[0].volumeMounts.find((m) => m.name === "shared-home").subPath,
  (p) => p.spec.containers[0].volumeMounts.find((m) => m.name === "shared-home").readOnly = false,
  (p) => p.spec.containers[0].volumeMounts.find((m) => m.name === "shared-home").mountPath = "/home/paseo",
  (p) => p.spec.volumes.find((v) => v.name === "shared-home").persistentVolumeClaim.claimName = "other",
  (p) => p.spec.containers[1].volumeMounts.push(p.spec.containers[0].volumeMounts.find((m) => m.name === "shared-home")),
  // A pod may not mount the daemon's own credentials file, which still holds its refresh token.
  (p) => { p.spec.containers[0].volumeMounts.find((m) => m.mountPath === "/home/paseo/.codex/auth.json").subPath = ".codex/auth.json"; },
]) {
  const changed = withHome();
  change(changed);
  dryRun(changed, { denied: policyDenial });
}
// SSH keys: read-only shared-home files under ~/.ssh and the generated Git config, in main only.
const sshSpec = { ...optedIn, ssh: { path: ".ssh", hosts: ["github.com"], gitConfigMap: `${controller}-workspace-git` } };
const sshFiles = ["config", "id_ed25519", "id_ed25519.pub", "known_hosts"];
const withSsh = () => buildPod("workspace-" + "0".repeat(32), "testing", poolName, sshSpec,
  { root: pool.worktree.basePath + "/example", gitDir: gitPath, git: { layout: "linked", admin: "example" }, ssh: sshFiles },
  { apiVersion: "v1", kind: "Service", name: controller, uid: "00000000-0000-4000-a000-000000000000" });
dryRun(withSsh());
const sshMount = (p, name) => p.spec.containers[0].volumeMounts.find((m) => m.mountPath === `/home/paseo/.ssh/${name}`);
const gitConfigMount = (p) => p.spec.containers[0].volumeMounts.find((m) => m.name === "sandbox-git");
for (const change of [
  (p) => { delete sshMount(p, "id_ed25519").readOnly; },
  (p) => { sshMount(p, "id_ed25519").mountPath = "/home/paseo/.ssh/other"; },
  (p) => { const m = sshMount(p, "known_hosts"); m.subPath = ".ssh/agent.sock"; m.mountPath = "/home/paseo/.ssh/agent.sock"; },
  (p) => { p.spec.containers[1].volumeMounts.push(sshMount(p, "id_ed25519")); },
  (p) => { delete gitConfigMount(p).readOnly; },
  (p) => { gitConfigMount(p).mountPath = "/etc/gitconfig"; },
  (p) => { p.spec.volumes.find((v) => v.name === "sandbox-git").configMap.name = "other"; },
  (p) => { p.spec.containers[1].volumeMounts.push(gitConfigMount(p)); },
]) {
  const changed = withSsh();
  change(changed);
  if (process.env.DEBUG_CASE) console.error("case", String(change));
  dryRun(changed, { denied: policyDenial });
}
// Session storage: only main mounts its own slot under data/, the controller mounts only data/,
// the finalizer is required at CREATE, and the controller may later remove it.
function checkSessionStorage() {
  const transcriptPod = withHome;
  dryRun(storedController, { user: replicasetController });
  const controllerSession = (c) => c.spec.containers[0].volumeMounts.find((m) => m.name === "session-storage");
  for (const change of [
    (c) => { delete controllerSession(c).subPath; },
    (c) => { controllerSession(c).subPath = ""; },
    (c) => { controllerSession(c).subPath = "data/slots"; },
    (c) => { controllerSession(c).subPath = "other"; },
    (c) => { controllerSession(c).readOnly = true; },
    (c) => { delete controllerSession(c).subPath; controllerSession(c).subPathExpr = "data"; },
    (c) => { c.spec.volumes.find((v) => v.name === "session-storage").persistentVolumeClaim.claimName = "other"; },
    (c) => { c.spec.containers[0].volumeMounts.push({ name: "session-storage", mountPath: "/root-view" }); },
    (c) => { c.spec.volumes.push({ name: "extra", persistentVolumeClaim: { claimName: sessionStorage.claimName } }); },
  ]) {
    const rootController = structuredClone(storedController);
    change(rootController);
    dryRun(rootController, { user: replicasetController, denied: /The Docker guest admits only|Invalid value|must be unique/ });
  }
  for (const change of [
    (p) => delete p.spec.containers[0].volumeMounts.find((m) => m.name === "session-storage").subPath,
    (p) => p.spec.containers[0].volumeMounts.find((m) => m.name === "session-storage").subPath = "data/slots/workspace-" + "1".repeat(32),
    (p) => p.spec.containers[0].volumeMounts.find((m) => m.name === "session-storage").subPath = "slots/" + p.metadata.name,
    (p) => p.spec.containers[0].volumeMounts.find((m) => m.name === "session-storage").subPath = "data/workspaces/" + p.metadata.name,
    (p) => p.spec.containers[0].volumeMounts.find((m) => m.name === "session-storage").subPath = "data",
    (p) => p.spec.containers[0].volumeMounts.find((m) => m.name === "session-storage").mountPath = "/home/paseo/.claude",
    (p) => p.spec.volumes.find((v) => v.name === "session-storage").persistentVolumeClaim.claimName = "other",
    (p) => p.spec.containers[1].volumeMounts.push(
      p.spec.containers[0].volumeMounts.find((m) => m.name === "session-storage")),
    (p) => { p.metadata.finalizers = []; },
    (p) => { p.spec.containers[0].securityContext.runAsUser = 10001; },
    (p) => { p.spec.containers[0].securityContext.runAsGroup = 0; },
    (p) => { p.metadata.finalizers.push("example.com/other"); },
  ]) {
    const changed = transcriptPod();
    change(changed);
    dryRun(changed, { denied: policyDenial });
  }

  // The controller removes only its session finalizer after the main container stops.
  // That metadata update stays allowed, while other metadata on workspace pods stays frozen.
  const writer = transcriptPod();
  kubectl(["--as", identity, "-n", guest, "create", "-f", "-"], { input: JSON.stringify(writer) });
  const patch = (body, options) => kubectl(["--as", identity, "-n", guest, "patch", "pod", writer.metadata.name,
    "--type=json", "--dry-run=server", "-p", JSON.stringify(body)], options);
  patch([{ op: "remove", path: "/metadata/finalizers" }]);
  patch([{ op: "add", path: "/metadata/labels/paseo.dev~1other", value: "x" }], { denied: /only metadata updates/ });
  patch([{ op: "add", path: "/metadata/labels/example.com~1other", value: "x" }]);
  patch([{ op: "add", path: "/metadata/annotations/paseo.dev~1worktree", value: "/other" }], { denied: /only metadata updates/ });
  // Back-synced annotations, such as vCluster copying Multus network status from the host pod,
  // may change from any identity. paseo.dev/* annotations stay frozen in both directions.
  const adminPatch = (body, options) => kubectl(["-n", guest, "patch", "pod", writer.metadata.name,
    "--type=json", "--dry-run=server", "-p", JSON.stringify(body)], options);
  adminPatch([{ op: "add", path: "/metadata/annotations/k8s.v1.cni.cncf.io~1network-status", value: "[]" }]);
  patch([{ op: "add", path: "/metadata/annotations/k8s.v1.cni.cncf.io~1network-status", value: "[]" }]);
  adminPatch([{ op: "add", path: "/metadata/annotations/paseo.dev~1extra", value: "x" }], { denied: /only metadata updates/ });
  adminPatch([{ op: "remove", path: "/metadata/annotations/paseo.dev~1profile" }], { denied: /only metadata updates/ });
  adminPatch([{ op: "replace", path: "/metadata/annotations/paseo.dev~1worktree", value: "/other" }], { denied: /only metadata updates/ });
  if (generated) {
    adminPatch([{ op: "add", path: "/metadata/annotations/container.apparmor.security.beta.kubernetes.io~1main", value: "unconfined" }],
      { denied: /The Docker guest|may not add AppArmor annotations/ });
  }
  kubectl(["-n", guest, "patch", "pod", writer.metadata.name, "--type=json", "-p",
    JSON.stringify([{ op: "remove", path: "/metadata/finalizers" }])]);
  kubectl(["-n", guest, "delete", "pod", writer.metadata.name, "--ignore-not-found", "--grace-period=0", "--force", "--wait=false"]);
}
const standardWithHome = pod(undefined, { ...optedIn, docker: undefined }, undefined, "standard");
dryRun(standardWithHome, { namespace: standard });
checkSessionStorage();
if (!generated) {
  const staged = installChart(optedIn);
  const newPolicy = staged.match(/validatingadmissionpolicy.admissionregistration.k8s.io\/([^ ]+)/)[1];
  const alteredController = structuredClone(storedController);
  alteredController.spec.containers[0].env = [];
  await eventually(() => dryRun(alteredController, { user: replicasetController, denied: new RegExp(newPolicy) }));
  // During the guard migration both policies admit the session-enabled workspace pod.
  dryRun(withHome());
  kubectl(["delete", "validatingadmissionpolicybinding", policyName]);
  await eventually(() => dryRun(pod(gitPath, withSessionStorage(optedIn))));
  const leaseController = structuredClone(storedController);
  leaseController.spec.containers[0].env.push(...leaseEnvironment);
  dryRun(leaseController, { user: replicasetController });
}
// The relay sidecar is required on every workspace pod and pinned exactly.
{
  const relayed = withHome;
  dryRun(relayed());
  // A workspace pod without the relay sidecar is denied.
  const withoutRelay = relayed();
  withoutRelay.spec.containers = withoutRelay.spec.containers.filter(({ name }) => name !== "mcp-relay");
  withoutRelay.spec.volumes = withoutRelay.spec.volumes.filter(({ name }) => name !== "mcp-relay");
  dryRun(withoutRelay, { denied: policyDenial });
  for (const change of [
    (p) => p.spec.containers[2].image = "registry.example.invalid/relay:latest",
    (p) => p.spec.containers[2].env[0].value = "https://other.internal/mcp/agents",
    (p) => p.spec.containers[2].volumeMounts[0].readOnly = false,
    (p) => p.spec.volumes.at(-1).secret.secretName = "other-ca",
    (p) => Object.assign(p.spec.containers[2].securityContext, {
      privileged: true, allowPrivilegeEscalation: true,
    }),
    (p) => p.spec.containers[2].command = ["/bin/sh"],
    (p) => p.spec.containers[2].volumeMounts.push(
      p.spec.containers[0].volumeMounts.find((m) => m.name === "session-storage")),
    (p) => p.spec.containers[2].readinessProbe.exec.command = ["/bin/true"],
    (p) => p.spec.containers[2].readinessProbe.periodSeconds = 60,
    (p) => p.spec.containers[2].env.push({ name: "NODE_OPTIONS", value: "--require=/mcp-trust/ca.crt" }),
    (p) => p.spec.containers[2].env[0] = { name: "MCP_RELAY_UPSTREAM",
      valueFrom: { configMapKeyRef: { name: "other", key: "url" } } },
    (p) => p.spec.containers[2].args = ["--inspect"],
    (p) => p.spec.containers[2].securityContext.appArmorProfile = { type: "Unconfined" },
    (p) => p.spec.containers[2].securityContext.seLinuxOptions = { type: "spc_t" },
    (p) => p.spec.containers[2].securityContext.runAsGroup = 0,
    (p) => p.spec.volumes.push({ name: "extra-secret", secret: { secretName: "other" } }),
    (p) => p.spec.volumes.at(-1).secret.items[0].key = "tls.key",
  ]) {
    const altered = relayed();
    change(altered);
    // Security context changes hit the guard's separate host-access rule; either rule denies.
    dryRun(altered, { denied: new RegExp(`${policyDenial.source}|The Docker guest restricts host access`) });
  }
}
if (generated) {
  // With an acknowledged sync NFS export the controller gets one more environment variable.
  installChart(optedIn, "--set", "controller.sessionStorage.nfsSyncExport=true");
  const syncController = structuredClone(storedController);
  syncController.spec.containers[0].env.push({ name: "SESSION_STORAGE_NFS_SYNC_EXPORT", value: "true" });
  await eventually(() => dryRun(syncController, { user: replicasetController }));
  dryRun(storedController, { user: replicasetController, denied: policyDenial });
  const wrongSync = structuredClone(syncController);
  wrongSync.spec.containers[0].env.at(-1).value = "false";
  dryRun(wrongSync, { user: replicasetController, denied: policyDenial });
}
if (generated) {
  const args = ["--set", "controller.rollingUpdate.enabled=true", "--set", "controller.rollingUpdate.bootstrap=true"];
  const policies = helm({ ...optedIn, admission: { enabled: true } },
    "--show-only", "templates/docker-admission.yaml", "--show-only", "templates/session-admission.yaml", ...args);
  assert.equal(policies.status, 0, policies.stderr);
  kubectl(["apply", "-f", "-"], { input: policies.stdout });
  const rolling = structuredClone(storedController);
  await eventually(() => dryRun(rolling, { user: replicasetController }));
  const stamped = structuredClone(rolling);
  stamped.spec.containers[0].env.push({ name: "PASEO_SANDBOX_POD_REVISION", value: "a".repeat(64) });
  dryRun(stamped, { user: replicasetController });
  // Both active policies independently deny these Pod shapes. Kubernetes can report either one first.
  const overlappingDenial = /The Docker guest admits only|Only Paseo workspace pods, the Paseo controller/;
  const obsolete = structuredClone(storedController);
  obsolete.spec.containers[0].env.push({ name: "MANUAL_PARKING", value: "local" });
  dryRun(obsolete, { user: replicasetController, denied: overlappingDenial });
  const wrongRevision = structuredClone(stamped);
  wrongRevision.spec.containers[0].env.at(-1).value = "not-a-chart-revision";
  dryRun(wrongRevision, { user: replicasetController, denied: overlappingDenial });
  const wrongIdentity = structuredClone(rolling);
  wrongIdentity.spec.containers[0].env.at(-1).valueFrom.fieldRef.fieldPath = "metadata.namespace";
  dryRun(wrongIdentity, { user: replicasetController, denied: overlappingDenial });
}
console.log("Docker guest allowed and denied admission cases passed with server-side dry-run.");

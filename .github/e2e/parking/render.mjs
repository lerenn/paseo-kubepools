// Run from the isolated handoff directory. Never resolve or pull these images.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { mkdirSync, writeFileSync } from "node:fs";

const chart = "charts/paseo-kubepools";
const prior = "example.invalid/controller@sha256:" + "1".repeat(64);
const next = "binary.invalid/controller@sha256:" + "2".repeat(64);
const appVersion = "0.9.34";
const upgrade = "0.9.35-test.1";

function render(source, image, count, settings) {
  const values = {
    image, installation: { role: "backend" }, namespace: { create: false },
    controller: {
      ...settings, tlsSecretName: "serving", gatewayClientCASecretName: "client-ca",
      sessionStorage: { claimName: "sessions", accessMode: "ReadWriteMany" },
      image: "example.invalid/workspace@sha256:" + "3".repeat(64),
      principals: { worker: { gatewayIdentity: "client.example.test", pools: ["tools"] } },
      pool: { id: "tools", warmPoolCount: count },
      poolDefaults: {
        worktree: { claimName: "trees", basePath: "/workspace", subPath: "projects", pathDepth: 1 },
        mcpRelay: { upstreamURL: "https://relay.example.test/mcp/agents", caSecretName: "relay-ca" },
        container: {
          securityContext: { runAsUser: 1000, runAsGroup: 1000 },
          volumeMounts: [
            { name: "retained", mountPath: "/data", subPath: "account" },
            { name: "transient", mountPath: "/data/scratch" },
          ],
        },
        podSpec: { volumes: [
          { name: "retained", persistentVolumeClaim: { claimName: "data" } },
          { name: "transient", emptyDir: {} },
        ] },
      },
    },
  };
  const manifest = execFileSync("helm", ["template", "handoff", source, "-f", "-", "-s", "templates/controller.yaml"],
    { input: JSON.stringify(values), encoding: "utf8" });
  assert.equal(JSON.parse(manifest.match(/- name: controller\s+image: (.+)/)[1]), image);
  const config = JSON.parse(manifest.match(/^  config\.json: (.+)$/m)[1]);
  const revision = manifest.match(/- name: PASEO_SANDBOX_POD_REVISION\s+value: "([a-f0-9]{64})"/)[1];
  const parsed = JSON.parse(config);
  assert.equal(JSON.stringify(parsed), config, "ordered pool JSON must round-trip exactly");
  return { config: parsed, revision };
}

execFileSync("helm", ["package", "current/" + chart, "--version", upgrade, "--app-version", upgrade]);
const archive = "paseo-kubepools-" + upgrade + ".tgz";
const expected = createHash("sha256").update(appVersion + ":" + prior).digest("hex");

// A fresh install can omit these values. For retained work, validate every
// release input before Helm can coalesce a null object into the defaults.
function preflight(pin, effectiveRelay) {
  assert.deepEqual(pin, { appVersion, image: prior, relayImage: effectiveRelay });
  assert.match(pin.relayImage, /@sha256:[0-9a-f]{64}$/);
}
for (const missing of [undefined, null, {}, { appVersion, image: prior }]) {
  assert.throws(() => preflight(missing, prior));
}
const tag = "example.invalid/controller:v0.9.34";
assert.throws(() => preflight({ appVersion, image: prior, relayImage: tag }, tag));
assert.throws(() => preflight({ appVersion, image: prior, relayImage: prior }, tag));

// This projection returns to the previous chart version with a compatible
// reader after new writes. Only the pre-write test may run the old binary.
const restoredImage = "compatible.invalid/controller@sha256:" + "7".repeat(64);
execFileSync("helm", ["package", "current/" + chart, "--version", appVersion, "--app-version", appVersion]);
const restoredChart = "paseo-kubepools-" + appVersion + ".tgz";

// Separate synthetic deployment inputs for each cold journal. The historical chart
// supplied the controller image by default. Some operators pinned a different relay
// and kept an explicit zero and a workload API in the effective controller config.
for (const [name, relayImage, count] of [
  ["stock", prior, 1],
  ["split", "relay-a.invalid/sidecar@sha256:" + "4".repeat(64), 1],
  ["zero", "relay-b.invalid/sidecar@sha256:" + "5".repeat(64), 0],
]) {
  const workspaceRelease = { appVersion, image: prior, relayImage };
  preflight(workspaceRelease, relayImage);
  const before = render("previous/" + chart, prior, count, { manualParking: { enabled: true } });
  const after = render(archive, next, count, { workspaceRelease, disableIdleEviction: true });
  const restored = render(restoredChart, restoredImage, count, { workspaceRelease, disableIdleEviction: true });
  assert.equal(restored.revision, expected);
  const drift = render(archive, next, count, { disableIdleEviction: true });
  assert.equal(before.revision, expected);
  assert.equal(after.revision, expected);
  assert.notEqual(drift.revision, expected);
  assert.equal(before.config.pools.tools.mcpRelay.image, prior);
  assert.equal(after.config.pools.tools.mcpRelay.image, relayImage);
  assert.equal(drift.config.pools.tools.mcpRelay.image, next);

  // Apply the historical relay overlay only to the initial input, before any launch.
  before.config.pools.tools.mcpRelay.image = relayImage;
  const inputs = { before, after, restored, drift };
  if (count === 0) {
    // The default chart omits zero. Preserve it in the projected configuration
    // and keep the unmodified pool as a negative control.
    assert.equal(after.config.pools.tools.warmPoolCount, undefined);
    inputs.omitted = structuredClone(after);
    for (const { config } of [before, after, restored, drift]) config.pools.tools.warmPoolCount = 0;
    for (const { config } of Object.values(inputs)) {
      config.workloadAPI = {
        port: 9443, audience: "tasks", serviceAccount: "member", path: "/v1/tasks", stream: "attach",
        sizeHeader: "X-Input-Size", maxSize: 4096, maxBodyBytes: 16384,
        pools: { tools: {
          namePrefix: "task-", ownerLabel: "example.org/parent", ttlSecondsAfterFinished: 120,
          container: { name: "renderer", image: "worker.invalid/render@sha256:" + "6".repeat(64),
            command: ["/render"], args: ["wait"], securityContext: { allowPrivilegeEscalation: false } },
          inputCommand: ["/render", "read"], streamCommand: ["/render", "attach"],
        } },
      };
    }
  }
  for (const candidate of [after, restored]) {
    assert.equal(JSON.stringify(candidate.config.pools), JSON.stringify(before.config.pools));
    assert.deepEqual(candidate.config.workloadAPI, before.config.workloadAPI);
  }
  mkdirSync(name);
  for (const [phase, { config, revision }] of Object.entries(inputs)) {
    writeFileSync(name + "/" + phase + ".json", JSON.stringify(config));
    writeFileSync(name + "/" + phase + ".revision", revision);
  }
}

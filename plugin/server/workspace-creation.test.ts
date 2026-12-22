import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { executionKey, withWorkspaceExecution } from "../shared/execution.js";
import { settingsSchema } from "../shared/settings.js";
import { prepareWorkspaceCreation, workspaceCreationExecution } from "./workspace-creation.js";

const preferred = { connectionId: "gateway", pool: "standard", privileged: false };
const alternate = { connectionId: "gateway", pool: "alternate", privileged: false };
const gateway = {
  id: "gateway", name: "Gateway", gateway: true,
  controllerUrl: "https://fixture.invalid", tokenFile: "/fixture/token",
};
const config = settingsSchema.parse({ connections: [gateway], defaultExecution: preferred });
const pools = async () => [
  { id: "standard", label: "Renamed standard", privileged: false },
  { id: "alternate", label: "Alternate", privileged: false },
];

test("the documented workspace metadata examples select the exact authorized pools", async () => {
  const guide = readFileSync(new URL("../../docs/workspace-metadata.md", import.meta.url), "utf8");
  const examples = [...guide.matchAll(/```json\r?\n([\s\S]*?)\r?\n```/g)];
  assert.equal(executionKey, "kubernetes-sandbox.execution");
  const host = settingsSchema.parse({ connections: [{ ...gateway, id: "standard" }], requirePool: true });
  const discover = async () => [...await pools(), { id: "docker", label: "Pod + Docker", privileged: true }];
  const choices = await Promise.all(examples.map(([, json]) => workspaceCreationExecution(host, JSON.parse(json!), discover)));
  assert.deepEqual(choices, [
    { connectionId: "standard", pool: "standard", privileged: false },
    { connectionId: "standard", pool: "docker", privileged: true },
  ]);
});

test("removed profile choices explain how to select a pool before discovery or fallback", async () => {
  let lookups = 0;
  const discover = async () => { lookups++; return pools(); };
  const old = { connectionId: "gateway", profile: "standard", privileged: false };
  for (const value of [old, { ...old, pool: "standard" }, { ...old, pool: "alternate" }]) {
    await assert.rejects(workspaceCreationExecution(config, { [executionKey]: value }, discover),
      /Invalid metadata "kubernetes-sandbox\.execution".*workspace.*"profile".*"pool"/);
  }
  await assert.rejects(workspaceCreationExecution(config, {
    [executionKey]: { ...preferred, extra: "unrelated-value" },
  }, discover), (error: Error) => {
    assert.match(error.message, /"connectionId".*"pool".*"privileged"/);
    assert.doesNotMatch(error.message, /unrelated-value/);
    return true;
  });
  assert.equal(lookups, 0);
});

test("a host's saved default fills an empty request and explicit choices take precedence", async () => {
  const reloaded = settingsSchema.parse(JSON.parse(JSON.stringify(config)));
  assert.deepEqual(await workspaceCreationExecution(reloaded, {}, pools), preferred);
  assert.deepEqual(await workspaceCreationExecution(config, { [executionKey]: alternate }, pools), alternate);
  assert.equal(await workspaceCreationExecution(config, { [executionKey]: "local" }, pools), "local");
  for (const settings of [{}, { ...config, defaultExecution: null }]) {
    assert.equal(await workspaceCreationExecution(settingsSchema.parse(settings), {}, pools), undefined);
  }
  assert.deepEqual(withWorkspaceExecution(reloaded, [{ id: "existing" }]).workspaces, []);
});

test("revoked, unreachable, removed and privilege-changed defaults require an override", async () => {
  const revoked = async () => [{ id: "alternate", label: "Alternate", privileged: false }];
  await assert.rejects(workspaceCreationExecution(config, {}, revoked), /Default Execution pool is unavailable/);
  assert.deepEqual(await workspaceCreationExecution(config, { [executionKey]: alternate }, revoked), alternate);

  const offline = async () => { throw new Error("Unavailable"); };
  await assert.rejects(workspaceCreationExecution(config, {}, offline), /pools could not be checked/);
  assert.equal(await workspaceCreationExecution(config, { [executionKey]: "local" }, offline), "local");

  await assert.rejects(workspaceCreationExecution({ ...config, connections: [] }, {}, pools), /Gateway "gateway" is unavailable/);
  await assert.rejects(workspaceCreationExecution(config, {}, async () => [
    { id: "standard", label: "Standard", privileged: true },
  ]), /privilege changed/);
});

test("current host policy rejects Local even when the preference was previously allowed", async () => {
  const local = settingsSchema.parse({ defaultExecution: "local" });
  assert.equal(await workspaceCreationExecution(local, undefined, pools), "local");
  await assert.rejects(workspaceCreationExecution({ ...local, requirePool: true }, {}, pools), /requires a pool/);
  await assert.rejects(workspaceCreationExecution({ ...config, requirePool: true }, { [executionKey]: "local" }, pools), /requires a pool/);
});

test("native setup receives the chosen workspace metadata and original source", async () => {
  const request = {
    workspaceId: "workspace",
    source: { kind: "directory" as const, path: "/workspace" },
    metadata: { extra: "kept" },
  };
  const selected = await prepareWorkspaceCreation(config, request, pools);
  assert.deepEqual(selected, { ...request, metadata: { extra: "kept", [executionKey]: preferred } });
  assert.equal(selected?.source, request.source);
  await assert.rejects(prepareWorkspaceCreation(
    { ...config, defaultExecution: null, requirePool: true }, request, pools,
  ), /Select one in Execution before creating the workspace/);
});

test("a caller's metadata (no screen involved) is validated with errors that name the valid values", async () => {
  await assert.rejects(workspaceCreationExecution(config, { [executionKey]: "pod" }, pools), /Invalid metadata "kubernetes-sandbox.execution".*"local"/);
  await assert.rejects(workspaceCreationExecution(config, { [executionKey]: { connectionId: "gateway", pool: "standard" } }, pools), /Invalid metadata/);
  await assert.rejects(workspaceCreationExecution(config, { [executionKey]: { ...preferred, connectionId: "nope" } }, pools), /Gateway "nope" is unavailable.*configured: gateway/);
  await assert.rejects(workspaceCreationExecution(config, { [executionKey]: { ...preferred, pool: "docker" } }, pools), /"docker" with privileged: false.*valid: standard \(privileged: false\), alternate \(privileged: false\)/);
});

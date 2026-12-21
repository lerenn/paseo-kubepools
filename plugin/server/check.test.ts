import { executionPool } from "../shared/contracts.js";
import assert from "node:assert/strict";
import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { checkController } from "./check.js";

test("checks credential files independently before making controller requests", async (t) => {
  const directory = await mkdtemp(join(tmpdir(), "workspace-check-"));
  t.after(() => rm(directory, { recursive: true, force: true }));

  const tokenFile = join(directory, "token");
  const caFile = join(directory, "ca");
  const connection = { controllerUrl: "https://gateway.example.internal", tokenFile, caFile };
  const calls: string[] = [];
  const api = {
    health: async () => { calls.push("health"); return { type: "gateway" as const }; },
    pools: async () => { calls.push("pools"); return []; },
  };
  const statuses = async (caPath = caFile) => {
    const { checks } = await checkController({ ...connection, caFile: caPath }, api);
    assert.ok(!JSON.stringify(checks).includes("token-secret"));
    return Object.fromEntries(checks.map(({ id, status }) => [id, status]));
  };

  assert.deepEqual(await statuses(), { url: "ok", token: "fail", ca: "fail", reach: "unknown", auth: "unknown" });
  await writeFile(tokenFile, "token-secret");
  assert.deepEqual(await statuses(directory), { url: "ok", token: "ok", ca: "fail", reach: "unknown", auth: "unknown" });
  assert.deepEqual(calls, []);

  await writeFile(caFile, "test-ca");
  assert.deepEqual(await statuses(), { url: "ok", token: "ok", ca: "ok", reach: "ok", auth: "ok" });
  assert.deepEqual(await statuses(""), { url: "ok", token: "ok", reach: "ok", auth: "ok" });
  assert.deepEqual(calls, ["health", "pools", "health", "pools"]);
});

test("pool discovery keeps resource metadata optional and preserves configured quantities", () => {
  const pool = { id: "standard", label: "Standard", privileged: false };
  assert.deepEqual(executionPool.parse(pool), pool);
  const withResources = {
    ...pool,
    resources: [{ kind: "main", name: "main", requests: { cpu: "250m", "ephemeral-storage": "1Gi" }, limits: {} }],
  };
  assert.deepEqual(executionPool.parse(withResources), withResources);
});

test("a rejected Gateway identity prevents sending a credential", async (t) => {
  const directory = await mkdtemp(join(tmpdir(), "workspace-check-"));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const tokenFile = join(directory, "token");
  await writeFile(tokenFile, "token-secret");
  const connection = { controllerUrl: "https://gateway.example.internal", tokenFile, caFile: "" };
  const rejected = await checkController(connection, {
    health: async () => { throw new Error("Gateway identity rejected"); },
    pools: async () => assert.fail("sent a credential to an unverified endpoint"),
  });
  assert.equal(rejected.checks.find(({ id }) => id === "reach")?.status, "fail");
  const pools = async () => [];
  assert.equal((await checkController(connection, { health: async () => ({ type: "gateway" }), pools })).type, "gateway");
});

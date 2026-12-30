import assert from "node:assert/strict";
import { test } from "node:test";
import { readFileSync } from "node:fs";
import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";
import { executionKey, withWorkspaceExecution } from "../shared/execution.js";
import { poolSettings, settingsSchema } from "../shared/settings.js";

test("removed settings cannot silently change routing or broaden setup", () => {
  const id = "wks_example";
  const old = { connectionId: "standard", profile: "tools", privileged: false };
  const current = { connectionId: "standard", pool: "tools", privileged: false };
  const setup = { repository: "/tree", command: ["setup"] };
  const connections = [{ id: "standard", name: "Standard", gateway: true }];
  for (const input of [
    { requireSandboxProfile: true }, { requirePool: false, requireSandboxProfile: false },
    { defaultExecution: old }, { defaultExecution: { ...old, ...current } },
    { workspaces: [{ id, ...old }] }, { workspaces: [{ id, ...old, ...current }] },
    { worktreeSetup: [{ ...setup, profiles: ["standard/tools"] }] },
    { worktreeSetup: [{ ...setup, pools: [], profiles: [] }] },
  ]) assert.equal(settingsSchema.safeParse({ connections, ...input }).success, false);
  assert.throws(() => withWorkspaceExecution(settingsSchema.parse({}), [{ id, metadata: { [executionKey]: old } }]));
});

test("canonical choices preserve opaque IDs, privileges and host overrides", () => {
  const connections = [{ id: "standard", name: "Standard", gateway: true }];
  const assignments = Array.from({ length: 8 }, (_, index) => ({
    id: "wks_example_" + index,
    connectionId: "standard", pool: "tools", privileged: index === 1,
  }));
  const entries = assignments.map(({ id, ...choice }) => ({ id, metadata: { [executionKey]: choice } }));
  assert.deepEqual(withWorkspaceExecution(settingsSchema.parse({ connections }), entries).workspaces, assignments);
  const override = { ...assignments[0]!, pool: "other", privileged: true };
  const config = settingsSchema.parse({ connections, localWorkspaces: [assignments[1]!.id], workspaces: [override] });
  assert.deepEqual(withWorkspaceExecution(config, entries).workspaces, [override, ...assignments.slice(2)]);
});

test("Paseo stores KubePools host settings in plugin-settings/kubepools/config.json", () => {
  const manifest = JSON.parse(readFileSync(new URL("../paseo-plugin.json", import.meta.url), "utf8"));
  assert.equal(manifest.name, "KubePools");
  assert.equal(poolSettings.scope, "host");
  assert.equal(`${manifest.id}/${poolSettings.id}.json`, "kubepools/config.json");
});

test("KubePools registration keeps the screen and sidebar IDs", async (t) => {
  t.mock.module("@getpaseo/plugin/client/ui", { namedExports: { SidebarRow: "row" } });
  t.mock.module("../client/screen.tsx", { namedExports: { KubePoolsScreen: "screen" } });
  t.mock.module("../client/execution.tsx", { namedExports: { ExecutionField: "field" } });
  t.mock.module("../client/workspace-badge.tsx", { namedExports: { kubernetesIcon: "icon", PoolWorkspaceBadge: "badge" } });
  const { default: contribute } = await import("../index.client.js");
  const save = () => () => {};
  const register = ({ id, title }: { id: string; title: string }) => {
    assert.equal(id, "sandbox");
    assert.equal(title, "KubePools");
    return () => {};
  };
  contribute({ addNewWorkspaceItem: save, addWorkspaceRowBadgeItem: save, addScreen: register,
    addSidebarHeaderItem(item: { id: string; title: string; Component: Function }) {
      assert.equal(item.Component({}).props.label, "KubePools");
      return register(item);
    } } as unknown as Parameters<typeof contribute>[0])();
});

test("the launcher requires canonical pool flags", () => {
  const cli = fileURLToPath(new URL("../launcher/workspace-exec.mjs", import.meta.url));
  const run = (...args: string[]) => spawnSync(process.execPath, [cli, ...args], { encoding: "utf8" }).stderr;
  assert.match(run("--pool", "tools"), /--url.*required/);
  assert.match(run("--profile", "tools"), /removed.*--pool/);
  assert.match(run("--pool", "tools", "--profile", "tools"), /removed.*--pool/);
  assert.match(run("--pool", "tools", "--pool", "other"), /Conflicting --pool/);
});

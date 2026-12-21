import assert from "node:assert/strict";
import { test } from "node:test";
import { readFileSync } from "node:fs";
import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";
import { executionKey, withWorkspaceExecution } from "../shared/execution.js";
import { settingsSchema } from "../shared/settings.js";
import { instanceLabel } from "../shared/instance.js";

test("old settings and saved choices retain the exact logical workspace ID", () => {
  const id = "sbx-" + "7".repeat(32);
  const old = { connectionId: "standard", profile: "tools", privileged: false };
  const current = { connectionId: "standard", pool: "tools", privileged: false };
  const setup = { repository: "/tree", command: ["setup"] };
  const connections = [{ id: "standard", name: "Standard", gateway: true }];
  const previous = settingsSchema.parse({ connections, requireSandboxProfile: true, defaultExecution: old,
    workspaces: [{ id, ...old }], worktreeSetup: [{ ...setup, profiles: ["standard/tools"] }] });
  const expected = settingsSchema.parse({ connections, requirePool: true, defaultExecution: current,
    workspaces: [{ id, ...current }], worktreeSetup: [{ ...setup, pools: ["standard/tools"] }] });
  assert.deepEqual(previous, expected);
  assert.deepEqual(withWorkspaceExecution(settingsSchema.parse({}), [{ id, metadata: { [executionKey]: old } }]).workspaces,
    [{ id, ...current }]);
  assert.deepEqual(settingsSchema.parse({ connections, requirePool: true, requireSandboxProfile: true,
    defaultExecution: { ...old, ...current }, workspaces: [{ id, ...old, ...current }],
    worktreeSetup: [{ ...setup, profiles: ["standard/tools"], pools: ["standard/tools"] }] }), expected);
  assert.equal(settingsSchema.parse({ requirePool: false, requireSandboxProfile: false }).requirePool, false);
  assert.deepEqual(settingsSchema.parse({ worktreeSetup: [{ ...setup, pools: [], profiles: [] }] }).worktreeSetup[0]?.pools, []);
  for (const conflict of [{ requirePool: false, requireSandboxProfile: true },
    { defaultExecution: { ...old, pool: "other" } }, { workspaces: [{ id, ...old, pool: "other" }] },
    { worktreeSetup: [{ ...setup, pools: ["standard/tools"], profiles: [] }] }]) {
    assert.equal(settingsSchema.safeParse({ connections, ...conflict }).success, false);
  }
  assert.equal(instanceLabel(id), "workspace-" + "7".repeat(32));
  for (const literal of ["sbx-custom", id + "7", id.toUpperCase(), "ws-12"]) assert.equal(instanceLabel(literal), literal);
});

test("KubePools registration keeps the installed plugin and screen IDs", async (t) => {
  const manifest = JSON.parse(readFileSync(new URL("../paseo-plugin.json", import.meta.url), "utf8"));
  assert.equal(manifest.id, "kubernetes-sandbox");
  assert.equal(manifest.name, "KubePools");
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

test("the launcher accepts matching pool flags and rejects conflicting values", () => {
  const cli = fileURLToPath(new URL("../launcher/workspace-exec.mjs", import.meta.url));
  const run = (...args: string[]) => spawnSync(process.execPath, [cli, ...args], { encoding: "utf8" }).stderr;
  for (const flag of ["--profile", "--pool"]) assert.match(run(flag, "tools"), /--url.*required/);
  assert.match(run("--profile", "tools", "--pool", "tools"), /--url.*required/);
  assert.match(run("--pool", "tools", "--profile", "other"), /must agree/);
});

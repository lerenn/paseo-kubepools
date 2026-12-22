import assert from "node:assert/strict";
import { test } from "node:test";
import { createElement, type ElementType } from "react";
import { act, create, type ReactTestRenderer } from "react-test-renderer";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { workspaceBadges, type BadgeAssignment, type WorkspaceBadge } from "../shared/contracts.js";
import { settingsSchema } from "../shared/settings.js";

test("the sidebar shares one read, shows a fresh parked result only on its own row and clears stale observations", async t => {
  Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true });
  t.mock.module("react-native", { namedExports: { Text: "text", View: "view", Pressable: "button", TextInput: "input" } });
  t.mock.module("@getpaseo/plugin/client/ui", {
    namedExports: { Icon: "icon", TextInput: "input", WorkspaceRowBadge: "badge" },
  });
  const a = { workspaceId: "a", pool: "compute", privileged: true };
  const b = { workspaceId: "b", pool: "standard", privileged: false };
  const values = settingsSchema.parse({
    connections: [{ id: "demo", name: "Demo", gateway: true, controllerUrl: "https://gateway", tokenFile: "/token" }],
    workspaces: [a, b].map(({ workspaceId, ...route }) => ({ ...route, id: workspaceId, connectionId: "demo" })),
    localWorkspaces: ["local"],
  });
  const paused: WorkspaceBadge = { ...a, label: "Compute (privileged)", poolPrivilege: true, sandbox: "absent", parked: true };
  const running: WorkspaceBadge = { ...b, label: "Pod", sandbox: "running" };
  let revision = "r", fail = false, calls = 0;
  let result = [paused, running];
  let delay: Promise<void> | undefined;
  let last: BadgeAssignment[] = [];
  const read = async (input: typeof workspaceBadges.input._output) => {
    calls++;
    last = input.rows;
    const snapshot = result;
    await delay;
    if (fail) throw new Error("Offline");
    return snapshot;
  };
  t.mock.module("@getpaseo/plugin/client", { namedExports: {
    useSettings: () => ({ status: "ready", revision, values }),
    usePaseo: () => ({}),
    useRpc: (rpc: unknown) => { assert.equal(rpc, workspaceBadges); return read; },
  } });
  const { PoolWorkspaceBadge } = await import("../client/workspace-badge.js");
  const { clearParkedBadge } = await import("../client/badge-queries.js");
  const client = new QueryClient();
  const key = ["workspace-badges", "host", "r", "demo"];
  const render = (host = "host") => createElement(QueryClientProvider, { client },
    ...["a", "b", "b", "local"].map((workspaceId, i) => createElement(PoolWorkspaceBadge as ElementType,
      { key: i, workspaceId, host: { id: host }, layout: { compact: true } })));
  const settle = () => act(async () => { await new Promise(resolve => setTimeout(resolve, 35)); });
  let view!: ReactTestRenderer;
  await act(async () => { view = create(render()); });
  t.after(async () => { await act(async () => view.unmount()); client.clear(); });
  const rows = () => view.root.findAllByType("badge" as ElementType).map(node => node.props);
  await settle();
  assert.equal(calls, 1);
  assert.deepEqual(last, [a, b]);
  assert.deepEqual(rows().map(row => row.label), ["Compute · Parked", "Pod", "Pod"]);
  assert.equal(rows()[0].icon, "Pause");
  assert.equal(rows()[0].accessibilityLabel, "Pool: Compute, privileged, Parked");
  assert.match(rows()[1].icon.svg, /#326CE5/);

  async function refresh(next: WorkspaceBadge[]) {
    result = next;
    await act(async () => { await client.refetchQueries({ queryKey: key }); });
    await settle();
  }
  const both = [paused, { ...running, sandbox: "absent", parked: true } as const];
  await refresh([{ ...a, label: "Compute", sandbox: "absent", availability: "no_active_instance" },
    { ...running, sandbox: "unknown", noVisiblePods: true, availability: "gateway_unavailable" }]);
  assert.deepEqual(rows().map(r => r.label), ["Compute · No active Pod", "Pod · No visible Pods", "Pod · No visible Pods"]);
  assert.ok(rows().every(r => r.icon === undefined));
  assert.match(rows()[0].accessibilityLabel, /privileged, No active Pod, Parking requires a running workspace/);
  const changeA = () => act(async () => clearParkedBadge(client, key, "a"));
  await refresh(both);
  assert.equal(rows()[1].icon, "Pause");
  await changeA();
  assert.deepEqual(rows().map(r => r.label), ["Compute", "Pod · Parked", "Pod · Parked"]);
  await refresh(both);
  fail = true;
  await refresh(both);
  await changeA();
  assert.equal(client.getQueryState(key)?.status, "error", "changing A cannot mark the failed poll successful");
  assert.ok(rows().every(r => r.icon !== "Pause"));
  fail = false;
  await refresh(both);
  const cached = client.getQueryData(key);
  await act(async () => view.unmount());
  client.setQueryData(key, cached);
  let resume!: () => void;
  delay = new Promise(resolve => { resume = resolve; });
  await act(async () => { view = create(render()); });
  await settle();
  await changeA();
  assert.ok(rows().every(r => r.icon !== "Pause"), "changing A cannot restore B's pre-mount confirmation");
  resume();
  await settle();
  assert.deepEqual(rows().map(r => r.label), ["Compute", "Pod · Parked", "Pod · Parked"],
    "a poll started before the change can only confirm unaffected rows");
  delay = undefined;
  await refresh([running]);
  assert.equal(rows()[0].label, "Compute");
  assert.equal(rows()[0].accessibilityLabel, "Pool: Compute, privileged");
  await refresh([paused, running]);
  fail = true;
  await refresh([paused]);
  assert.doesNotMatch(rows()[0].label, /Parked/);
  assert.notEqual(rows()[0].icon, "Pause");
  fail = false;
  await refresh([paused]);
  assert.equal(rows()[0].icon, "Pause");
  // A stale cache entry cannot show a parked state, even while the next RPC is delayed.
  await act(async () => { client.setQueryData(key, [paused], { updatedAt: Date.now() - 60_000 }); });
  await settle();
  assert.notEqual(rows()[0].icon, "Pause");
  await refresh([paused]);
  await refresh([{ ...paused, privileged: false }]);
  assert.notEqual(rows()[0].icon, "Pause");
  await refresh([paused]);
  await refresh([{ ...a, label: "Compute", sandbox: "running" }]);
  assert.equal(rows()[0].label, "Compute");
  assert.match(rows()[0].icon.svg, /#326CE5/);

  await refresh([paused]);
  await act(async () => view.unmount());
  client.setQueryData(key, [paused]);
  let release!: () => void;
  delay = new Promise(resolve => { release = resolve; });
  await act(async () => { view = create(render()); });
  await settle();
  assert.notEqual(rows()[0].icon, "Pause");
  // Change host and settings while the old assignment's RPC is in flight.
  result = [running];
  revision = "next";
  await act(async () => view.update(render("other")));
  release();
  await settle();
  assert.notEqual(rows()[0].icon, "Pause");
  assert.equal(rows()[1].label, "Pod");
});

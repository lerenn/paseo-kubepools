import assert from "node:assert/strict";
import { test } from "node:test";
import { createElement, type ElementType } from "react";
import { act, create, type ReactTestRenderer } from "react-test-renderer";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { workspaceBadges, type WorkspaceProgress } from "../shared/contracts.js";
import { settingsSchema } from "../shared/settings.js";

test("workspace badge bounds reconnection and keeps actionable states", async (t) => {
  Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true });
  t.mock.module("react-native", { namedExports: { Text: "text", View: "view", Pressable: "button", TextInput: "input" } });
  t.mock.module("@getpaseo/plugin/client/ui", {
    namedExports: { Icon: "icon", TextInput: "input", WorkspaceRowBadge: "badge" },
  });
  const values = settingsSchema.parse({
    connections: [{ id: "demo", name: "Demo", gateway: true, controllerUrl: "https://gateway", tokenFile: "/token" }],
    workspaces: [{ id: "test", connectionId: "demo", pool: "standard", privileged: false }],
  });
  let progress: WorkspaceProgress = { sandbox: "running" };
  const assignment = { workspaceId: "test", pool: "standard", label: "Pod", privileged: false };
  const getProgress = async () => [{ ...assignment, ...progress }];
  t.mock.module("@getpaseo/plugin/client", { namedExports: {
    useSettings: () => ({ status: "ready", revision: "r", values }),
    usePaseo: () => ({}),
    useRpc: (rpc: unknown) => {
      assert.equal(rpc, workspaceBadges);
      return getProgress;
    },
  } });
  const { PoolWorkspaceBadge } = await import("../client/workspace-badge.js");
  const client = new QueryClient();
  const key = ["workspace-badges", "demo", "r", "demo"];
  client.setQueryData(key, await getProgress());
  let view!: ReactTestRenderer;
  await act(async () => {
    view = create(createElement(QueryClientProvider, { client },
      createElement(PoolWorkspaceBadge as ElementType, { host: { id: "demo" }, workspaceId: "test" })));
  });
  t.after(async () => { await act(async () => view.unmount()); client.clear(); });
  const label = () => view.root.findByType("badge" as ElementType).props.label;
  assert.equal(label(), "Pod");
  const refetch = async (next: WorkspaceProgress) => {
    progress = next;
    await act(async () => {
      await client.refetchQueries({ queryKey: key, exact: true });
      await new Promise((resolve) => setTimeout(resolve, 5));
    });
  };
  const transient = { sandbox: "unknown", instanceLookupError: "transient" } as const;

  await refetch(transient);
  assert.equal(label(), "Pod · Workspace reconnecting…");
  assert.doesNotMatch(view.root.findByType("badge" as ElementType).props.accessibilityLabel, /ready/i);
  await refetch(transient);
  assert.equal(label(), "Pod · Unavailable");
  await refetch(transient);
  assert.equal(label(), "Pod · Unavailable");

  await refetch({ sandbox: "running" });
  assert.equal(label(), "Pod");
  await refetch(transient);
  assert.equal(label(), "Pod · Workspace reconnecting…");
  await act(async () => {
    const active = client.getQueryData<Array<{poll: number}>>(key)![0]!;
    client.setQueryData(key, [{ ...assignment, ...transient, poll: active.poll, reconnectUntil: Date.now() + 50 }]);
  });
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 75));
  });
  assert.equal(label(), "Pod · Unavailable");

  await act(async () => { client.setQueryData(key, [{ ...assignment, ...transient }], { updatedAt: Date.now() - 60_000 }); });
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 10)); });
  assert.equal(label(), "Pod", "a cached error must not bypass freshness");

  await refetch({ sandbox: "unknown", instanceLookupError: "controller-draining" });
  assert.equal(label(), "Pod · Waiting for previous controller");
  await refetch({ sandbox: "unknown", instanceLookupError: "unauthorized" });
  assert.equal(label(), "Pod · Workspace access denied");
  await refetch({ sandbox: "unknown" });
  assert.equal(label(), "Pod · Unavailable");
  await refetch({ sandbox: "unknown", noVisiblePods: true, availability: "gateway_unavailable" });
  assert.equal(label(), "Pod · No visible Pods");
  assert.match(view.root.findByType("badge" as ElementType).props.accessibilityLabel, /Gateway could not verify/);
  await refetch({ sandbox: "unknown", noVisiblePods: true, availability: "not_enrolled" });
  assert.equal(label(), "Pod · Parking off");
  assert.match(view.root.findByType("badge" as ElementType).props.accessibilityLabel, /Parking is not enabled/);
  await refetch({ sandbox: "unknown", noVisiblePods: true, availability: "no_route" });
  assert.equal(label(), "Pod · No active route");
  assert.notEqual(view.root.findByType("badge" as ElementType).props.icon, "Pause");
  assert.match(view.root.findByType("badge" as ElementType).props.accessibilityLabel, /Parking is unavailable until you launch/);
  await refetch({ sandbox: "absent", availability: "no_active_instance" });
  assert.equal(label(), "Pod · No active Pod");
  for (const availability of ["parking", "queued", "restoring"] as const) {
    await refetch({ sandbox: "unknown", availability });
    assert.equal(label().toLowerCase(), "pod · " + availability);
    assert.notEqual(view.root.findByType("badge" as ElementType).props.icon, "Pause");
  }
  await refetch({ sandbox: "starting", availability: "not_enrolled" });
  assert.equal(label(), "Pod · Provisioning workspace…");
  await refetch({ ...transient, setup: { state: "failed", startedAt: "2026-12-07" } });
  assert.equal(label(), "Pod · Setup failed");

  for (const [workspace, suffix] of [
    ["starting", "Provisioning workspace…"], ["failed", "Workspace failed"],
    ["stopping", "Workspace stopping"], ["stuck", "Workspace stuck stopping"],
  ] as const) {
    await refetch({ sandbox: workspace });
    assert.equal(label(), `Pod · ${suffix}`);
  }
});

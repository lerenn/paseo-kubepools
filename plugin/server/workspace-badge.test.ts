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
  let progress: WorkspaceProgress & { reconnecting?: boolean } = { sandbox: "running" };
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
  const { PoolWorkspaceBadge, poolBadgeIcon } = await import("../client/workspace-badge.js");
  const client = new QueryClient();
  const key = ["workspace-badges", "demo", "r", "demo"];
  client.setQueryData(key, await getProgress());
  let view!: ReactTestRenderer;
  await act(async () => {
    view = create(createElement(QueryClientProvider, { client },
      createElement(PoolWorkspaceBadge as ElementType, { host: { id: "demo" }, workspaceId: "test" })));
  });
  t.after(async () => { await act(async () => view.unmount()); client.clear(); });
  const badge = () => view.root.findByType("badge" as ElementType).props;
  const label = () => badge().label;
  const assertPoolOnly = () => {
    assert.equal(label(), "Pod");
    assert.equal(badge().icon, poolBadgeIcon);
    assert.equal(badge().accessibilityLabel, "Pool: Pod");
  };
  assertPoolOnly();
  const refetch = async (next: typeof progress) => {
    progress = next;
    await act(async () => {
      await client.refetchQueries({ queryKey: key, exact: true });
      await new Promise((resolve) => setTimeout(resolve, 5));
    });
  };
  await refetch({ sandbox: "running", reconnecting: true });
  assert.equal(label(), "Pod · Workspace reconnecting…");
  await refetch({ sandbox: "running" });
  assertPoolOnly();
  const transient = { sandbox: "unknown", instanceLookupError: "transient" } as const;

  await refetch(transient);
  assert.equal(label(), "Pod · Workspace reconnecting…");
  assert.doesNotMatch(view.root.findByType("badge" as ElementType).props.accessibilityLabel, /ready/i);
  await refetch(transient);
  assertPoolOnly();
  await refetch(transient);
  assertPoolOnly();

  await refetch({ sandbox: "running" });
  assertPoolOnly();
  await refetch(transient);
  assert.equal(label(), "Pod · Workspace reconnecting…");
  await act(async () => {
    const active = client.getQueryData<Array<{poll: number}>>(key)![0]!;
    client.setQueryData(key, [{ ...assignment, ...transient, poll: active.poll, reconnectUntil: Date.now() + 50 }]);
  });
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 75));
  });
  assertPoolOnly();

  await act(async () => { client.setQueryData(key, [{ ...assignment, ...transient }], { updatedAt: Date.now() - 60_000 }); });
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 10)); });
  assert.equal(label(), "Pod", "a cached error must not bypass freshness");

  await refetch({ sandbox: "unknown", instanceLookupError: "controller-draining" });
  assert.equal(label(), "Pod · Waiting for previous controller");
  await refetch({ sandbox: "unknown", instanceLookupError: "unauthorized" });
  assert.equal(label(), "Pod · Workspace access denied");
  await refetch({ sandbox: "unknown" });
  assertPoolOnly();
  await refetch({ sandbox: "absent", availability: "no_active_instance" });
  assertPoolOnly();
  for (const availability of ["gateway_unavailable", "authority_unavailable", "not_enrolled",
    "no_route", "parking", "queued", "restoring", undefined] as const) {
    await refetch({ sandbox: "unknown", noVisiblePods: true, availability });
    assertPoolOnly();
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

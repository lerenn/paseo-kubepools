import assert from "node:assert/strict";
import { test } from "node:test";
import { createElement, type ElementType } from "react";
import { act, create, type ReactTestRenderer } from "react-test-renderer";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { PluginHandlerContext, PluginServerContext } from "@getpaseo/plugin/server";
import type { z } from "zod";
import { controllerCheck, podsList, portForwards, instanceStop, workspaceBadges, workspacesList } from "../shared/contracts.js";
import { settingsSchema } from "../shared/settings.js";
import type { ParkingChange, ParkingQuery } from "../shared/parking.js";

test("Workspaces distinguishes unsent refusals from lost replies and restores the original request on reopen", async (t) => {
  Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true });
  t.mock.module("react-native", { namedExports: {
    Text: "text", View: "view", Pressable: "button", StyleSheet: { create: (styles: unknown) => styles },
  } });
  t.mock.module("@getpaseo/plugin/client/ui", { namedExports: {
    ExternalLink: "link", Icon: "icon", Loading: "loading", ScrollView: "scroll", WorkspaceRowBadge: "badge",
    Select: "select", SettingsSelect: "select", SettingsSwitch: "switch", TextInput: "input",
  } });
  const workspaceId = "target";
  const revision = "a".repeat(64), next = "b".repeat(64);
  const values = settingsSchema.parse({ connections: [{ id: "remote", name: "Remote", gateway: true,
    controllerUrl: "https://gateway.example.test", tokenFile: "/token" }],
    workspaces: [workspaceId, "other"].map(id => ({ id, connectionId: "remote", pool: "compute", privileged: true })) });
  const row = { id: workspaceId, name: "Sample", directory: "/sample", sandbox: "running",
    assignedConnection: "remote", assignedPool: "compute", assignedPrivilege: true, createdWithPool: true };
  const granted = [{ id: "compute", label: "Compute", privileged: true }];
  const changes: ParkingChange[] = [];
  const reads: ParkingQuery[] = [];
  let stops = 0, discover = true, lose = true, refuseReturn = true, includeRecovery = true;
  let observed = "running";
  let reason: string | undefined;
  let badgeReads = 0;
  t.mock.module(new URL("./controller.ts", import.meta.url), { namedExports: {
    pools: async () => {
      if (!discover) throw new Error("Discovery unavailable");
      return granted;
    },
    parkingRequest: async (_: unknown, action: string, input: ParkingChange, beforeSend?: () => void) => {
      if (action === "status") {
        reads.push(input);
        if (reason) {
          const running = reason === "activity_unverified";
          return { workspaceId, state: running ? "running" : "held", revision: running ? revision : "unavailable",
            canPark: false, canRequeue: false, holdReason: reason };
        }
        if (!changes.length) return { workspaceId, state: "running", canPark: true, canRequeue: false, revision };
        if (lose) {
          lose = false;
          throw new Error("Lookup unavailable");
        }
        const returning = changes.length === 3;
        return { workspaceId, state: returning ? "running" : "parked", canPark: false,
          canRequeue: !returning && !input.operationId, operationId: returning ? changes[2].operationId : changes[0].operationId,
          revision: returning ? revision : next };
      }
      beforeSend!();
      changes.push(input);
      if (action === "park") throw new Error("Lost response");
      assert.equal(action, "requeue");
      if (refuseReturn) {
        refuseReturn = false;
        return { workspaceId, operationId: input.operationId, state: "held", revision: "unavailable",
          canPark: false, canRequeue: false, holdReason: "not_eligible" };
      }
      return { workspaceId, state: "restoring", operationId: input.operationId, canPark: false, canRequeue: false, revision };
    },
  } });
  const { registerParking } = await import("./parking.js");
  const handlers = new Map<unknown, (input: unknown) => Promise<unknown>>();
  const context = { paseo: { workspaces: { ref: () => ({ refresh: async () => row }) } } } as unknown as PluginHandlerContext;
  const guard = registerParking({
    handle(contract: { input: z.ZodType; output: z.ZodType }, fn: (input: unknown, ctx: PluginHandlerContext) => Promise<unknown>) {
      handlers.set(contract, async input => contract.output.parse(await fn(contract.input.parse(input), context)));
    },
  } as unknown as PluginServerContext, {
    settings: { read: async () => ({ status: "ready", revision: "r", values }), subscribe: () => () => {} },
    reserve: () => () => {}, unavailable: () => false, busy: () => false,
  });
  t.mock.module("@getpaseo/plugin/client", { namedExports: {
    usePaseo: () => ({}),
    useSettings: () => ({ status: "ready", revision: "r", values }),
    useRpc: (rpc: unknown) => async (input: unknown) => {
      if (rpc === workspaceBadges) {
        badgeReads++;
        return values.workspaces.map(({ id }) =>
          ({ workspaceId: id, pool: "compute", privileged: true, label: "Compute", sandbox: "absent", parked: true }));
      }
      if (rpc === workspacesList) return workspacesList.output.parse({
        workspaces: [{ ...row, parking: includeRecovery ? guard.recovery(workspaceId) : undefined,
          ...(observed === "parked" ? { sandbox: "unknown", parked: true } :
            observed === "empty" ? { sandbox: "unknown", noVisiblePods: true, availability: "gateway_unavailable" } : {}) }],
      });
      if (rpc === controllerCheck) return { checks: [], pools: granted };
      if (rpc === podsList) return { pods: [], waiting: [], unavailable: [] };
      if (rpc === portForwards) return { forwards: [] };
      if (rpc === instanceStop) { stops++; return {}; }
      return handlers.get(rpc)!(input);
    },
  } });
  const { KubePoolsScreen } = await import("../client/screen.js");
  const { Button } = await import("../client/components.js");
  const theme = { colors: new Proxy({}, { get: () => "#eeeeee" }) };
  const client = new QueryClient();
  let view!: ReactTestRenderer;
  const open = async () => act(async () => {
    view = create(createElement(QueryClientProvider, { client },
      createElement(KubePoolsScreen as ElementType, { theme, host: { id: "remote" }, layout: { compact: true } })));
  });
  await open();
  const expand = async () => act(async () => view.root.findAllByProps({ "aria-expanded": false })[0]!.props.onPress());
  await expand();
  t.after(async () => { await act(async () => view.unmount()); client.clear(); });
  const labels = () => view.root.findAllByType(Button).map(b => b.props.label);
  const press = async (label: string) => {
    const button = view.root.findAllByType(Button).find(b => b.props.label === label);
    assert.ok(button && !button.props.disabled, label);
    await act(async () => button.props.onPress());
  };
  const tab = async (name: string) => {
    await act(async () => view.root.findAllByProps({ accessibilityRole: "tab", accessibilityLabel: name })[0]!.props.onPress());
  };
  assert.equal(reads.length, 0);
  // A Ready Pod alone cannot authorize Park. Temporary activity and missing
  // launch evidence share a hold, and a legacy Gateway can still refuse.
  for (const [hold, advice] of [
    ["activity_unverified", /commands, port forwards.*If an administrator confirms missing launch evidence.*next requested normal launch/],
    ["authority_unavailable", /could not verify parking status.*verify the workspace and its storage/],
    ["not_enrolled", /older parking policy.*finish the upgrade/],
  ] as const) {
    reason = hold;
    await press("Parking status");
    assert.match(JSON.stringify(view.toJSON()), advice);
    assert.ok(!labels().some(l => ["Park workspace", "Requeue workspace"].includes(l)));
    assert.equal(changes.length + stops, 0);
  }
  reason = undefined;
  observed = "empty";
  await press("Refresh status");
  assert.match(JSON.stringify(view.toJSON()), /No visible Pods/);
  await press("Parking status");
  assert.doesNotMatch(JSON.stringify(view.toJSON()), /No visible Pods|Park workspace/);
  assert.match(JSON.stringify(view.toJSON()), /Conflicting workspace information/);
  observed = "running";
  await press("Refresh status");
  await press("Parking status");
  discover = false;
  await press("Park workspace");
  assert.equal(changes.length, 0);
  assert.ok(!labels().includes("Check operation"));
  assert.equal(guard.recovery(workspaceId), undefined);
  discover = true;
  await press("Forward ports");
  observed = "parked";
  await press("Refresh status");
  assert.ok(view.root.findAllByType(Button).find(b => b.props.label === "Apply forwards")!.props.disabled);
  await press("Close");
  observed = "running";
  await press("Refresh status");
  await press("Stop workspace");
  assert.ok(!labels().includes("Park workspace"));
  await press("Cancel");
  await press("Parking status");
  await press("Park workspace");
  const first = changes[0].operationId;
  assert.ok(first);
  assert.deepEqual(changes[0], { workspaceId, operationId: first, expectedRevision: revision });
  assert.deepEqual(reads.at(-1), { workspaceId, operationId: first });
  // Reopen before list propagation, then again with a fresh client cache.
  for (const recover of [false, true]) {
    await act(async () => view.unmount());
    includeRecovery = recover;
    if (recover) client.clear();
    await open();
    await expand();
    assert.ok(labels().includes("Check operation"));
    assert.ok(JSON.stringify(view.toJSON()).includes(first));
    assert.equal(changes.length, 1);
  }
  await tab("Pods");
  await tab("Workspaces");
  assert.ok(!labels().some(l => ["Stop workspace", "Forward ports", "Park workspace"].includes(l)));
  await press("Check operation");
  assert.deepEqual(reads.at(-1), { workspaceId, operationId: first });
  assert.ok(!labels().includes("Requeue workspace"));
  observed = "parked";
  await press("Refresh status");
  await press("Parking status");
  assert.deepEqual(reads.at(-1), { workspaceId });
  assert.ok(!labels().includes("Stop workspace"));
  await press("Requeue workspace");
  assert.ok(!labels().some(l => ["Stop workspace", "Forward ports", "Check operation", "Requeue workspace"].includes(l)));
  assert.doesNotMatch(JSON.stringify(view.toJSON()), /Parked/, "a prior Park alone is not current after a refused Requeue");
  assert.throws(() => guard.beginStop(workspaceId));
  await press("Refresh status");
  await press("Parking status");
  assert.deepEqual(reads.at(-1), { workspaceId });
  const { PoolWorkspaceBadge, poolBadgeIcon } = await import("../client/workspace-badge.js");
  let sidebar!: ReactTestRenderer;
  await act(async () => {
    sidebar = create(createElement(QueryClientProvider, { client },
      ...[workspaceId, "other"].map(id => createElement(PoolWorkspaceBadge as ElementType,
        { key: id, host: { id: "remote" }, workspaceId: id }))));
  });
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 40)); });
  const icons = () => sidebar.root.findAllByType("badge" as ElementType).map(node => node.props.icon);
  assert.deepEqual(icons(), ["Pause", "Pause"]);
  const before = badgeReads;
  await press("Parking status");
  await act(async () => { await new Promise(resolve => setTimeout(resolve, 40)); });
  assert.ok(badgeReads > before);
  assert.equal(icons()[0], "Pause");
  await press("Requeue workspace");
  assert.deepEqual(icons(), [poolBadgeIcon, "Pause"]);
  await act(async () => sidebar.unmount());
  const second = changes[2].operationId;
  assert.ok(second && second !== first && second !== changes[1].operationId);
  assert.deepEqual(changes[2], { workspaceId, operationId: second, expectedRevision: next });
  await press("Check operation");
  assert.deepEqual(reads.at(-1), { workspaceId, operationId: second });
  assert.equal(changes.length, 3);
  assert.equal(stops, 0);
});

import assert from "node:assert/strict";
import { test } from "node:test";
import { createElement, type ElementType } from "react";
import { act, create, type ReactTestRenderer } from "react-test-renderer";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { controllerCheck, podsList, portForwards, sandboxStop, workspacesList } from "../shared/contracts.js";
import { settingsSchema } from "../shared/settings.js";
import { parkingLookup, parkSandbox, requeueSandbox, type ParkingChange, type ParkingQuery } from "../shared/parking.js";

test("Workspaces keeps uncertain operations across tabs and editors without allowing Stop or a second write", async (t) => {
  Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true });
  t.mock.module("react-native", { namedExports: {
    Text: "text", View: "view", Pressable: "button", StyleSheet: { create: (styles: unknown) => styles },
  } });
  t.mock.module("@getpaseo/plugin/client/ui", { namedExports: {
    ExternalLink: "link", Icon: "icon", Loading: "loading", ScrollView: "scroll",
    Select: "select", SettingsSelect: "select", SettingsSwitch: "switch", TextInput: "input",
  } });
  const workspaceId = "target";
  const revision = "a".repeat(64), next = "b".repeat(64);
  const values = settingsSchema.parse({ connections: [{ id: "remote", name: "Remote", gateway: true,
    controllerUrl: "https://gateway.example.test", tokenFile: "/token" }] });
  const row = { id: workspaceId, name: "Sample", directory: "/sample", sandbox: "running",
    assignedConnection: "remote", assignedProfile: "compute", assignedPrivilege: true, createdWithProfile: true };
  const changes: ParkingChange[] = [];
  const reads: ParkingQuery[] = [];
  let stops = 0;
  t.mock.module("@getpaseo/plugin/client", { namedExports: {
    useSettings: () => ({ status: "ready", revision: "r", values }),
    useRpc: (rpc: unknown) => async (input: ParkingChange) => {
      if (rpc === workspacesList) return { workspaces: [row] };
      if (rpc === controllerCheck) return { checks: [], profiles: [{ id: "compute", label: "Compute", privileged: true }] };
      if (rpc === podsList) return { pods: [], waiting: [], unavailable: [] };
      if (rpc === portForwards) return { forwards: [] };
      if (rpc === sandboxStop) { stops++; return {}; }
      if (rpc === parkingLookup) {
        reads.push(input);
        if (changes.length < 2) return { workspaceId, state: "running", canPark: true, canRequeue: false, revision };
        return { workspaceId, state: changes.length === 2 ? "parked" : "running", canPark: false,
          canRequeue: !input.operationId, operationId: changes.at(-1)?.operationId, revision: changes.length === 2 ? next : revision };
      }
      changes.push(input);
      if (rpc === parkSandbox) {
        if (changes.length === 1) return { workspaceId, operationId: input.operationId, state: "held",
          holdReason: "not_eligible", revision: "unavailable", canPark: false, canRequeue: false };
        throw new Error("Lost response");
      }
      assert.equal(rpc, requeueSandbox);
      return { workspaceId, state: "restoring", operationId: input.operationId, canPark: false, canRequeue: false, revision };
    },
  } });
  const { SandboxScreen } = await import("../client/screen.js");
  const { Button } = await import("../client/components.js");
  const theme = { colors: new Proxy({}, { get: () => "#eeeeee" }) };
  const client = new QueryClient();
  let view!: ReactTestRenderer;
  await act(async () => {
    view = create(createElement(QueryClientProvider, { client },
      createElement(SandboxScreen as ElementType, { theme, host: { id: "remote" }, layout: { compact: true } })));
  });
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
  await press("Parking status");
  assert.equal(changes.length, 0);
  await press("Park sandbox");
  assert.ok(!labels().includes("Check operation"));
  await press("Forward ports");
  await press("Close");
  await press("Stop sandbox");
  assert.ok(!labels().includes("Park sandbox"));
  await press("Cancel");
  await press("Parking status");
  await press("Park sandbox");
  const first = changes[1].operationId;
  assert.ok(first && first !== changes[0].operationId);
  assert.deepEqual(changes[1], { workspaceId, operationId: first, expectedRevision: revision });
  await tab("Pods");
  await tab("Workspaces");
  assert.ok(!labels().some(l => ["Stop sandbox", "Forward ports", "Park sandbox"].includes(l)));
  await press("Check operation");
  assert.deepEqual(reads.at(-1), { workspaceId, operationId: first });
  assert.ok(!labels().includes("Requeue sandbox"));
  await press("Parking status");
  assert.deepEqual(reads.at(-1), { workspaceId });
  assert.ok(!labels().includes("Stop sandbox"));
  await press("Requeue sandbox");
  const second = changes[2].operationId;
  assert.ok(second && second !== first);
  assert.deepEqual(changes[2], { workspaceId, operationId: second, expectedRevision: next });
  await press("Check operation");
  assert.deepEqual(reads.at(-1), { workspaceId, operationId: second });
  assert.equal(changes.length, 3);
  assert.equal(stops, 0);
});

import assert from "node:assert/strict";
import { test } from "node:test";
import { createElement, type ElementType } from "react";
import { act, create, type ReactTestRenderer } from "react-test-renderer";
import { parkingLookup, parkSandbox, requeueSandbox, type ParkingQuery } from "../shared/parking.js";

test("Workspaces changes only on explicit action and reconciles a lost reply by original ID", async (t) => {
  Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true });
  t.mock.module("react-native", { namedExports: { Text: "text", View: "view", Pressable: "button" } });
  t.mock.module("@getpaseo/plugin/client/ui", { namedExports: { Icon: "icon", TextInput: "input" } });
  const workspaceId = "target";
  const revision = "a".repeat(64), next = "b".repeat(64);
  const changes: ParkingQuery[] = [];
  const reads: ParkingQuery[] = [];
  t.mock.module("@getpaseo/plugin/client", { namedExports: {
    useRpc: (rpc: unknown) => async (input: ParkingQuery) => {
      if (rpc === parkingLookup) {
        reads.push(input);
        if (!changes.length) return { workspaceId, state: "running", canPark: true, canRequeue: false, revision };
        return { workspaceId, state: changes.length === 1 ? "parked" : "running", canPark: false,
          canRequeue: !input.operationId, operationId: changes.at(-1)?.operationId, revision: next };
      }
      changes.push(input);
      if (rpc === parkSandbox) throw new Error("Lost response");
      assert.equal(rpc, requeueSandbox);
      return { workspaceId, state: "restoring", operationId: input.operationId, canPark: false, canRequeue: false, revision };
    },
  } });
  const { ParkingControls } = await import("../client/parking.js");
  const { Button } = await import("../client/components.js");
  const errors: unknown[] = [];
  let view!: ReactTestRenderer;
  await act(async () => {
    view = create(createElement(ParkingControls as ElementType, {
      theme: { colors: {} }, disabled: false, workspaceId,
      run: (task: () => Promise<void>) => task().catch(error => { errors.push(error); }),
    }));
  });
  t.after(async () => { await act(async () => view.unmount()); });
  const buttons = () => view.root.findAllByType(Button).map(b => b.props.label);
  async function press(label: string) {
    await act(async () => view.root.findByProps({ label }).props.onPress());
  }
  assert.deepEqual(buttons(), ["Parking status"]);
  assert.equal(reads.length, 0);
  await press("Parking status");
  assert.equal(changes.length, 0);
  await press("Park sandbox");
  assert.equal(errors.length, 1);
  const first = changes[0].operationId;
  assert.ok(first);
  assert.deepEqual(changes[0], { workspaceId, operationId: first, expectedRevision: revision });
  assert.deepEqual(buttons(), ["Check operation"]);
  await press("Check operation");
  assert.deepEqual(reads.at(-1), { workspaceId, operationId: first });
  assert.deepEqual(buttons(), ["Parking status"]);
  await press("Parking status");
  assert.deepEqual(reads.at(-1), { workspaceId });
  await press("Requeue sandbox");
  assert.deepEqual(buttons(), ["Check operation"]);
  const second = changes[1].operationId;
  assert.ok(second && second !== first);
  assert.deepEqual(changes[1], { workspaceId, operationId: second, expectedRevision: next });
  await press("Check operation");
  assert.deepEqual(reads.at(-1), { workspaceId, operationId: second });
  assert.equal(changes.length, 2);
  assert.equal(errors.length, 1);
});

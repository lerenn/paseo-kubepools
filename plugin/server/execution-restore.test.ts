import assert from "node:assert/strict";
import { test } from "node:test";
import { createElement } from "react";
import { act, create, type ReactTestRenderer } from "react-test-renderer";
import { useSelectedExecution } from "../client/use-selected-execution.js";
import { executionPools } from "../shared/execution.js";

test("mount restores the normalized label from pool discovery without changing the saved route", async () => {
  Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true });
  const saved = { connectionId: "gateway", pool: "docker", privileged: true };
  const pools = executionPools([
    { id: "standard", label: "K8s", privileged: false },
    { id: "docker", label: "K8s + Docker (privileged)", privileged: true },
  ]);
  let finish!: (options: { connectionId: string; pools: typeof pools; localAllowed: boolean }) => void;
  const pending = new Promise<Parameters<typeof finish>[0]>((resolve) => { finish = resolve; });
  const load = () => pending;
  function Picker({ host, discover = load, selection = saved }: {
    host: string; discover?: typeof load; selection?: typeof saved;
  }) {
    const { value } = useSelectedExecution(host, selection, discover);
    return createElement("output", null, value?.label);
  }

  let view!: ReactTestRenderer;
  await act(async () => { view = create(createElement(Picker, { host: "demo" })); });
  assert.equal(view.root.findByType("output").children[0], "Pod (+ Docker)");
  await act(async () => { finish({ connectionId: "gateway", pools, localAllowed: true }); });
  assert.equal(view.root.findByType("output").children[0], "K8s + Docker");

  await act(async () => {
    view.update(createElement(Picker, { host: "demo", selection: { ...saved, pool: "standard", privileged: false } }));
  });
  assert.equal(view.root.findByType("output").children[0], "K8s");

  const otherConnection = async () => ({ connectionId: "other", pools, localAllowed: true });
  await act(async () => { view.update(createElement(Picker, { host: "other", discover: otherConnection })); });
  assert.equal(view.root.findByType("output").children[0], "Pod (+ Docker)");
  assert.deepEqual(saved, { connectionId: "gateway", pool: "docker", privileged: true });
  await act(async () => { view.unmount(); });
});

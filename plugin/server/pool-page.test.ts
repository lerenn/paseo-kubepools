import assert from "node:assert/strict";
import { test } from "node:test";
import { createElement, type ElementType } from "react";
import { act, create, type ReactTestRenderer } from "react-test-renderer";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { readWarmPool } from "../shared/contracts.js";

test("one pool at a time: selector, default, overview, resources and its mounts", async (t) => {
  Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true });
  t.mock.module("react-native", { namedExports: { Text: "text", View: "view", Pressable: "button", StyleSheet: { create: (styles: unknown) => styles } } });
  t.mock.module("@getpaseo/plugin/client/ui", { namedExports: { Icon: "icon", TextInput: "input", ScrollView: "scroll", Select: "select", SettingsSelect: "settings-select" } });
  const reads: unknown[] = [];
  t.mock.module("@getpaseo/plugin/client", { namedExports: {
    useRpc: (contract: unknown) => async (request: { pool: string }) => {
      reads.push(request);
      if (contract === readWarmPool) return request.pool === "standard"
        ? { mode: "auto", min: 1, max: 6, ready: 2, target: 3, preparing: 1, demandPerMinute: 0, p90LeadMs: 42_500 }
        : { mode: "fixed", target: 2 };
      return { required: [], optional: [], editable: false, warm: false };
    },
  } });
  const { PoolPage } = await import("../client/pool-details.js");
  const connection = { id: "demo", name: "Demo", controllerUrl: "https://g", tokenFile: "/t", gateway: true };
  const rows = [
    { connection, pool: { id: "standard", label: "Pod", privileged: false, warmPoolSizing: { min: 1, max: 6 }, description: "Default workspace",
      resources: [{ kind: "main" as const, name: "main", requests: { cpu: "250m" }, limits: { cpu: "2", memory: "2Gi" } }] } },
    { connection, pool: { id: "docker", label: "Pod (+ Docker) (privileged)", privileged: true, warmPoolCount: 2,
      resources: [{ kind: "main" as const, name: "main", requests: {}, limits: {} },
        { kind: "sidecar" as const, name: "docker", requests: { memory: "512Mi" }, limits: {} },
        { kind: "sidecar" as const, name: "mcp-relay", requests: {}, limits: {} }] } },
  ];
  let refreshes = 0;
  const config = (pool: string) => ({ connections: [connection], defaultExecution: { connectionId: "demo", pool, privileged: pool === "docker" } }) as never;
  const theme = { colors: new Proxy({}, { get: () => "#eeeeee" }) };
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, gcTime: Infinity } } });
  client.setQueryData(["paseo-kubepools.pool-warm-pool", "r", "demo", "docker"], { mode: "fixed", target: 2 });
  client.setQueryData(["paseo-kubepools.pool-warm-pool", "r", "demo", "standard"], {
    mode: "auto", min: 1, max: 6, ready: 2, target: 3, preparing: 1, demandPerMinute: 0, p90LeadMs: 42_500,
  });
  let view!: ReactTestRenderer;
  const render = (defaultPool: string, shown = rows, disabled = false) => createElement(QueryClientProvider, { client }, createElement(PoolPage as ElementType, {
    theme, rows: shown, config: config(defaultPool), revision: "r", disabled,
    defaultPicker: createElement("text", {}, "Default for new workspaces"), onRefresh: () => { refreshes++; },
  }));
  // Paths carry zero-width break opportunities after each "/".
  const display = () => JSON.stringify(view.toJSON()).replace(/\u200b/g, "");
  const press = async (label: string) => {
    const button = view.root.findAllByType("button" as ElementType).find((node) =>
      JSON.stringify(node.findAllByType("text" as ElementType).map(({ children }) => children)).includes(label));
    assert.ok(button, label);
    await act(async () => { button.props.onPress(); });
  };
  await act(async () => { view = create(render("docker")); });
  t.after(async () => { await act(async () => view.unmount()); client.clear(); });

  const dropdown = () => view.root.findAllByType("select" as ElementType);
  const [select] = dropdown();
  assert.ok(select);
  assert.equal(select.props.title, "Pool");
  assert.equal(select.props.disabled, false);
  assert.deepEqual(select.props.options, [
    { label: "Pod", value: '["demo","standard"]' },
    { label: "Pod (+ Docker)", value: '["demo","docker"]' },
  ]);
  assert.equal(select.props.value, '["demo","docker"]');
  assert.equal(select.parent?.props.style.flexShrink, 1);
  const title = view.root.findAllByProps({ role: "heading" }).find(({ children }) => children[0] === "Pools");
  assert.ok(title);
  const header = title.parent!.parent!.parent!;
  assert.equal(header.props.style.flexWrap, "wrap");
  const [headingGroup, actions] = header.children;
  assert.ok(headingGroup && typeof headingGroup !== "string");
  assert.ok(actions && typeof actions !== "string");
  assert.equal(actions.props.style.marginLeft, "auto");
  assert.equal(headingGroup.props.style.flexWrap, "wrap");
  assert.equal(select.parent?.parent, headingGroup);
  const [toolbar] = actions.children;
  assert.ok(toolbar && typeof toolbar !== "string");
  assert.equal(toolbar.props.style.flexWrap, "wrap");
  assert.deepEqual(toolbar.findAllByType("text" as ElementType).map(({ children }) => children.join("")),
    ["Default for new workspaces", "Refresh"]);
  assert.deepEqual(view.root.findAll((node) => node === header || node === select), [header, select]);
  const selectedHeading = view.root.findAllByProps({ role: "heading" }).find(({ children }) => children[0] === "Pod (+ Docker)");
  assert.ok(selectedHeading);
  assert.equal(selectedHeading.props.numberOfLines, undefined);
  assert.equal(view.root.findAllByProps({ accessibilityRole: "radiogroup" }).length, 0);

  assert.match(display(), /"Pod \(\+ Docker\)"/);
  assert.doesNotMatch(display(), /\(privileged\)/);
  assert.match(display(), /privileged Docker daemon/);
  assert.doesNotMatch(display(), /"Docker sidecar"|Pool mounts/);
  await press("Mounts");
  assert.match(display(), /Pool mounts/);
  await press("Resources");
  assert.match(display(), /"Docker sidecar".*"512Mi \/ —"/);
  assert.match(display(), /"MCP relay"/);
  assert.doesNotMatch(display(), /Unset/);
  assert.match(display(), /Target: 2 · Ready unavailable/);
  assert.match(display(), /Preparing unavailable/);
  assert.doesNotMatch(display(), /Warm-up p90/);
  // Switching shows only that pool, and is remembered.
  await act(async () => select.props.onValueChange({ value: '["demo","standard"]' }));
  assert.equal(dropdown()[0]?.props.value, '["demo","standard"]');
  assert.match(display(), /"Pod".*"standard".*"Default workspace"/);
  assert.match(display(), /"Main".*"250m \/ 2"/);
  assert.doesNotMatch(display(), /Docker sidecar/);
  assert.match(display(), /2\/3 Ready/);
  assert.match(display(), /1 preparing/);
  assert.match(display(), /Min 1 · Max 6/);
  assert.doesNotMatch(display(), /Warm-up p90/);
  await press("Metrics");
  assert.match(display(), /Demand: 0\.0 eligible workspaces\/min/);
  assert.match(display(), /Warm-up p90: 42\.5 s/);
  await act(async () => { view.update(createElement("view")); });
  await act(async () => { view.update(render("docker")); });
  assert.equal(dropdown()[0]?.props.value, '["demo","standard"]');
  await act(async () => { view.update(render("docker", rows, true)); });
  assert.equal(dropdown()[0]?.props.disabled, true);
  // A single pool needs no selector. Refresh still reloads its mounts.
  await act(async () => { view.update(render("standard", [rows[0]!])); });
  assert.equal(dropdown().length, 0);
  assert.match(display(), /Default for new workspaces/);
  const before = reads.length;
  await press("Refresh");
  assert.equal(refreshes, 1);
  for (let i = 0; i < 10 && reads.length === before; i++) await act(async () => { await new Promise((r) => setTimeout(r, 5)); });
  assert.ok(reads.length > before, "mounts refetched");
  assert.equal(view.root.findAllByProps({ accessibilityLabel: "Refresh mounts" }).length, 0);
});

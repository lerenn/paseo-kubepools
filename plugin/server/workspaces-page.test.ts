import assert from "node:assert/strict";
import { test } from "node:test";
import { createElement, type ElementType } from "react";
import { act, create, type ReactTestRenderer } from "react-test-renderer";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { controllerCheck, podsList, portForwards, workspacesList, type workspaceRow } from "../shared/contracts.js";
import { settingsSchema } from "../shared/settings.js";

test("Workspaces shows workspace assignments regardless of pod state", async (t) => {
  Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true });
  t.mock.module("react-native", { namedExports: {
    Text: "text", View: "view", Pressable: "button", StyleSheet: { create: (styles: unknown) => styles },
  } });
  t.mock.module("@getpaseo/plugin/client/ui", { namedExports: {
    ExternalLink: "link", Icon: "icon", Loading: "loading", ScrollView: "scroll",
    Select: "select", SettingsSelect: "select", SettingsSwitch: "switch", TextInput: "input",
  } });
  const daemon = { id: "ppm", name: "PPM daemon", directory: "/ppm", sandbox: "absent" as const, createdWithPool: false };
  const assigned = { assignedConnection: "demo", assignedPool: "standard", createdWithPool: true };
  const startedAt = "2026-12-07T10:00:00Z";
  const setup = { state: "pending" as const, startedAt };
  let workspaces: Array<typeof workspaceRow._output> = [
    daemon,
    { ...assigned, id: "pending", name: "Pending workspace", directory: "/pending/" + "long-directory-".repeat(12), sandbox: "starting" },
    { ...assigned, id: "stopped", name: "Stopped workspace", directory: "/stopped", sandbox: "absent" },
    { ...assigned, id: "ordinary", name: "Ordinary", directory: "/ordinary", sandbox: "unknown",
      availability: "not_enrolled", inventoryClear: true, noVisiblePods: true },
    { ...assigned, id: "held", name: "Held", directory: "/held", sandbox: "unknown", availability: "not_enrolled" },
    { ...assigned, id: "fresh", name: "Fresh", directory: "/fresh", sandbox: "unknown",
      availability: "no_route", inventoryClear: true, noVisiblePods: true },
    { ...assigned, id: "retained", name: "Retained", directory: "/retained", sandbox: "absent",
      availability: "no_active_instance", inventoryClear: true, noVisiblePods: true },
    { ...assigned, id: "checkout", name: "Checkout workspace", directory: "/checkout", sandbox: "running", checkout: "moving" },
    { ...assigned, id: "setup", name: "Setup workspace", directory: "/setup", sandbox: "running", setup },
    { ...assigned, id: "provisioning", name: "Provisioning workspace", directory: "/provisioning", sandbox: "absent", setup: { ...setup, provisioning: true } },
    { ...assigned, id: "failed", name: "Failed workspace", directory: "/failed", sandbox: "failed", setup: { startedAt, state: "failed", provisioning: true } },
    { ...assigned, id: "ready", name: "Ready workspace", directory: "/ready", sandbox: "running" },
    { ...assigned, id: "markdown", name: "Generated title", title: "In PR [Paseo Playbooks PR #432](https://github.com/lerenn/pa", directory: "/markdown", sandbox: "running" },
    { ...assigned, id: "stuck", name: "Stuck workspace", directory: "/stuck", sandbox: "stuck" },
  ];
  const values = settingsSchema.parse({
    worktreeSetup: [{ repository: "/home/org/repo", command: ["bash", "/home/org/repo/setup-script"] }],
    connections: [{ id: "demo", name: "Demo", gateway: true, controllerUrl: "https://gateway", tokenFile: "/token" }],
  });
  const pod = { name: "workspace-" + "a".repeat(32), namespace: "pool-namespace", pool: "standard",
    controller: "backend", connectionId: "demo", connectionName: "Demo", warmPool: false, state: "ready", phase: "Running" };
  const inventory = { pods: [pod], waiting: [], unavailable: [] };
  const forwardRequests: unknown[] = [];
  t.mock.module("@getpaseo/plugin/client", { namedExports: {
    useSettings: () => ({ status: "ready", revision: "r", values }),
    useRpc: (rpc: unknown) => async (input: unknown) => {
      if (rpc === portForwards) {
        forwardRequests.push(input);
        return { forwards: forwardRequests.length === 1 ? [] : [
          { host: "127.0.0.1", podPort: 3000, hostPort: 45321 },
          { host: "127.0.0.1", podPort: 8080, hostPort: 18080 },
        ] };
      }
      if (rpc === workspacesList) return { workspaces };
      if (rpc === podsList) return inventory;
      assert.equal(rpc, controllerCheck);
      return { checks: [{ id: "auth", status: "ok" }], pools: [{ id: "standard", label: "Standard", privileged: false }] };
    },
  } });
  const { KubePoolsScreen } = await import("../client/screen.js");
  const theme = { colors: new Proxy({}, { get: () => "#eeeeee" }) };
  const client = new QueryClient();
  const podsKey = ["paseo-kubepools.pods", "demo", "r"];
  client.setQueryData(podsKey, inventory);
  const screen = (compact: boolean) => createElement(QueryClientProvider, { client },
    createElement(KubePoolsScreen as ElementType, { theme, host: { id: "demo" }, layout: { compact } }));
  let view!: ReactTestRenderer;
  await act(async () => {
    view = create(screen(true));
  });
  t.after(async () => { await act(async () => view.unmount()); client.clear(); });

  function assertLayout(compact: boolean) {
    const frame = view.root.findAllByType("view" as ElementType).find(({ props }) =>
      Array.isArray(props.style) && props.style.some((style: { maxWidth?: number } | false) => style && style.maxWidth === 1180));
    assert.ok(frame);
    assert.deepEqual(frame.props.style[0], { width: "100%", maxWidth: 1180, minWidth: 0, alignSelf: "center", gap: 20 });
    assert.equal(frame.parent?.props.contentContainerStyle.padding, compact ? 16 : 28);
  }
  async function checkWidths(check: () => void) {
    for (const compact of [false, true]) {
      await act(async () => view.update(screen(compact)));
      assertLayout(compact);
      check();
    }
  }

  const display = () => JSON.stringify(view.toJSON());
  assert.match(display(), /Pending workspace.*?Provisioning workspace/);
  assert.match(display(), /Checkout workspace.*?Updating checkout/);
  assert.match(display(), /Setup workspace.*?Setting up/);
  assert.match(display(), /Provisioning workspace.*?Provisioning workspace/);
  assert.match(display(), /Failed workspace.*?Workspace provisioning failed.*?Retry provisioning/);
  assert.match(display(), /Ready workspace.*?Workspace ready/);
  assert.match(display(), /In PR Paseo Playbooks PR #432/);
  assert.doesNotMatch(display(), /github\.com\/lerenn\/pa/);
  assert.doesNotMatch(display(), /Forward ports for Ready workspace|Stop workspace for Pending workspace/);
  for (const row of workspaces.slice(1)) {
    if (row.title) continue;
    const toggle = view.root.findAllByProps({ accessibilityLabel: `Details for ${row.name}` })[0]!;
    await act(async () => toggle.props.onPress());
  }
  assert.match(display(), /Stopped workspace.*No running workspace.*Change pool for Stopped workspace/);
  assert.match(display(), /Ordinary.*No visible Pods.*older parking policy.*finish the upgrade/);
  assert.match(display(), /Fresh.*No active route.*Parking is unavailable until you launch/);
  assert.match(display(), /Retained.*No active Pod.*retained session/);
  assert.doesNotMatch(display(), /(?:Change pool|Use local execution|Forward ports|Stop workspace) for (?:Ordinary|Held|Retained|Fresh)/);
  assert.match(display(), /Stop workspace for Pending workspace/);
  assert.match(display(), /Stuck stopping, ask an administrator/);
  assert.doesNotMatch(display(), /PPM daemon|Enable workspace|Stop workspace for Stuck workspace/);

  await checkWidths(() => {
    const list = view.root.findByProps({ accessibilityLabel: "Workspaces in pools" });
    assert.equal(list.parent?.props.horizontal, undefined);
    const path = list.findAllByProps({ selectable: true }).find((cell) =>
      cell.children.includes(workspaces[1]!.directory));
    assert.ok(path);
    assert.equal(path.props.ellipsizeMode, "middle");
    assert.equal(path.props.numberOfLines, 1);
    assert.equal(path.parent?.props.style.minWidth, 0);
    assert.equal(path.parent?.parent?.props.style[0].flexWrap, "wrap");
    assert.doesNotMatch(display(), /Workspace chat/);
  });

  const forwardButton = view.root.findAllByType("button" as ElementType)
    .find(({ props }) => props.accessibilityLabel === "Forward ports for Ready workspace")!;
  await act(async () => forwardButton.props.onPress());
  const portsInput = view.root.findAllByType("input" as ElementType).find(({ props }) => props.placeholder === "3000, 8080:18080")!;
  await act(async () => portsInput.props.onChangeText("3000, 8080:18080"));
  const applyForwards = view.root.findAllByType("button" as ElementType).find((button) =>
    button.findAllByType("text" as ElementType).some((label) => label.children.includes("Apply forwards")))!;
  await act(async () => applyForwards.props.onPress());
  assert.deepEqual(forwardRequests, [
    { workspaceId: "ready" },
    { workspaceId: "ready", ports: [{ podPort: 3000 }, { podPort: 8080, hostPort: 18080 }] },
  ]);
  assert.match(display(), /127\.0\.0\.1:45321 on the daemon → pod port 3000/);

  workspaces = [daemon];
  const refresh = view.root.findAllByType("button" as ElementType).find((button) =>
    button.findAllByType("text" as ElementType).some((label) => label.children.includes("Refresh status")));
  assert.ok(refresh);
  await act(async () => refresh.props.onPress());
  assert.match(display(), /No pool workspaces on this host/);
  assert.doesNotMatch(display(), /PPM daemon|role":"table"/);
  await checkWidths(() => assert.match(display(), /No pool workspaces on this host/));

  const press = async (accessibilityLabel: string) => {
    await act(async () => view.root.findAllByProps({ accessibilityLabel })[0]!.props.onPress());
  };
  await press("Gateway");
  await checkWidths(() => {
    assert.match(display(), /org\/repo/);
    assert.doesNotMatch(display(), /setup-script|Git credentials/);
  });
  await press("About worktree setup");
  assert.match(display(), /Git credentials/);
  await press("Setup for /home/org/repo");
  assert.match(display(), /bash …\/setup-script/);
  await press("Full setup details");
  assert.match(display(), /\/home\/org\/repo\/setup-script/);
  await press("Full setup details");
  assert.doesNotMatch(display(), /\/home\/org\/repo\/setup-script/);
  await press("Setup for /home/org/repo");
  assert.doesNotMatch(display(), /setup-script/);

  const podsTab = view.root.findAllByProps({ accessibilityRole: "tab", accessibilityLabel: "Pods" })[0]!;
  await act(async () => podsTab.props.onPress());
  await checkWidths(() => {
    const table = view.root.findAllByProps({ role: "table" })[0];
    assert.equal(table.parent?.props.horizontal, true);
    assert.equal(table.props.style.minWidth, 1102);
    assert.ok(table.findAllByProps({ selectable: true }).some((cell) => cell.children.includes(pod.name)));
  });

  await act(async () => { client.setQueryData(podsKey, { ...inventory, pods: [] }); });
  await checkWidths(() => {
    assert.match(display(), /No workspace pods/);
    assert.equal(view.root.findAllByProps({ role: "table" }).length, 0);
  });
  const poolsTab = view.root.findAllByProps({ accessibilityRole: "tab", accessibilityLabel: "Pools" })[0]!;
  await act(async () => poolsTab.props.onPress());
  await checkWidths(() => {
    const defaultButton = view.root.findAllByType("button" as ElementType).find(({ props }) =>
      props.accessibilityLabel?.startsWith("Default for new workspaces,"));
    assert.ok(defaultButton);
    assert.equal(defaultButton.parent?.props.style.flexDirection, "row");
    assert.equal(defaultButton.parent?.props.style.flexWrap, "wrap");
    assert.equal(defaultButton.parent?.children[0] && typeof defaultButton.parent.children[0] !== "string"
      ? defaultButton.parent.children[0].children[0] : undefined, "Default for new workspaces");
  });
});

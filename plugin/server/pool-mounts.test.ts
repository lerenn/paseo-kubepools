import assert from "node:assert/strict";
import { test } from "node:test";
import { createElement, type ElementType } from "react";
import { act, create, type ReactTestRenderer } from "react-test-renderer";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { readPoolMounts, setPoolMount } from "../shared/contracts.js";
import { withDaemonPaths } from "./mount-view.js";

test("mounts show required paths and approved add and remove controls with recreation timing", async (t) => {
  Object.assign(globalThis, { IS_REACT_ACT_ENVIRONMENT: true });
  // As sent by the controller, with daemon paths added by the plugin server (withDaemonPaths).
  const required = withDaemonPaths({ editable: true, warm: true, optional: [], required: [
    { label: "Worktree", source: "PVC home:/.paseo/worktrees", destination: "/home/paseo/.paseo/worktrees", container: "main",
      access: "rw", mapping: true, kind: "worktree", group: "Workspace", sandbox: "/home/paseo/.paseo/worktrees/<workspace>" },
    { label: "Linked Git metadata", source: "PVC home:/src", destination: "/home/paseo/src", container: "main",
      access: "rw", mapping: true, kind: "repository", group: "Workspace", sandbox: "/home/paseo/src/<repository>/.git" },
    { label: "Source checkout", source: "PVC home:/src/…", destination: "/home/paseo/src/…", container: "main",
      access: "ro", mapping: true, kind: "source", group: "Workspace", sandbox: "/home/paseo/src/<repository>" },
    { label: "shared-home", source: "PVC home:/.paseo-sandbox/credentials/.claude/.credentials.json",
      destination: "/home/paseo/.claude/.credentials.json", container: "main", access: "ro", kind: "home", group: "Claude",
      sandbox: "/home/paseo/.claude/.credentials.json", homePath: ".paseo-sandbox/credentials/.claude/.credentials.json" },
    { label: "Claude projects", source: "Session storage:/<workspace>/claude/projects", destination: "/home/paseo/.claude/projects",
      container: "main", access: "rw", link: true, kind: "session", group: "Claude", sandbox: "/home/paseo/.claude/projects" },
    { label: "mcp-relay", source: "secret paseo-mcp-ca", destination: "/mcp-trust", container: "mcp-relay",
      access: "ro", kind: "internal", group: "Internal", sandbox: "/mcp-trust" },
    { label: "Local cache", source: "emptyDir cache", destination: "/cache", container: "main",
      access: "rw", kind: "internal", group: "Internal", sandbox: "/cache" },
    { label: "NFS storage", source: "nfs test:/export", destination: "/nfs", container: "main",
      access: "ro", kind: "internal", group: "Internal", sandbox: "/nfs" },
    { label: "Configuration", source: "configMap definition", destination: "/definitions", container: "main",
      access: "ro", kind: "internal", group: "Internal", sandbox: "/definitions" },
    { label: "Unknown source", source: "other", destination: "/other", container: "main",
      access: "ro", kind: "internal", group: "Internal", sandbox: "/other" },
  ] }, "/home/paseo").required;
  const optional = { id: "samples", claimName: "data", subPath: "fixtures", mountPath: "/home/paseo/mounts/fixtures",
    access: "ro", revision: "a".repeat(64) };
  const target = { connectionId: "demo", pool: "standard" };
  const secondary = { connectionId: "other", pool: "standard" };
  const third = { connectionId: "demo", pool: "large" };
  const rows = [target, secondary, third].map(({ connectionId, pool }) => ({
    connection: { id: connectionId, name: connectionId },
    pool: { id: pool, label: pool },
  }));
  let enabled = false;
  let editable = true;
  let attempted = 0;
  let fail = false;
  const snapshot = () => ({ required, optional: [{ ...optional, enabled }], editable, warm: true });
  const reads: unknown[] = [];
  let releaseSecondary!: (value: ReturnType<typeof snapshot>) => void;
  const delayedSecondary = new Promise<ReturnType<typeof snapshot>>((resolve) => { releaseSecondary = resolve; });
  t.mock.module("react-native", { namedExports: { Text: "text", View: "view", Pressable: "button", StyleSheet: { create: (styles: unknown) => styles } } });
  t.mock.module("@getpaseo/plugin/client/ui", { namedExports: { Icon: "icon", TextInput: "input", ScrollView: "scroll", SettingsSelect: "select" } });
  t.mock.module("@getpaseo/plugin/client", { namedExports: {
    useRpc: (contract: unknown) => async (request: unknown) => {
      if (contract === readPoolMounts) {
        reads.push(request);
        if ((request as typeof target).connectionId === secondary.connectionId) return delayedSecondary;
        if ((request as typeof target).pool === third.pool) {
          return { ...snapshot(), required: [{ ...required[0]!, sandbox: "/large/<workspace>" }], optional: [], editable: false };
        }
        assert.deepEqual(request, target);
      }
      if (contract === setPoolMount) {
        attempted++;
        assert.deepEqual(request, { ...target, id: optional.id, enabled: !enabled, revision: optional.revision });
        if (fail) throw new Error("Mount changed. Refresh.");
        enabled = !enabled;
      }
      return snapshot();
    },
  } });
  const { PoolMounts } = await import("../client/pool-mounts.js");
  const client = new QueryClient({ defaultOptions: { queries: { gcTime: 0 } } });
  const themeOf = (surface: string) => ({ colors: new Proxy({}, { get: () => surface }) });
  let view!: ReactTestRenderer;
  const render = (revision: string, surface = "#eeeeee") => createElement(QueryClientProvider, { client },
    createElement(PoolMounts as ElementType, { key: revision, rows, theme: themeOf(surface), revision }));
  const press = async (label: string) => {
    const buttons = view.root.findAllByType("button" as ElementType);
    const textOf = (node: { children: unknown[] }) => { try { return JSON.stringify(node.children.map((child) =>
      typeof child === "string" ? child : (child as { props: { children: unknown } }).props.children)); } catch { return ""; } };
    const button = buttons.find(({ props }) => props.accessibilityLabel === label) ??
      buttons.find((node) => textOf(node).includes(label));
    assert.ok(button, label);
    await act(async () => { button.props.onPress(); });
  };
  // Paths carry zero-width break opportunities after each "/".
  const display = () => JSON.stringify(view.toJSON()).replace(/\u200b/g, "");
  const settled = async (pattern: RegExp) => {
    for (let attempt = 0; attempt < 30 && !pattern.test(display()); attempt++) {
      await act(async () => { await new Promise((resolve) => setTimeout(resolve, 5)); });
    }
    assert.match(display(), pattern);
  };
  await act(async () => { view = create(render("initial")); });
  t.after(async () => { await act(async () => view.unmount()); client.clear(); });
  // Groups with several mounts start collapsed; internals are hidden; paths only, no claims.
  await settled(/Workspace.*3 mounts · 1 read-only.*Required/);
  // One lock indicator on the group row, no Locked button or repeated "Required" on its members.
  assert.ok(view.root.findByProps({ accessibilityLabel: "Workspace mounts are required and locked" }));
  assert.deepEqual(reads, [target]);
  const table = view.root.findByProps({ role: "table" });
  const headers = table.findAllByProps({ role: "columnheader" }).map(({ children }) => children[0]);
  assert.deepEqual(headers, ["Group", "Mount", "Daemon", "Workspace", "Storage", "Requirement", "Actions"]);
  assert.match(display(), /▸ Claude.*2 mounts · 1 read-only/);
  const claude = view.root.findAllByProps({ accessibilityLabel: "Expand Claude mounts" })[0]!;
  const backingColors = {
    "Shared PVC": ["#1e3a8a", "#bfdbfe"],
    "Session PVC": ["#581c87", "#e9d5ff"],
    "NFS": ["#134e4a", "#99f6e4"],
    "Pod-local": ["#14532d", "#bbf7d0"],
    "Secret": ["#78350f", "#fde68a"],
    "ConfigMap": ["#831843", "#fbcfe8"],
    "Unknown": ["#334155", "#e2e8f0"],
  } as const;
  const renderedColors = (label: keyof typeof backingColors, scope = view.root) => {
    const matches = scope.findAllByType("text" as ElementType).filter(({ children }) => children.join("") === label);
    assert.ok(matches.length, label);
    for (const badge of matches) {
      assert.deepEqual([badge.props.style.color, badge.parent?.props.style.backgroundColor], [...backingColors[label]]);
    }
  };
  renderedColors("Shared PVC", claude);
  renderedColors("Session PVC", claude);
  assert.doesNotMatch(display(), /"NFS"|"Pod-local"|"Secret"/);
  assert.doesNotMatch(display(), /PVC home|secret paseo|Base:|mcp-trust|\/home\/paseo\/\.claude\/projects/);
  const scroll = view.root.findByType("scroll" as ElementType);
  assert.equal(scroll.props.horizontal, true);
  assert.equal(scroll.findByProps({ role: "table" }), table);
  // Expanding a group shows daemon → workspace paths and the read-only tag.
  await press("Expand Workspace mounts");
  await settled(/▾ Workspace/);
  assert.match(display(), /\/home\/paseo\/src\/<repository>".*"read-only"/);
  assert.match(display(), /\/home\/paseo\/\.paseo\/worktrees\/<workspace>/);
  // Workspace mixes read-only and writable mounts, so Git metadata is tagged writable.
  assert.match(display(), /\/home\/paseo\/src\/<repository>\/\.git".*"writable"/);
  await press("Expand Claude mounts");
  await settled(/\(kept per workspace\).*\/home\/paseo\/\.claude\/projects/);
  assert.match(display(), /\/home\/paseo\/\.paseo-sandbox\/credentials\/\.claude\/\.credentials\.json.*\/home\/paseo\/\.claude\/\.credentials\.json/);
  assert.equal(view.root.findAllByType("button" as ElementType).filter(({ props }) =>
    /is required and locked/.test(props.accessibilityLabel ?? "")).length, 0);
  assert.match(display(), /\/home\/paseo\/\.claude\/projects".*"Linked"/);
  await press("Collapse Workspace mounts");
  await settled(/▸ Workspace/);
  // Internals only behind the toggle, with the Container column then shown.
  await press("Show internal mounts");
  await settled(/Internal/);
  assert.match(display(), /"Secret".*"Pod-local"/);
  const allBacking = Object.keys(backingColors) as (keyof typeof backingColors)[];
  const luminance = (hex: string) => {
    const values = [1, 3, 5].map((offset) => {
      const component = parseInt(hex.slice(offset, offset + 2), 16) / 255;
      return component <= 0.04045 ? component / 12.92 : ((component + 0.055) / 1.055) ** 2.4;
    });
    return 0.2126 * values[0]! + 0.7152 * values[1]! + 0.0722 * values[2]!;
  };
  for (const label of allBacking) {
    renderedColors(label);
    const [foreground, background] = backingColors[label];
    assert.ok((luminance(background) + 0.05) / (luminance(foreground) + 0.05) >= 4.5, label);
  }
  await act(async () => view.update(render("initial", "#141414")));
  for (const label of allBacking) renderedColors(label);
  await act(async () => view.update(render("initial")));
  await press("Expand Internal mounts");
  await settled(/\/mcp-trust/);
  assert.match(display(), /\/cache/);
  assert.match(display(), /"Container"/);
  await press("Hide internal mounts");
  assert.match(display(), /Optional · Available/);
  const select = async (index: number) => {
    const picker = view.root.findByType("select" as ElementType);
    await act(async () => picker.props.onValueChange(picker.props.options[index].value));
  };
  await select(1);
  await settled(/Loading mounts/);
  assert.doesNotMatch(display(), /Workspace|Add mount samples/);
  await select(2);
  await settled(/\/large\/<workspace>/);
  assert.deepEqual(reads, [target, secondary, third]);
  await act(async () => releaseSecondary({
    ...snapshot(), required: [{ ...required[0]!, sandbox: "/late/<workspace>" }],
  }));
  assert.match(display(), /\/large\/<workspace>/);
  assert.doesNotMatch(display(), /\/late\/|Add mount samples/);
  await select(0);
  await settled(/Workspace/);
  assert.match(display(), /Assigned pods use their current mounts until recreation/);
  assert.match(display(), /replaces unclaimed warm pods/);

  await press("Add mount samples");
  await settled(/Remove mount samples/);
  assert.equal(attempted, 1);
  fail = true;
  await press("Remove mount samples");
  await settled(/Mount changed\. Refresh/);
  assert.match(display(), /Remove mount samples/);
  fail = false;
  await press("Remove mount samples");
  await settled(/Add mount samples/);

  const previousReads = reads.length;
  await press("Refresh mounts");
  await settled(/Workspace/);
  assert.deepEqual(reads.slice(previousReads), [target]);

  editable = false;
  await act(async () => view.update(render("new")));
  await settled(/Workspace/);
  assert.doesNotMatch(display(), /Add mount samples|Remove mount samples/);
});

test("daemon paths come from the daemon's home; optional mounts group by harness directory", () => {
  const view = withDaemonPaths({ editable: false, warm: false, required: [
    { label: "shared-home", source: "x", destination: "/home/paseo/.codex/auth.json", container: "main", access: "ro",
      kind: "home", group: "Codex", sandbox: "/home/paseo/.codex/auth.json", homePath: ".paseo-sandbox/credentials/.codex/auth.json" },
    { label: "Codex sessions", source: "x", destination: "/home/paseo/.codex/sessions", container: "main", access: "rw",
      kind: "session", group: "Codex", sandbox: "/home/paseo/.codex/sessions" },
    { label: "data", source: "PVC data:/x", destination: "/data", container: "main", access: "rw", kind: "volume", group: "Other", sandbox: "/data" },
    { label: "legacy", source: "PVC old:/x", destination: "/old", container: "main", access: "rw" },
  ], optional: [
    { id: "codex-cache", claimName: "c", subPath: "s", mountPath: "/home/paseo/.codex/cache", access: "ro", enabled: false, revision: "a".repeat(64) },
    { id: "data", claimName: "c", subPath: "s", mountPath: "/home/paseo/mounts/data", access: "ro", enabled: false, revision: "a".repeat(64) },
  ] }, "/var/home/paseo");
  assert.deepEqual(view.required.map(({ daemon }) => daemon),
    ["/var/home/paseo/.paseo-sandbox/credentials/.codex/auth.json", "(kept per workspace)", "(cluster storage)", undefined]);
  assert.deepEqual(view.optional.map(({ group }) => group), ["Codex", "Other"]);
});


import { useQueryClient } from "@tanstack/react-query";
import { badgeQueryKey, clearParkedBadge } from "./badge-queries.js";
import { agrees, ParkingControls, parkingLabel, type ParkingRow } from "./parking.js";
import { useEffect, useRef, useState } from "react";
import type { z } from "zod";
import { Pressable, StyleSheet, Text, View } from "react-native";
import { ExternalLink, Icon, Loading, ScrollView, SettingsSwitch } from "@getpaseo/plugin/client/ui";
import { useRpc, useSettings, type PluginScreenProps } from "@getpaseo/plugin/client";
import { controllerCheck, portForwards, prepareSettingsSave, instanceStop, workspaceSetupRetry, workspacesList, type ExecutionPool } from "../shared/contracts.js";
import { WorktreeSetupCard } from "./worktree-setup.js";
import { workspaceDisplay } from "./availability.js";
import {
  isConfigured, needsGatewayMigration, namedConnectionSchema, poolSettings, settingsSchema, standardConnectionId,
  type Configuration, type NamedConnection,
} from "../shared/settings.js";
import { executionPools } from "../shared/execution.js";
import { PoolPage } from "./pool-details.js";
import { PodsPage } from "./pods.js";
import { Badge, Button, Card, Choice, Field } from "./components.js";

const controllerIcon = "Server";

const TABS = [
  { id: "workspaces", label: "Workspaces", icon: "FolderGit2" },
  { id: "pods", label: "Pods", icon: "Box" },
  { id: "pools", label: "Pools", icon: "Layers" },
  { id: "connection", label: "Gateway", icon: controllerIcon },
] as const;

type TabId = (typeof TABS)[number]["id"];

const setupGuide = "https://kubepools.paseo.lerenn.dev/getting-started.html";

const connectionFields = [
  {
    key: "controllerUrl",
    label: "Gateway HTTPS URL",
    placeholder: "https://gateway.example.internal",
    help: "Ask your administrator for the private Gateway HTTPS endpoint. The Paseo daemon must be able to reach it over HTTP/2. After entering the URL and file paths, select Check connection, then Save Gateway.",
  },
  {
    key: "tokenFile",
    label: "Token file on the daemon",
    placeholder: "/path/to/gateway.token",
    help: "Ask your administrator to issue an Gateway token and provide the absolute path to its file on the Paseo daemon. If the daemon runs in a container, use the path inside that container. From the daemon environment, run test -r /path/to/gateway.token to check readability without printing the token.",
  },
  {
    key: "caFile",
    label: "CA file on the daemon (optional)",
    placeholder: "/path/to/gateway-ca.crt",
    help: "If the endpoint uses a private CA that the daemon does not already trust, ask your administrator for its PEM certificate and the absolute path to the mounted file inside the daemon environment. Run test -r /path/to/gateway-ca.crt there to check readability. Leave this field blank if the daemon already trusts the CA.",
  },
] as const;

const statusLabels = {
  running: "Running",
  starting: "Starting",
  stopping: "Stopping",
  // An administrator must confirm the old pod's writer is gone; see the stuck-Terminating runbook.
  stuck: "Stuck stopping, ask an administrator",
  failed: "Failed",
  absent: "No running workspace",
  unknown: "Unavailable",
} as const;

type ControllerCheck = z.infer<typeof controllerCheck.output>;

function poolAvailability(connection: NamedConnection, result: ControllerCheck | null | undefined) {
  if (!isConfigured(connection)) return "Set the HTTPS URL and token file in Gateway.";
  if (result === undefined) return "Checking for authorized pools…";
  if (result === null) return "Pool discovery failed.";
  const reach = result.checks.find(({ id }) => id === "reach");
  const auth = result.checks.find(({ id }) => id === "auth");
  if (reach?.status === "fail") return "Endpoint unreachable.";
  if (auth?.status === "fail") return auth.detail;
  if (auth?.status !== "ok") return "Check the endpoint and credential files in Gateway.";
  return result.pools.length === 0 ? "No pools authorized for this token." : null;
}

function DefaultExecutionPicker({ config, rows, theme, disabled, onChange }: {
  config: Configuration;
  rows: { connection: NamedConnection; pool: ExecutionPool }[];
  theme: PluginScreenProps["theme"];
  disabled: boolean;
  onChange(value: Configuration["defaultExecution"]): void;
}) {
  const [open, setOpen] = useState(false);
  const choices: { key: string; label: string; value: Configuration["defaultExecution"] }[] = [
    { key: "none", label: "No default", value: null },
    ...(!config.requirePool ? [{ key: "local", label: "Local", value: "local" as const }] : []),
    ...rows.map(({ connection, pool }) => ({
      key: `${connection.id}:${pool.id}`,
      label: executionPools([pool])[0].label,
      value: { connectionId: connection.id, pool: pool.id, privileged: pool.privileged },
    })),
  ];
  const current = config.defaultExecution;
  const selected = choices.find(({ value }) => value === current ||
    (value && value !== "local" && current && current !== "local" &&
      value.connectionId === current.connectionId && value.pool === current.pool &&
      value.privileged === current.privileged));
  const label = selected?.label ?? `${current === "local" ? "Local" : current?.pool} (unavailable)`;

  return (
    <View style={{ gap: 6, minWidth: 0 }}>
      <View style={{ flexDirection: "row", alignItems: "center", flexWrap: "wrap", gap: 8 }}>
        <Text style={{ color: theme.colors.foreground, fontWeight: "600" }}>Default for new workspaces</Text>
        <Pressable
          accessibilityRole="button"
          accessibilityLabel={`Default for new workspaces, ${label}`}
          accessibilityState={{ expanded: open, disabled }}
          disabled={disabled}
          onPress={() => setOpen(!open)}
          style={{
            flexShrink: 1, minWidth: 0, flexDirection: "row", alignItems: "center", gap: 8,
            borderWidth: 1, borderColor: theme.colors.border, borderRadius: 8, padding: 8,
            opacity: disabled ? 0.45 : 1,
          }}
        >
          <Text style={{ color: theme.colors.foreground, flexShrink: 1 }}>{label}</Text>
          <Icon name="ChevronDown" size={16} color={theme.colors.foregroundMuted} />
        </Pressable>
      </View>
      {open && <View accessibilityRole="radiogroup" accessibilityLabel="Default for new workspaces">
        {choices.map(({ key, label, value }) => (
          <Choice key={key} role="radio" label={label} theme={theme} checked={key === selected?.key}
            disabled={disabled} onChange={() => {
              setOpen(false);
              if (key !== selected?.key) onChange(value);
            }} />
        ))}
      </View>}
    </View>
  );
}

function blankConnection(id: string, name = ""): NamedConnection {
  return { id, name, gateway: true, controllerUrl: "", tokenFile: "", caFile: "" };
}

export function KubePoolsScreen({ host, theme, layout }: PluginScreenProps) {
  const settings = useSettings(poolSettings);
  const check = useRpc(controllerCheck);
  const list = useRpc(workspacesList);
  const stop = useRpc(instanceStop);
  const forward = useRpc(portForwards);
  const retrySetup = useRpc(workspaceSetupRetry);
  const prepareSave = useRpc(prepareSettingsSave);
  const [expandedRows, setExpandedRows] = useState<Set<string>>(() => new Set());
  const [tab, setTab] = useState<TabId>(TABS[0].id);
  const [editor, setEditor] = useState<{ connection: NamedConnection; existing: boolean } | null>(null);
  const [editorCheck, setEditorCheck] = useState<Awaited<ReturnType<typeof check>> | null>(null);
  const [discovery, setDiscovery] = useState<{
    revision: string;
    checks: Map<string, ControllerCheck | null>;
  } | null>(null);
  const [rows, setRows] = useState<Awaited<ReturnType<typeof list>>["workspaces"] | null>(null);
  const [selection, setSelection] = useState<{ workspace: string; connectionId: string; pool?: string } | null>(null);
  const [confirmation, setConfirmation] = useState<{ id: string; revision: string } | null>(null);
  const [portEditor, setPortEditor] = useState<{
    workspaceId: string;
    input: string;
    forwards: Awaited<ReturnType<typeof forward>>["forwards"];
  } | null>(null);
  // Keep the original operation across tab, pool and port editor changes.
  const cache = useQueryClient();
  const [parkingRows, setParkingRows] = useState(new Map<string, ParkingRow>());
  const [busy, setBusy] = useState(false);
  const [rowErrors, setRowErrors] = useState<Record<string, string>>({});
  const [error, setError] = useState<string | null>(null);
  const [discoveryRun, setDiscoveryRun] = useState(0);
  const revision = settings.status === "ready" ? settings.revision : null;
  const checks = discovery?.revision === revision ? discovery.checks : undefined;
  const latestList = useRef(0);

  useEffect(() => {
    const expires = Math.min(...[...parkingRows.values()].map(row => row.current && row.expires || Infinity));
    if (!Number.isFinite(expires)) return;
    const timer = setTimeout(() => setParkingRows(previous => new Map([...previous].map(([key, row]) =>
      [key, row.expires && row.expires <= Date.now() ? { ...row, current: undefined } : row]))), Math.max(0, expires - Date.now()));
    return () => clearTimeout(timer);
  }, [parkingRows]);

  // A refresh may overlap an explicit action or a settings change. Only
  // the newest result may update observations. Retain recovery separately.
  async function refreshRows() {
    const request = ++latestList.current;
    try {
      const { workspaces } = await list({ availability: true });
      if (request !== latestList.current) return;
      setRows(workspaces);
      setParkingRows(previous => {
        const next = new Map(previous);
        for (const [key, saved] of previous) {
          if (!saved.current) continue;
          const row = workspaces.find(w => JSON.stringify([host.id, w.id]) === key);
          if (row && saved.current.state !== "held" && agrees(row, saved.current)) continue;
          next.set(key, { ...saved, current: undefined });
        }
        return next;
      });
    } catch (error) {
      if (request !== latestList.current) return;
      setRows(previous => previous?.map(row => ({
        ...row, sandbox: "unknown", instanceLookupError: undefined, setup: undefined, checkout: undefined,
        availability: undefined, noVisiblePods: undefined, inventoryClear: undefined, parked: undefined,
      })) ?? null);
      setParkingRows(previous => new Map([...previous].map(([key, saved]) => [key, { ...saved, current: undefined }])));
      throw error;
    }
  }

  useEffect(() => {
    if (settings.status !== "ready") return;
    let current = true;
    const { revision } = settings;
    setDiscovery({ revision, checks: new Map() });
    setRows(null);
    setSelection(null);
    setConfirmation(null);
    setPortEditor(null);
    void refreshRows().catch(() => {
      if (current) setError("The workspace list could not be read.");
    });
    for (const connection of settings.values.connections.filter(isConfigured)) {
      function record(result: ControllerCheck | null) {
        if (current) {
          setDiscovery((previous) => previous?.revision === revision
            ? { revision, checks: new Map(previous.checks).set(connection.id, result) }
            : previous);
        }
      }
      void check(connection).then(record, () => record(null));
    }
    return () => { current = false; latestList.current++; };
  }, [host.id, revision, discoveryRun]);

  useEffect(() => {
    if (tab !== "workspaces" || !revision || busy) return;
    let current = true;
    let timer: ReturnType<typeof setTimeout>;
    const poll = () => {
      timer = setTimeout(() => {
        void refreshRows().catch(() => {}).finally(() => { if (current) poll(); });
      }, 5_000);
    };
    poll();
    return () => { current = false; clearTimeout(timer); };
  }, [host.id, tab, revision, busy, discoveryRun]);

  async function action(fn: () => Promise<void>, workspaceId?: string) {
    setBusy(true);
    setError(null);
    if (workspaceId) setRowErrors(({ [workspaceId]: _, ...remaining }) => remaining);
    try {
      await fn();
    } catch (e) {
      const message = e instanceof Error ? e.message : "The operation failed.";
      if (workspaceId) setRowErrors((previous) => ({ ...previous, [workspaceId]: message }));
      else setError(message);
    } finally {
      setBusy(false);
    }
  }

  async function save(values: Configuration) {
    if (settings.status !== "ready" && settings.status !== "invalid") return;
    const parsed = settingsSchema.parse(values);
    await prepareSave({ revision: settings.revision, values: parsed });
    if (!(await settings.save(parsed, settings.revision))) throw new Error("Settings changed. Try again.");
  }

  if (settings.status === "loading") return <Loading />;
  const config = settings.status === "ready" ? settings.values : settingsSchema.parse({});
  const migrating = needsGatewayMigration(config);
  const gateway = migrating ? undefined : config.connections[0];
  const validated = editor && namedConnectionSchema.safeParse(editor.connection);
  const workspaceRows = tab === "workspaces" ? rows?.flatMap((row) => {
    const connection = config.connections.find(({ id }) => id === row.assignedConnection);
    return connection ? [{ row, connection }] : [];
  }) : undefined;
  const available = config.connections.filter(({ id }) => checks?.get(id)?.pools.length);
  const text = { color: theme.colors.foregroundMuted, fontSize: 14, lineHeight: 21 };
  const pad = layout.compact ? 16 : 28;

  function choose(workspace: string, connectionId: string, pool?: string) {
    const standard = checks?.get(connectionId)?.pools.find(({ id, privileged }) => id === "standard" && !privileged);
    setSelection({ workspace, connectionId, pool: pool ?? standard?.id });
  }

  const poolSources = tab === "pools" ? config.connections.map((connection) => {
    const result = checks?.get(connection.id);
    return { connection, result, status: poolAvailability(connection, result) };
  }) : [];
  const poolRows = poolSources.flatMap(({ connection, result, status }) =>
    status ? [] : (result?.pools ?? []).map((pool) => ({ connection, pool })),
  );

  const poolControlsDisabled = busy || settings.status !== "ready";
  const defaultPicker = tab === "pools" && <DefaultExecutionPicker config={config} rows={poolRows} theme={theme}
    disabled={poolControlsDisabled}
    onChange={(defaultExecution) => void action(() => save({ ...config, defaultExecution }))} />;

  return (
    <View style={{ flex: 1, backgroundColor: theme.colors.surface0 }}>
      <View style={{ paddingHorizontal: pad, paddingTop: pad, gap: 14, borderBottomWidth: 1, borderBottomColor: theme.colors.border }}>
        <View style={{ flexDirection: "row", alignItems: "center", gap: 14 }}>
          <View style={{ width: 44, height: 44, borderRadius: 12, backgroundColor: theme.colors.accent, alignItems: "center", justifyContent: "center" }}>
            <Icon name="Boxes" size={26} color={theme.colors.accentForeground} />
          </View>
          <View style={{ flex: 1, gap: 2 }}>
            <Text style={{ color: theme.colors.foreground, fontSize: layout.compact ? 20 : 24, fontWeight: "700" }}>KubePools</Text>
            <Text style={{ color: theme.colors.foregroundMuted, fontSize: 13 }}>Run a workspace's agents, terminals and commands in a Kubernetes pod.</Text>
          </View>
          <ExternalLink href={setupGuide}>Setup guide</ExternalLink>
        </View>
        <ScrollView horizontal showsHorizontalScrollIndicator={false}>
          <View role="tablist" style={{ flexDirection: "row", gap: layout.compact ? 0 : 4 }}>
            {TABS.map((t) => {
              const active = tab === t.id;
              return (
                <Pressable
                  key={t.id}
                  accessibilityRole="tab"
                  aria-selected={active}
                  accessibilityLabel={t.label}
                  onPress={() => setTab(t.id)}
                  style={{ flexDirection: "row", alignItems: "center", gap: layout.compact ? 4 : 7, paddingHorizontal: layout.compact ? 2 : 14, paddingVertical: 10, borderBottomWidth: 2, borderBottomColor: active ? theme.colors.accent : "transparent" }}
                >
                  <Icon name={t.icon} size={15} color={active ? theme.colors.accent : theme.colors.foregroundMuted} />
                  <Text style={{ color: active ? theme.colors.foreground : theme.colors.foregroundMuted, fontSize: 14, fontWeight: "600" }}>{t.label}</Text>
                </Pressable>
              );
            })}
          </View>
        </ScrollView>
      </View>
      <ScrollView style={{ flex: 1 }} contentContainerStyle={{ padding: pad }}>
        <View style={[panelFrame, tab === "connection" && { maxWidth: 820 }]}>
          {(error || settings.saveError) && <Text accessibilityRole="alert" style={{ ...text, color: theme.colors.statusDanger }}>{error ?? settings.saveError}</Text>}
          {tab === "pods" && <PodsPage hostId={host.id} theme={theme} revision={revision}
            configured={config.connections.some(isConfigured)} />}
          {tab === "connection" && <WorktreeSetupCard theme={theme} entries={config.worktreeSetup}
            disabled={busy || settings.status !== "ready"}
            onSave={(worktreeSetup) => action(() => save({ ...config, worktreeSetup }))} />}
          {migrating && <Text accessibilityRole="alert" style={text}>
            Saved workspace assignments are waiting for Gateway migration. Ask your administrator to confirm that the Gateway is ready and old workspaces have stopped, then open Gateway to migrate.
          </Text>}
          {tab === "connection" && <Card theme={theme} icon={controllerIcon} title="Gateway"
            headerActions={!editor && (
              <Button theme={theme} label={migrating ? "Migrate to Gateway" : gateway ? "Manage" : "Set up Gateway"}
                icon="Settings" accessibilityLabel={gateway && !migrating ? "Edit or check Gateway" : undefined}
                disabled={busy}
                onPress={() => {
                  setEditor({ connection: gateway ?? blankConnection(standardConnectionId, "Gateway"), existing: Boolean(gateway) });
                  setEditorCheck(null);
                }} />
            )}>
            {!editor && gateway && <Text selectable style={text}>{gateway.controllerUrl}</Text>}
            {(!gateway || editor) && <Text style={text}>Use the URL and credential from your administrator.</Text>}
            {editor && (
              <View style={{ gap: 12 }}>
                {connectionFields.map(({ key, label, placeholder, help }) => (
                  <Field key={key} theme={theme} label={label} placeholder={placeholder} value={editor.connection[key]} disabled={busy}
                    help={help && (
                      <View style={{ gap: 4 }}>
                        <Text style={text}>{help}</Text>
                        <ExternalLink href={setupGuide}>Setup guide for administrators</ExternalLink>
                      </View>
                    )}
                    error={validated ? validated.error?.issues.find(({ path }) => path[0] === key)?.message : undefined}
                    onChange={(value) => { setEditor({ ...editor, connection: { ...editor.connection, [key]: value } }); setEditorCheck(null); }} />
                ))}
                <View style={{ flexDirection: "row", flexWrap: "wrap", gap: 8 }}>
                  <Button theme={theme} label="Cancel" disabled={busy} onPress={() => setEditor(null)} />
                  <Button theme={theme} label="Check connection" disabled={busy || !validated?.success}
                    onPress={() => void action(async () => setEditorCheck(await check(editor.connection)))} />
                  <Button theme={theme} label={migrating ? "Migrate saved assignments" : "Save Gateway"} primary disabled={busy || !validated?.success}
                    onPress={() => void action(async () => {
                      if (!validated?.success) return;
                      const connection = validated.data;
                      await save({
                        ...config,
                        connections: [connection],
                        workspaces: migrating ? config.workspaces.map((workspace) => ({
                          ...workspace,
                          connectionId: connection.id,
                          privileged: workspace.pool ? workspace.privileged ?? (workspace.pool === "docker") : workspace.privileged,
                        })) : config.workspaces,
                      });
                      setEditor(null);
                    })} />
                  {editor.existing && !config.workspaces.some(({ connectionId }) => connectionId === editor.connection.id) && !rows?.some(({ assignedConnection }) => assignedConnection === editor.connection.id) && (
                    <Button theme={theme} label="Remove Gateway" disabled={busy} onPress={() => void action(async () => {
                      await save({ ...config, connections: config.connections.filter(({ id }) => id !== editor.connection.id) });
                      setEditor(null);
                    })} />
                  )}
                </View>
                {editorCheck?.checks.map(({ id, label, status, detail }) => (
                  <View key={id} style={{ gap: 4 }}>
                    <Badge theme={theme} label={label + " · " + (status === "ok" ? "Verified" : status === "fail" ? "Failed" : "Skipped")}
                      tone={status === "ok" ? "success" : status === "fail" ? "warning" : "muted"} />
                    <Text style={text}>{detail}</Text>
                  </View>
                ))}
              </View>
            )}
          </Card>}

          {tab === "pools" && (
            <PoolPage theme={theme} rows={poolRows} config={config} revision={revision}
              disabled={poolControlsDisabled} defaultPicker={defaultPicker}
              onRefresh={() => setDiscoveryRun((run) => run + 1)}>
              <SettingsSwitch label="Require a pool"
                hint="New sessions, terminals and setup commands must use an authorized pool. Existing sessions stay available."
                value={config.requirePool} disabled={busy || migrating || settings.status !== "ready"}
                onValueChange={(required) => void action(() => save({ ...config, requirePool: required }))} />
              {config.connections.length === 0 && <Text style={text}>Set up the Gateway to see available pools.</Text>}
              {poolSources.map(({ connection, status }) => status && (
                <View key={connection.id} style={[table.divider, { borderColor: theme.colors.border, paddingTop: 12, gap: 4 }]}>
                  <Text role="heading" style={[text, table.heading, { color: theme.colors.foreground }]}>
                    {connection.name} <Text style={text}>{connection.id}</Text>
                  </Text>
                  <Text style={text}>{status}</Text>
                </View>
              ))}
            </PoolPage>
          )}

          {tab === "workspaces" && <Card theme={theme} icon="FolderGit2" title="Workspaces"
            headerActions={<Button theme={theme} label="Refresh status" icon="RefreshCw" quiet disabled={busy || settings.status !== "ready"}
              onPress={() => void action(refreshRows)} />}>
            {workspaceRows?.length === 0 && <Text style={text}>No pool workspaces on this host.</Text>}
            {!available.length && workspaceRows?.length ? <Text style={text}>Save a Gateway credential that grants access to at least one pool.</Text> : null}
            {workspaceRows && workspaceRows.length > 0 &&
              <View accessibilityLabel="Workspaces in pools" style={[workspaceList.frame, { borderColor: theme.colors.border, backgroundColor: theme.colors.surface0 }]}>
                {workspaceRows.map(({ row, connection }, index) => {
                  const chosen = checks?.get(connection.id)?.pools.find(({ id, privileged }) =>
                    id === row.assignedPool && (row.assignedPrivilege === undefined || privileged === row.assignedPrivilege));
                  const key = JSON.stringify([host.id, row.id]);
                  const route = JSON.stringify([revision, connection.id, row.assignedPool, row.assignedPrivilege]);
                  // A new screen can recover from the daemon. The host cache
                  // also covers a lost RPC reply before the next list refresh.
                  const cacheKey = ["paseo-sandboxes.parking", host.id, row.id];
                  const saved = parkingRows.get(key) ?? cache.getQueryData<ParkingRow>(cacheKey);
                  const original = row.parking?.pending;
                  const recovered = original && original.operationId !== saved?.receipt?.operationId
                    ? { route: original.route, pending: original, parked: row.parking?.parked } : undefined;
                  const parking: ParkingRow | undefined = recovered ?? (saved?.pending || saved?.route === route ? saved :
                    row.parking?.parked ? { route, parked: true } : undefined);
                  const updateParking = (value: ParkingRow) => {
                    latestList.current++;
                    // A change invalidates the sidebar observation immediately.
                    // Even a completed operation receipt is not a current status.
                    const queryKey = badgeQueryKey(host.id, revision ?? undefined, connection.id);
                    if (value.pending || value.current || value.failed || value.receipt) {
                      clearParkedBadge(cache, queryKey, row.id);
                      if (!value.pending) void cache.refetchQueries({ queryKey, type: "active" });
                    }
                    // Cache only an unresolved request, never action permissions.
                    if (value.pending) cache.setQueryData(cacheKey, { route: value.route, pending: value.pending, parked: value.parked });
                    else cache.removeQueries({ queryKey: cacheKey, exact: true });
                    const conflict = value.current && !agrees(row, value.current);
                    setParkingRows(previous => new Map(previous).set(key, conflict ? { ...value, current: undefined } : value));
                    if (value.current || value.failed || value.pending || value.receipt) {
                      setRows(previous => previous?.map(item => {
                        if (item.id !== row.id) return item;
                        if (conflict || value.failed || value.current?.state === "held" && item.availability !== value.current.holdReason) {
                          const live = ["running", "starting", "stopping", "stuck", "failed"].includes(item.sandbox);
                          return { ...item, parking: undefined, parked: undefined, inventoryClear: undefined,
                            availability: conflict ? "conflict" : value.failed ? "transport" : undefined,
                            sandbox: live && !conflict ? item.sandbox : "unknown", noVisiblePods: conflict ? undefined : item.noVisiblePods };
                        }
                        if (value.pending || value.receipt) return {
                          ...item, parking: undefined, parked: undefined, availability: undefined,
                          sandbox: value.receipt && value.receipt.state !== "held" ? "unknown" : item.sandbox,
                          inventoryClear: undefined, noVisiblePods: undefined,
                        };
                        return { ...item, parking: undefined };
                      }) ?? null);
                    }
                  };
                  const display = workspaceDisplay(row);
                  const label = parkingLabel(parking);
                  const recovering = !!(label || parking?.parked || parking?.receipt && parking.receipt.state !== "held" ||
                    parking?.current?.state === "held" || row.parked || row.parking?.parked);
                  const protectedRow = recovering || !!row.availability || row.sandbox === "unknown";
                  // A legacy parking refusal cannot rule out a retained session.
                  // Saving a stopped assignment still requires checkRoutingChange.
                  const reviewRoute = !!chosen && !recovering && !row.checkout && (!row.setup || row.setup.state === "done") &&
                    row.sandbox === "absent" && !row.availability;
                  const choosing = selection?.workspace === row.id ? selection : null;
                  const confirming = confirmation?.id === row.id && confirmation.revision === revision;
                  const editingPorts = portEditor?.workspaceId === row.id ? portEditor : null;
                  const expanded = expandedRows.has(row.id);
                  const rawTitle = row.title?.trim() || row.name.trim() || row.directory;
                  // Generated titles can be truncated in the middle of a Markdown link.
                  const title = rawTitle.replace(/\[([^\]\n]+)\]\(https?:\/\/[^)\s]*(?:\)|$)/g, "$1");
                  const rowActionLabel = (label: string) => `${label} for ${title}`;
                  const hasInstance = row.sandbox !== "absent";
                  const phase = display.phase;
                  const status = label ?? (row.sandbox === "stuck" ? statusLabels.stuck : phase ?? statusLabels[row.sandbox]);
                  const statusColor = row.sandbox === "stuck" || status.includes("failed") || status.includes("denied")
                    ? theme.colors.statusDanger
                    : phase === "Workspace ready" ? theme.colors.statusSuccess
                    : row.sandbox === "starting" || row.sandbox === "stopping" || row.setup?.state === "pending" || row.checkout === "moving"
                      ? theme.colors.statusWarning : theme.colors.foregroundMuted;
                  const choices = choosing ? checks?.get(choosing.connectionId)?.pools ?? [] : [];
                  const selected = choices.find(({ id }) => id === choosing?.pool);
                  return (
                    <View key={row.id} style={[workspaceList.item, index > 0 && table.divider, { borderColor: theme.colors.border }]}>
                      <View style={[workspaceList.main, layout.compact && workspaceList.compact]}>
                        <View style={layout.compact ? workspaceList.compactSummary : workspaceList.summary}>
                          <Text role="heading" numberOfLines={2} style={[workspaceList.title, { color: theme.colors.foreground }]}>{title}</Text>
                          <Text numberOfLines={1} ellipsizeMode="middle" selectable
                            style={[workspaceList.path, { color: theme.colors.foregroundMuted }]}>{row.directory}</Text>
                        </View>
                        <View style={[workspaceList.metadata, layout.compact && workspaceList.compactMetadata]}>
                          <View style={workspaceList.status}>
                            <View style={[workspaceList.dot, { backgroundColor: statusColor }]} />
                            <Text style={[workspaceList.statusText, { color: theme.colors.foreground }]}>{status}</Text>
                          </View>
                          <Text style={[workspaceList.path, { color: chosen?.privileged ? theme.colors.statusWarning : theme.colors.foregroundMuted }]}>
                            {chosen?.label ?? row.assignedPool ?? "Choose a pool"}
                          </Text>
                        </View>
                        <Pressable accessibilityRole="button" accessibilityLabel={rowActionLabel("Details")} aria-expanded={expanded}
                          style={{ flexDirection: "row", alignItems: "center", gap: 6, paddingHorizontal: 10, minHeight: 40,
                            alignSelf: layout.compact ? "flex-start" : "center", borderRadius: 8, backgroundColor: theme.colors.surface2 }}
                          onPress={() => setExpandedRows(previous => {
                            const next = new Set(previous);
                            if (expanded) next.delete(row.id);
                            else next.add(row.id);
                            return next;
                          })}>
                          <Text style={{ color: theme.colors.foreground, fontWeight: "500", fontSize: 13 }}>Details</Text>
                          <Icon name={expanded ? "ChevronUp" : "ChevronDown"} size={15} color={theme.colors.foregroundMuted} />
                        </Pressable>
                      </View>
                      {expanded && !label && !parking?.current && display.explanation &&
                        <Text style={text}>{display.explanation}</Text>}
                      {(expanded || parking?.pending) && (
                        <View style={[workspaceList.wrap, table.divider, { borderColor: theme.colors.border, paddingTop: 6 }]}>
                          {expanded && <>
                            {reviewRoute && !choosing && (
                              <Button theme={theme} label="Change pool" icon="Layers" quiet
                                accessibilityLabel={rowActionLabel("Change pool")}
                                disabled={busy || !available.length}
                                onPress={() => {
                                  setConfirmation(null);
                                  choose(row.id, connection.id, chosen?.id);
                                }} />
                            )}
                            {!protectedRow && isConfigured(connection) && !editingPorts && (
                              <Button theme={theme} label="Forward ports" icon="Cable" quiet accessibilityLabel={rowActionLabel("Forward ports")} disabled={busy}
                                onPress={() => void action(async () => {
                                  const { forwards } = await forward({ workspaceId: row.id });
                                  const input = forwards.map(({ podPort, hostPort }) => `${podPort}:${hostPort}`).join(", ");
                                  setPortEditor({ workspaceId: row.id, input, forwards });
                                }, row.id)} />
                            )}
                            {!protectedRow && hasInstance && row.sandbox !== "stopping" && row.sandbox !== "stuck" && !confirming && (
                              <Button theme={theme} label="Stop workspace" icon="Square" danger quiet accessibilityLabel={rowActionLabel("Stop workspace")} disabled={busy || !isConfigured(connection)}
                                onPress={() => { setSelection(null); if (revision) setConfirmation({ id: row.id, revision }); }} />
                            )}
                            {reviewRoute && !choosing && !config.requirePool && (
                              <Button theme={theme} label="Use local execution" icon="Ban" quiet accessibilityLabel={rowActionLabel("Use local execution")} disabled={busy}
                                onPress={() => void action(() => save({
                                  ...config,
                                  workspaces: config.workspaces.filter(({ id }) => id !== row.id),
                                  localWorkspaces: row.createdWithPool ? [...config.localWorkspaces, row.id] : config.localWorkspaces,
                                }), row.id)} />
                            )}
                          </>}
                          {(parking?.pending || expanded && chosen && row.assignedPrivilege !== undefined && isConfigured(connection)) && !choosing && !confirming && !editingPorts &&
                            <ParkingControls route={route} row={parking}
                              update={updateParking}
                              theme={theme} workspaceId={row.id} disabled={busy || !chosen || !isConfigured(connection)}
                              run={task => action(task, row.id)} />}
                        </View>
                      )}
                      {!label && row.setup?.state === "failed" && (
                        <View style={[workspaceList.panel, { backgroundColor: theme.colors.surface1 }]}>
                          {row.setup.message && <Text style={text}>{row.setup.message}</Text>}
                          <View style={workspaceList.wrap}>
                            <Button theme={theme} label={row.setup.provisioning ? "Retry provisioning" : "Retry setup"}
                              accessibilityLabel={rowActionLabel(row.setup.provisioning ? "Retry provisioning" : "Retry setup")} disabled={busy}
                              onPress={() => void action(async () => {
                                await retrySetup({ workspaceId: row.id });
                                await refreshRows();
                              }, row.id)} />
                          </View>
                        </View>
                      )}
                      {editingPorts && (
                        <View style={[workspaceList.panel, { backgroundColor: theme.colors.surface1 }]}>
                          <Field theme={theme} label="Pod ports" value={editingPorts.input}
                            placeholder="3000, 8080:18080" hint="Use pod or pod:host, separated by commas. Leave blank to remove all forwards."
                            disabled={busy} onChange={(input) => setPortEditor({ ...editingPorts, input })} />
                          {editingPorts.forwards.map(({ host, hostPort, podPort }) => (
                            <Text key={podPort} style={text} selectable>{`${host}:${hostPort} on the daemon → pod port ${podPort}`}</Text>
                          ))}
                          <View style={workspaceList.wrap}>
                            <Button theme={theme} label="Apply forwards" disabled={busy || protectedRow} onPress={() => void action(async () => {
                              if (protectedRow) return;
                              const input = editingPorts.input.trim();
                              const ports = input ? input.split(",").map((entry) => {
                                const match = /^([0-9]{1,5})(?::([0-9]{1,5}))?$/.exec(entry.trim());
                                if (!match) throw new Error("Enter comma-separated pod or pod:host ports.");
                                return { podPort: Number(match[1]), ...(match[2] && { hostPort: Number(match[2]) }) };
                              }) : [];
                              const { forwards } = await forward({ workspaceId: row.id, ports });
                              setPortEditor({ ...editingPorts, forwards });
                            }, row.id)} />
                            <Button theme={theme} label="Close" disabled={busy} onPress={() => setPortEditor(null)} />
                          </View>
                        </View>
                      )}
                      {!protectedRow && confirming && (
                        <View style={[workspaceList.panel, { backgroundColor: theme.colors.surface1 }]}>
                          <Text style={text}>Stopping removes the workspace pod. Your Paseo workspace stays available. Running processes and ephemeral state are lost. Shared worktree files are kept.</Text>
                          <View style={{ flexDirection: "row", flexWrap: "wrap", gap: 8 }}>
                            <Button theme={theme} label="Cancel" accessibilityLabel={rowActionLabel("Cancel")} disabled={busy} onPress={() => setConfirmation(null)} />
                            <Button theme={theme} label="Stop and remove pod" accessibilityLabel={rowActionLabel("Stop and remove pod")} danger disabled={busy}
                              onPress={() => void action(async () => {
                                await stop({ workspaceId: row.id, revision: confirmation.revision });
                                setParkingRows(previous => {
                                  const next = new Map(previous);
                                  next.delete(key);
                                  return next;
                                });
                                if (editingPorts) setPortEditor(null);
                                setConfirmation(null);
                                await refreshRows();
                              }, row.id)} />
                          </View>
                        </View>
                      )}
                      {choosing && (
                        <View style={[workspaceList.panel, { backgroundColor: theme.colors.surface1 }]}>
                          <View accessibilityRole="radiogroup">
                            {choices.map((pool) => (
                              <Choice key={pool.id} theme={theme} role="radio" label={pool.label} checked={pool.id === choosing.pool}
                                description={pool.privileged ? "For trusted workspaces only." : undefined} disabled={busy}
                                onChange={() => setSelection({ ...choosing, pool: pool.id })} />
                            ))}
                          </View>
                          <View style={{ flexDirection: "row", flexWrap: "wrap", gap: 8 }}>
                            <Button theme={theme} label="Cancel" accessibilityLabel={rowActionLabel("Cancel")} disabled={busy} onPress={() => setSelection(null)} />
                            <Button theme={theme} label="Save workspace route" primary
                              accessibilityLabel={rowActionLabel("Save workspace route")}
                              disabled={busy || !selected || !reviewRoute}
                              onPress={() => void action(async () => {
                                if (!selected || !reviewRoute) return;
                                await save({ ...config, localWorkspaces: config.localWorkspaces.filter((id) => id !== row.id), workspaces: [
                                  ...config.workspaces.filter((w) => w.id !== row.id),
                                  { id: row.id, connectionId: choosing.connectionId, pool: selected.id, privileged: selected.privileged },
                                ] });
                                setSelection(null);
                              }, row.id)} />
                          </View>
                        </View>
                      )}
                      {rowErrors[row.id] && <Text accessibilityRole="alert" style={[text, { color: theme.colors.statusDanger }]}>{rowErrors[row.id]}</Text>}
                    </View>
                  );
                })}
              </View>}
          </Card>}
        </View>
      </ScrollView>
    </View>
  );
}

const panelFrame = { width: "100%", maxWidth: 1180, minWidth: 0, alignSelf: "center", gap: 20 } as const;

const table = StyleSheet.create({
  divider: { borderTopWidth: 1 },
  heading: { fontWeight: "600" },
});

const workspaceList = StyleSheet.create({
  frame: { borderWidth: 1, borderRadius: 10, overflow: "hidden" },
  item: { paddingHorizontal: 14, paddingVertical: 10, gap: 10 },
  main: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", gap: 12 },
  compact: { flexDirection: "column", alignItems: "stretch", gap: 6 },
  summary: { flexGrow: 1, flexBasis: 240, flexShrink: 1, minWidth: 0, gap: 3 },
  compactSummary: { minWidth: 0, gap: 3 },
  title: { fontSize: 14, lineHeight: 20, fontWeight: "600" },
  path: { fontSize: 12, lineHeight: 17, flexShrink: 1 },
  metadata: { flexBasis: 158, flexShrink: 1, minWidth: 0, gap: 3 },
  compactMetadata: { flexBasis: "auto", flexDirection: "row", alignItems: "center", flexWrap: "wrap", gap: 10 },
  status: { flexDirection: "row", alignItems: "center", gap: 7, minWidth: 0 },
  statusText: { fontSize: 13, lineHeight: 18, flexShrink: 1 },
  dot: { width: 7, height: 7, borderRadius: 4 },
  wrap: { flexDirection: "row", flexWrap: "wrap", alignItems: "center", gap: 6 },
  panel: { padding: 12, borderRadius: 8, gap: 8 },
});

import { useEffect, useState, type ReactNode } from "react";
import { StyleSheet, Text, View } from "react-native";
import { Icon, ScrollView, Select } from "@getpaseo/plugin/client/ui";
import { useQuery } from "@tanstack/react-query";
import { useRpc } from "@getpaseo/plugin/client";
import { displayLabel, readWarmPool, type ExecutionPool } from "../shared/contracts.js";
import type { Configuration, NamedConnection } from "../shared/settings.js";
import { Badge, Button, Card, DetailToggle, type Theme } from "./components.js";
import { MountDetails } from "./pool-mounts.js";

type Row = { connection: NamedConnection; pool: ExecutionPool };
const keyOf = ({ connection, pool }: Row) => JSON.stringify([connection.id, pool.id]);
const storageKey = "paseo-sandboxes.selected-profile";

// The last selected pool, kept across visits (browser storage where available, else this session).
let remembered: string | undefined;
function recall() {
  try { return globalThis.localStorage?.getItem(storageKey) ?? remembered; } catch { return remembered; }
}
function remember(value: string) {
  remembered = value;
  try { globalThis.localStorage?.setItem(storageKey, value); } catch { /* not available */ }
}

const isDefault = (row: Row, config: Configuration) => {
  const current = config.defaultExecution;
  return Boolean(current && current !== "local" && current.connectionId === row.connection.id &&
    current.pool === row.pool.id && current.privileged === row.pool.privileged);
};

const containerName = ({ kind, name }: { kind: string; name: string }) =>
  kind === "main" ? "Main" : kind === "init" ? `Init (${name})`
    : name === "docker" ? "Docker sidecar" : name === "mcp-relay" ? "MCP relay" : `Sidecar (${name})`;
const quantity = (request?: string, limit?: string) => `${request ?? "—"} / ${limit ?? "—"}`;

export function PoolPage({ theme, rows, config, revision, disabled, defaultPicker, onRefresh, children }: {
  theme: Theme;
  rows: Row[];
  config: Configuration;
  revision: string | null;
  disabled: boolean;
  defaultPicker: ReactNode;
  onRefresh(): void;
  children?: ReactNode;
}) {
  const [selection, setSelection] = useState<string | undefined>(recall);
  const [refreshToken, setRefreshToken] = useState(0);
  const selected = rows.find((row) => keyOf(row) === selection) ?? rows.find((row) => isDefault(row, config)) ?? rows[0];
  const optionLabel = (row: Row) =>
    `${displayLabel(row.pool)}${config.connections.length > 1 ? ` · ${row.connection.name}` : ""}`;
  const picker = selected && rows.length > 1 && <Select title="Pool" icon="Layers"
    value={keyOf(selected)} disabled={disabled}
    options={rows.map((row) => ({ value: keyOf(row), label: optionLabel(row) }))}
    onValueChange={({ value }) => { setSelection(value); remember(value); }} />;
  const actions = <View style={styles.toolbar}>
    <View style={styles.defaultPicker}>{defaultPicker}</View>
    {selected && <Button theme={theme} label="Refresh" icon="RefreshCw" disabled={disabled}
      onPress={() => { onRefresh(); setRefreshToken((token) => token + 1); }} />}
  </View>;
  return (
    <Card theme={theme} icon="Layers" title="Pools" headerControl={picker} headerActions={actions}>
      {selected && <PoolDetails theme={theme} selected={selected} label={optionLabel(selected)}
        revision={revision} refreshToken={refreshToken} />}
      {children}
    </Card>
  );
}

function PoolDetails({ theme, selected, label, revision, refreshToken }: {
  theme: Theme;
  selected: Row;
  label: string;
  revision: string | null;
  refreshToken: number;
}) {
  const { connection, pool } = selected;
  const [resourcesOpen, setResourcesOpen] = useState(false);
  const containers = pool.resources?.length ?? 0;
  const text = { color: theme.colors.foregroundMuted, fontSize: 13, lineHeight: 19 };
  const strong = { color: theme.colors.foreground, fontSize: 13, lineHeight: 19 };
  const heading = { color: theme.colors.foreground, fontSize: 15, fontWeight: "600" as const };
  const border = { borderColor: theme.colors.border };
  const controller = pool.controller ?? connection.name;

  return (
    <View style={styles.page}>
      <View style={styles.section}>
        <View style={styles.titleRow}>
          <Text role="heading" style={[heading, { fontSize: 18 }]}>{label}</Text>
          {pool.id !== controller && <Text style={text}>{pool.id}</Text>}
          {pool.privileged && <Badge theme={theme} label="Privileged" tone="warning" alignSelf="center" />}
          <Icon name="Server" size={14} color={theme.colors.foregroundMuted} />
          <Text style={text}>{controller === connection.name ? connection.name : `${controller} via ${connection.name}`}</Text>
        </View>
        {pool.description && pool.description !== "Kubernetes pod" && <Text style={text}>{pool.description}</Text>}
        {pool.privileged && <Text style={text}>Runs a privileged Docker daemon. Use only for trusted workspaces.</Text>}
      </View>

      <WarmPoolDetails theme={theme} selected={selected} revision={revision} refreshToken={refreshToken} />

      <View>
        <DetailToggle theme={theme} title="Resources" icon="Cpu" open={resourcesOpen}
          summary={`${containers} container${containers === 1 ? "" : "s"}`} onPress={() => setResourcesOpen(!resourcesOpen)} />
        {resourcesOpen && (pool.resources?.length ? (
          <View style={styles.section}>
          <Text style={text}>Request / limit per container</Text>
          <ScrollView horizontal style={styles.scroll} contentContainerStyle={styles.scrollContent}>
            <View role="table" accessibilityLabel={`${displayLabel(pool)} resources`} style={[styles.table, border]}>
              <View role="row" style={[styles.row, { backgroundColor: theme.colors.surface2 }]}>
                {["Container", "CPU", "RAM", "Ephemeral storage"].map((label, index) => (
                  <Text key={label} role="columnheader" style={[text, styles.header, index ? styles.resource : styles.container]}>
                    {label}
                  </Text>
                ))}
              </View>
              {pool.resources.map((container) => (
                <View key={`${container.kind}:${container.name}`} role="row" style={[styles.row, styles.divider, border]}>
                  <Text role="cell" style={[strong, styles.container]}>{containerName(container)}</Text>
                  {(["cpu", "memory", "ephemeral-storage"] as const).map((key) => (
                    <Text key={key} role="cell" style={[text, styles.resource]}>
                      {quantity(container.requests[key], container.limits[key])}
                    </Text>
                  ))}
                </View>
              ))}
            </View>
          </ScrollView>
          </View>
        ) : <Text style={text}>The controller reported no containers.</Text>)}
      </View>

      <View style={styles.section}>
        <MountDetails key={keyOf(selected)} theme={theme} revision={revision} refreshToken={refreshToken}
          target={{ connectionId: connection.id, pool: pool.id }} />
      </View>
    </View>
  );
}

function WarmPoolDetails({ theme, selected, revision, refreshToken }: {
  theme: Theme; selected: Row; revision: string | null; refreshToken: number;
}) {
  const [metrics, setMetrics] = useState(false);
  const read = useRpc(readWarmPool);
  const target = { connectionId: selected.connection.id, pool: selected.pool.id };
  const enabled = revision !== null && Boolean(selected.pool.warmPoolSizing || selected.pool.warmPoolCount);
  const query = useQuery({
    queryKey: ["paseo-kubepools.pool-warm-pool", revision, target.connectionId, target.pool],
    queryFn: () => read(target),
    enabled, refetchInterval: 10_000, retry: false,
  });
  const { refetch } = query;
  useEffect(() => {
    if (enabled && refreshToken) void refetch();
  }, [enabled, refreshToken, refetch]);
  if (!enabled) return null;

  const data = query.isError ? undefined : query.data;
  const text = { color: theme.colors.foregroundMuted, fontSize: 13, lineHeight: 19 };
  const heading = { color: theme.colors.foreground, fontSize: 15, fontWeight: "600" as const };
  const ready = data?.ready;
  const count = data?.target;
  const demand = data?.demandPerMinute;
  const lead = data?.p90LeadMs;
  return (
    <View style={{ gap: 10, backgroundColor: theme.colors.surface0, borderRadius: 10, padding: 14 }}>
      <View style={styles.titleRow}>
        <Text role="heading" style={heading}>Warm pool</Text>
        {data && <Badge theme={theme} label={data.mode === "auto" ? "Auto" : "Fixed"} />}
        {data?.mode === "auto" && <View style={{ marginLeft: "auto" }}>
          <Button theme={theme} quiet icon={metrics ? "ChevronUp" : "ChevronDown"} label="Metrics" onPress={() => setMetrics(!metrics)} />
        </View>}
      </View>
      {query.isError && <Text style={text}>Warm pool metrics unavailable.</Text>}
      {query.isPending && <Text style={text}>Loading warm pool metrics…</Text>}
      {data && (
        <View style={styles.titleRow}>
          <Text style={text}>{ready !== undefined && count !== undefined ? `${ready}/${count} Ready`
            : count !== undefined ? `Target: ${count} · Ready unavailable` : "Ready and target unavailable"}</Text>
          <Text style={text}>{data.preparing === undefined ? "Preparing unavailable" : `${data.preparing} preparing`}</Text>
          {data.mode === "auto" && <>
            <Text style={text}>{`Min ${data.min} · Max ${data.max}`}</Text>
            {metrics && <View style={{ width: "100%", gap: 4 }}>
            <Text style={text}>{demand === undefined ? (ready === undefined ? "Demand unavailable" : "Demand: no 5-minute observation")
              : `Demand: ${demand.toFixed(1)} eligible workspaces/min (5 min)`}</Text>
            <Text style={text}>{lead === undefined ? (ready === undefined ? "Warm-up unavailable" : "Warm-up: no recent samples")
              : `Warm-up p90: ${(lead / 1_000).toFixed(1)} s (preparation start to claimable Ready)`}</Text>
            </View>}
          </>}
        </View>
      )}
    </View>
  );
}

const styles = StyleSheet.create({
  page: { gap: 12, minWidth: 0 },
  toolbar: {
    flexDirection: "row", alignItems: "flex-start", justifyContent: "flex-end",
    flexWrap: "wrap", gap: 12, maxWidth: "100%",
  },
  defaultPicker: { flexShrink: 1, minWidth: 0 },
  section: { gap: 8 },
  titleRow: { flexDirection: "row", alignItems: "center", flexWrap: "wrap", gap: 8 },
  scroll: { flexGrow: 0, minWidth: 0 },
  scrollContent: { flexGrow: 1 },
  table: { flexGrow: 1, minWidth: 555, borderWidth: 1, borderRadius: 8, overflow: "hidden" },
  row: { flexDirection: "row", alignItems: "center", gap: 8, paddingHorizontal: 10, paddingVertical: 8 },
  divider: { borderTopWidth: 1 },
  header: { fontWeight: "600" },
  container: { width: 140 },
  resource: { flex: 1, minWidth: 115 },
});

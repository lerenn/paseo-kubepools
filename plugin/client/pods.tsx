import { Text, View } from "react-native";
import { useQuery } from "@tanstack/react-query";
import { useRpc } from "@getpaseo/plugin/client";
import { ScrollView } from "@getpaseo/plugin/client/ui";
import { instanceLabel } from "../shared/instance.js";
import { podsList } from "../shared/contracts.js";
import { Badge, Button, Card, type Theme } from "./components.js";

const columns = [
  ["Pod", 320], ["Namespace", 220], ["Workspace", 220], ["Assignment", 150], ["Status", 190],
] as const;

const tableMinWidth = columns.reduce((total, [, width]) => total + width, 2);

const statusLabels = {
  starting: "Starting",
  ready: "Ready",
  terminating: "Terminating",
  terminated: "Terminated",
  unknown: "Unknown",
} as const;

const preparationLabels = {
  checkout: "Preparing checkout",
  submodules: "Preparing submodules",
  waiting: "Waiting for pod",
} as const;

const setupLabels = {
  pending: "Setup pending",
  done: "Setup complete",
  failed: "Setup failed",
} as const;

function elapsedSeconds(startedAt: number, now: number) {
  return Number.isFinite(startedAt) && startedAt > 0 && startedAt <= now
    ? Math.floor((now - startedAt) / 1_000) : undefined;
}

export function PodsPage({ hostId, theme, revision, configured }: {
  hostId: string; theme: Theme; revision: string | null; configured: boolean;
}) {
  const list = useRpc(podsList);
  const query = useQuery({
    queryKey: ["paseo-kubepools.pods", hostId, revision],
    queryFn: () => list({}),
    enabled: configured && revision !== null,
    refetchInterval: 10_000,
    retry: false,
  });
  const text = { color: theme.colors.foregroundMuted, fontSize: 14, lineHeight: 20 };
  const borderColor = theme.colors.border;
  const pods = query.data?.pods ?? [];
  const preparations = query.data?.preparations ?? [];
  const waiting = query.data?.waiting ?? [];
  const unavailable = query.data?.unavailable ?? [];
  const observedAt = query.isError ? 0 : query.data?.observedAt ?? 0;
  return (
    <Card theme={theme} icon="Box" title="Pods" description="Workspace pods and warm slots preparing a checkout.">
      <View style={{ alignSelf: "flex-start" }}>
        <Button theme={theme} label="Refresh" icon="RefreshCw" disabled={!configured || revision === null || query.isFetching}
          onPress={() => void query.refetch()} />
      </View>
      {!configured && <Text style={text}>Set up a Gateway to view workspace pods.</Text>}
      {configured && query.isPending && revision !== null && <Text style={text}>Loading pods…</Text>}
      {query.isError && <Text accessibilityRole="alert" style={text}>The pod list could not be refreshed.</Text>}
      {unavailable.length > 0 && <Text accessibilityRole="alert" style={text}>{`Pod inventory unavailable for ${unavailable.join(", ")}.`}</Text>}
      {query.data && pods.length === 0 && preparations.length === 0 && unavailable.length === 0 && <Text style={text}>No workspace pods.</Text>}
      {waiting.length > 0 && (
        <View style={{ gap: 6 }}>
          <Text role="heading" style={[text, { color: theme.colors.foreground, fontWeight: "600" }]}>Workspace setup · no linked pod</Text>
          {waiting.map((workspace) => (
            <View key={workspace.id} style={{ flexDirection: "row", flexWrap: "wrap", alignItems: "center", gap: 8 }}>
              <Text style={text}>{workspace.pool ? `${workspace.name} · ${workspace.pool}` : workspace.name}</Text>
              <Badge theme={theme} label={setupLabels[workspace.setup]} tone="warning" />
            </View>
          ))}
        </View>
      )}
      {(pods.length > 0 || preparations.length > 0) && (
        <ScrollView horizontal style={{ flexGrow: 0, minWidth: 0 }} contentContainerStyle={{ minWidth: "100%" }}>
          <View role="table" accessibilityLabel="Workspace pods" style={{ flexGrow: 1, minWidth: tableMinWidth, borderWidth: 1, borderColor, borderRadius: 8, overflow: "hidden" }}>
            <View role="row" style={{ flexDirection: "row", backgroundColor: theme.colors.surface2 }}>
              {columns.map(([label, width]) => (
                <Text key={label} role="columnheader" style={[text, { width, flexGrow: 1, padding: 10, fontWeight: "600" }]}>{label}</Text>
              ))}
            </View>
            {preparations.map((preparation) => {
              const seconds = elapsedSeconds(preparation.startedAt ?? 0, observedAt);
              return (
                <View key={JSON.stringify([preparation.connectionId, preparation.reservationId])} role="row"
                  style={{ flexDirection: "row", borderTopWidth: 1, borderColor }}>
                  <View role="rowheader" style={{ width: columns[0][1], flexGrow: 1, padding: 10 }}>
                    <Text style={text}>{`${preparation.pool} · ${preparation.connectionName}`}</Text>
                  </View>
                  <View role="cell" style={{ width: columns[1][1], flexGrow: 1, padding: 10 }} />
                  <Text role="cell" style={[text, { width: columns[2][1], flexGrow: 1, padding: 10 }]}>—</Text>
                  <Text role="cell" style={[text, { width: columns[3][1], flexGrow: 1, padding: 10 }]}>Unassigned warm slot</Text>
                  <View role="cell" style={{ width: columns[4][1], flexGrow: 1, padding: 10, alignItems: "flex-start" }}>
                    <Badge theme={theme} label={preparationLabels[preparation.status]} tone="warning" />
                    {seconds !== undefined && <Text style={text}>{`Checkout preparation: ${seconds} s elapsed`}</Text>}
                  </View>
                </View>
              );
            })}
            {pods.map((pod) => {
              const seconds = pod.state === "starting" && pod.createdAt
                ? elapsedSeconds(Date.parse(pod.createdAt), observedAt) : undefined;
              return (
                <View key={JSON.stringify([pod.connectionId, pod.controller, pod.namespace, pod.name])} role="row"
                  style={{ flexDirection: "row", borderTopWidth: 1, borderColor }}>
                  <View role="rowheader" style={{ width: columns[0][1], flexGrow: 1, padding: 10 }}>
                    <Text style={[text, { color: theme.colors.foreground, fontWeight: "600" }]} selectable>{instanceLabel(pod.name)}</Text>
                    <Text style={text}>{`${pod.pool} · ${pod.connectionName} · ${pod.controller}`}</Text>
                  </View>
                  <Text role="cell" style={[text, { width: columns[1][1], flexGrow: 1, padding: 10 }]} selectable>{pod.namespace}</Text>
                  <View role="cell" style={{ width: columns[2][1], flexGrow: 1, padding: 10, alignItems: "flex-start", gap: 4 }}>
                    <Text style={text}>{pod.workspace?.name ?? "—"}</Text>
                    {pod.workspace?.setup && <Badge theme={theme} label={setupLabels[pod.workspace.setup]}
                      tone={pod.workspace.setup === "done" ? "success" : "warning"} />}
                  </View>
                  <Text role="cell" style={[text, { width: columns[3][1], flexGrow: 1, padding: 10 }]}>{pod.warmPool ? "Standby" : "Assigned"}</Text>
                  <View role="cell" style={{ width: columns[4][1], flexGrow: 1, padding: 10, gap: 6 }}>
                    <View style={{ flexDirection: "row", flexWrap: "wrap", alignItems: "center", gap: 6 }}>
                      <Badge theme={theme} label={statusLabels[pod.state]}
                        tone={pod.state === "ready" ? "success" : pod.state === "starting" || pod.state === "terminating" ? "warning" : "muted"} />
                      {pod.phase && <Badge theme={theme} label={pod.phase} tone="muted" />}
                    </View>
                    {seconds !== undefined && <Text style={text}>{`Pod startup: ${seconds} s elapsed`}</Text>}
                    {pod.reason && <Text style={text}>{pod.reason}</Text>}
                  </View>
                </View>
              );
            })}
          </View>
        </ScrollView>
      )}
    </Card>
  );
}

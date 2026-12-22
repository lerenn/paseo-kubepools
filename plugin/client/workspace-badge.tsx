import { useEffect, useState } from "react";
import {
  usePaseo, useSettings, type PluginWorkspaceRowBadgeItemProps,
} from "@getpaseo/plugin/client";
import { WorkspaceRowBadge } from "@getpaseo/plugin/client/ui";
import { useBadgeProgress } from "./badge-queries.js";
import { displayLabel } from "../shared/contracts.js";
import { workspaceDisplay } from "./availability.js";
import { executionChoice, executionKey } from "../shared/execution.js";
import { poolSettings } from "../shared/settings.js";

export const kubernetesIcon = {
  svg: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><path d="M12 2 20 6 22 15 16.5 22h-9L2 15l2-9z"/><circle cx="12" cy="12" r="5"/><path d="M12 12V5m0 7 5.5-4.4M12 12l6.8 1.6M12 12l3 6.3M12 12l-3 6.3M12 12l-6.8 1.6M12 12 6.5 7.6"/></svg>',
};

const poolBadgeIcon = { svg: kubernetesIcon.svg.replace('stroke="currentColor"', 'stroke="#326CE5"') };

export function PoolWorkspaceBadge({ host, layout, workspaceId }: PluginWorkspaceRowBadgeItemProps) {
  const settings = useSettings(poolSettings);
  const paseo = usePaseo();
  const config = settings.status === "ready" ? settings.values : undefined;
  const revision = settings.status === "ready" ? settings.revision : undefined;
  const saved = config?.workspaces.find(({ id }) => id === workspaceId);
  const useCreationChoice = Boolean(config && !saved && !config.localWorkspaces.includes(workspaceId));
  const [metadata, setMetadata] = useState<{ hostId: string; workspaceId: string; value: unknown }>();

  useEffect(() => {
    if (!useCreationChoice) return;
    let current = true;
    const workspace = paseo.workspaces.ref(workspaceId);
    const snapshot = workspace.current();
    if (snapshot) {
      setMetadata({ hostId: host.id, workspaceId, value: snapshot.metadata?.[executionKey] });
    } else {
      void workspace.refresh().then((next) => {
        if (current) setMetadata({ hostId: host.id, workspaceId, value: next?.metadata?.[executionKey] });
      }, () => {});
    }
    const unsubscribe = workspace.subscribe(update => {
      current = false;
      setMetadata({ hostId: host.id, workspaceId, value: update.kind === "upsert" ? update.workspace.metadata?.[executionKey] : undefined });
    });
    return () => { current = false; unsubscribe(); };
  }, [host.id, paseo, useCreationChoice, workspaceId]);

  const choice = executionChoice.safeParse(useCreationChoice && metadata?.hostId === host.id && metadata.workspaceId === workspaceId ? metadata.value : undefined);
  const route = saved ?? (choice.success && choice.data !== "local" ? choice.data : undefined);
  const connectionId = route?.connectionId;
  const poolId = route?.pool;
  const privileged = route?.privileged;
  const { row, scope, fresh, isError } = useBadgeProgress(host.id, revision, workspaceId, connectionId, poolId, privileged);
  const reconnectUntil = row?.reconnectUntil;
  const [expiredReconnect, setExpiredReconnect] = useState<number>();
  useEffect(() => {
    if (reconnectUntil === undefined || isError) return;
    const timer = setTimeout(() => setExpiredReconnect(reconnectUntil), Math.max(0, reconnectUntil - Date.now()));
    return () => clearTimeout(timer);
  }, [reconnectUntil, isError]);
  const reconnecting = reconnectUntil !== undefined && reconnectUntil !== expiredReconnect && Date.now() < reconnectUntil;

  // Keep the pool name while parking changes suppress observations. This
  // cache holds no lifecycle state and cannot cross a settings or route change.
  const labelKey = JSON.stringify([scope, poolId, privileged]);
  const [last, setLast] = useState<{ key: string; label: string; privileged: boolean }>();
  useEffect(() => {
    if (row?.label?.trim() && row.poolPrivilege !== undefined) {
      setLast({ key: labelKey, label: row.label, privileged: row.poolPrivilege });
    }
  }, [labelKey, row?.label, row?.poolPrivilege]);
  if (!poolId) return null;
  const observed = fresh ? row : undefined;
  const { phase, badge, parked, explanation } = workspaceDisplay(isError ? { sandbox: "unknown" } : observed, reconnecting);
  const known = last?.key === labelKey ? last : undefined;
  const isPrivileged = row?.poolPrivilege ?? known?.privileged ?? privileged ?? false;
  const label = row?.label?.trim() || known?.label;
  const text = label ? displayLabel({ label, privileged: isPrivileged }) : poolId;
  const privilegedText = isPrivileged ? ", privileged" : "";
  const phaseText = badge ? ` · ${badge}` : "";
  // Leave the full observation and pool name intact on compact rows.
  // Only the confirmed Parked state needs its icon to convey status.
  const compactStatus = layout?.compact && (badge === "No visible Pods" || badge === "No active Pod");
  return <WorkspaceRowBadge icon={parked ? "Pause" : compactStatus ? undefined : poolBadgeIcon} label={`${text}${phaseText}`}
    accessibilityLabel={`Pool: ${text}${privilegedText}${phase ? `, ${phase}` : ""}${explanation ? `, ${explanation}` : ""}`} />;
}

import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import {
  usePaseo, useRpc, useSettings, type PluginWorkspaceRowBadgeItemProps,
} from "@getpaseo/plugin/client";
import { WorkspaceRowBadge } from "@getpaseo/plugin/client/ui";
import { displayLabel, executionOptions, workspaceLaunchStatus, type WorkspaceProgress } from "../shared/contracts.js";
import { launchLabel } from "./worktree-setup.js";
import { executionChoice, executionKey } from "../shared/execution.js";
import { poolSettings } from "../shared/settings.js";

export const kubernetesIcon = {
  svg: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><path d="M12 2 20 6 22 15 16.5 22h-9L2 15l2-9z"/><circle cx="12" cy="12" r="5"/><path d="M12 12V5m0 7 5.5-4.4M12 12l6.8 1.6M12 12l3 6.3M12 12l-3 6.3M12 12l-6.8 1.6M12 12 6.5 7.6"/></svg>',
};

const poolBadgeIcon = { svg: kubernetesIcon.svg.replace('stroke="currentColor"', 'stroke="#326CE5"') };

const statusPollIntervalMs = 5_000;
type BadgeProgress = WorkspaceProgress & { reconnectUntil?: number };

export function PoolWorkspaceBadge({ host, workspaceId }: PluginWorkspaceRowBadgeItemProps) {
  const settings = useSettings(poolSettings);
  const paseo = usePaseo();
  const discover = useRpc(executionOptions);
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
    return () => { current = false; };
  }, [host.id, paseo, useCreationChoice, workspaceId]);

  const choice = executionChoice.safeParse(useCreationChoice && metadata?.hostId === host.id && metadata.workspaceId === workspaceId ? metadata.value : undefined);
  const route = saved ?? (choice.success && choice.data !== "local" ? choice.data : undefined);
  const connectionId = route?.connectionId;
  const poolId = route?.pool;
  const readProgress = useRpc(workspaceLaunchStatus);
  const queryClient = useQueryClient();
  const statusKey = ["sandbox-launch", host.id, workspaceId, revision, connectionId, poolId, route?.privileged];
  const progress = useQuery<BadgeProgress>({
    queryKey: statusKey,
    queryFn: async () => {
      const current = await readProgress({ workspaceId });
      const previous = queryClient.getQueryData<BadgeProgress>(statusKey);
      // The next regular poll confirms the failure. Continuing failures never renew the window.
      if (current.instanceLookupError === "transient" && previous?.instanceLookupError !== "transient") {
        return { ...current, reconnectUntil: Date.now() + 2 * statusPollIntervalMs };
      }
      return current;
    },
    enabled: Boolean(poolId),
    refetchInterval: statusPollIntervalMs,
    retry: false,
  });
  const reconnectUntil = progress.data?.reconnectUntil;
  const [expiredReconnect, setExpiredReconnect] = useState<number>();
  useEffect(() => {
    if (reconnectUntil === undefined || progress.isError) return;
    const timer = setTimeout(() => setExpiredReconnect(reconnectUntil), Math.max(0, reconnectUntil - Date.now()));
    return () => clearTimeout(timer);
  }, [reconnectUntil, progress.isError]);
  const reconnecting = reconnectUntil !== undefined && reconnectUntil !== expiredReconnect && Date.now() < reconnectUntil;
  const phase = launchLabel(progress.isError ? { sandbox: "unknown" } : progress.data, reconnecting);
  const [label, setLabel] = useState<{ key: string; value: string; privileged: boolean }>();
  const key = JSON.stringify([host.id, revision, connectionId, poolId, route?.privileged]);
  const privileged = route?.privileged;

  useEffect(() => {
    if (!connectionId || !poolId) return;
    let current = true;
    void discover({ connectionId }).then((options) => {
      const pool = options.pools.find(({ id, privileged: actual }) =>
        id === poolId && (privileged === undefined || privileged === actual));
      if (current && pool?.label.trim()) setLabel({ key, value: displayLabel(pool), privileged: pool.privileged });
    }, () => {});
    return () => { current = false; };
  }, [connectionId, discover, key, privileged, poolId]);

  if (!poolId) return null;
  // Paseo keeps the badge to one line, so the privileged suffix is left to the accessibility label.
  const known = label?.key === key ? label : undefined;
  const text = known?.value ?? poolId;
  const privilegedText = (known?.privileged ?? privileged) ? ", privileged" : "";
  const phaseText = phase && phase !== "Workspace ready" ? ` · ${phase}` : "";
  return <WorkspaceRowBadge icon={poolBadgeIcon} label={`${text}${phaseText}`}
    accessibilityLabel={`Pool: ${text}${privilegedText}${phase ? `, ${phase}` : ""}`} />;
}

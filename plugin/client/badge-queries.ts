import { useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { useEffect, useState } from "react";
import { useRpc } from "@getpaseo/plugin/client";
import { workspaceBadges, type BadgeAssignment, type WorkspaceBadge } from "../shared/contracts.js";

const statusPollIntervalMs = 5_000;
type BadgeProgress = WorkspaceBadge & { reconnectUntil?: number; poll?: number };
type Observer = { scope: string; assignment: BadgeAssignment; ignoreThrough(poll: number): void };
const visible = new WeakMap<QueryClient, Set<Observer>>();
let latestPoll = 0;

export const badgeQueryKey = (host: string, revision?: string, connection?: string) =>
  ["workspace-badges", host, revision, connection];

// Suppress only the changed row, including any result already in flight.
// Writing to the shared query would mark unrelated failed or cached reads fresh.
export function clearParkedBadge(client: QueryClient, key: ReturnType<typeof badgeQueryKey>, id: string) {
  const scope = JSON.stringify(key);
  for (const observer of visible.get(client) ?? []) {
    if (observer.scope === scope && observer.assignment.workspaceId === id) observer.ignoreThrough(latestPoll);
  }
}

export function useBadgeProgress(hostId: string, revision: string | undefined, workspaceId: string,
  connectionId?: string, poolId?: string, privileged?: boolean) {
  const [ignoreThrough, setIgnoreThrough] = useState(() => latestPoll);
  const readBadges = useRpc(workspaceBadges);
  const queryClient = useQueryClient();
  const statusKey = badgeQueryKey(hostId, revision, connectionId);
  const scope = JSON.stringify(statusKey);

  // All mounted rows on a connection share one inventory poll. Unmounting
  // removes just this observer, including when a workspace is shown twice.
  useEffect(() => {
    if (!connectionId || !poolId) return;
    const rows = visible.get(queryClient) ?? new Set();
    visible.set(queryClient, rows);
    setIgnoreThrough(latestPoll);
    const row = { scope, assignment: { workspaceId, pool: poolId, privileged }, ignoreThrough: setIgnoreThrough };
    rows.add(row);
    return () => { rows.delete(row); };
  }, [scope, queryClient, connectionId, workspaceId, poolId, privileged]);

  const progress = useQuery<BadgeProgress[]>({
    queryKey: statusKey,
    queryFn: async () => {
      // Collect sibling effects before taking the snapshot.
      await new Promise(resolve => setTimeout(resolve, 10));
      if (!connectionId || !revision) return [];
      const poll = ++latestPoll;
      const active = new Map<string, BadgeAssignment>();
      for (const { scope: group, assignment: row } of visible.get(queryClient) ?? []) {
        if (group === scope) active.set(row.workspaceId, row);
      }
      const rows = [...active.values()];
      const batches = [];
      for (let i = 0; i < rows.length; i += 128) {
        batches.push(readBadges({ connectionId, revision, rows: rows.slice(i, i + 128), availability: true }));
      }
      const current = (await Promise.all(batches)).flat();
      const previous = queryClient.getQueryData<BadgeProgress[]>(statusKey);
      return current.map(row => {
        if (row.parked) return { ...row, poll };
        const last = previous?.find(p => p.workspaceId === row.workspaceId && p.pool === row.pool && p.privileged === row.privileged);
        // The next regular poll confirms the failure. Continuing failures never renew the window.
        if (row.instanceLookupError === "transient" && last?.instanceLookupError !== "transient") {
          return { ...row, poll, reconnectUntil: Date.now() + 2 * statusPollIntervalMs };
        }
        return { ...row, poll };
      });
    },
    enabled: Boolean(connectionId && poolId),
    refetchInterval: query => query.state.status === "error" || !query.state.data?.some(row =>
      row.parked || row.availability === "parking" || row.availability === "queued" || row.availability === "restoring" ||
      row.checkout === "moving" || row.setup?.state === "pending" || row.reconnectUntil ||
      (row.sandbox !== "absent" && row.sandbox !== "unknown"))
      ? 30_000 : statusPollIntervalMs,
    staleTime: query => query.state.data?.some(row => row.parked || row.availability === "parking" ||
      row.availability === "restoring" || row.availability === "queued") ? 2 * statusPollIntervalMs : 35_000,
    refetchOnMount: "always",
    gcTime: 0,
    retry: false,
  });
  const row = progress.data?.find(p => p.workspaceId === workspaceId && p.pool === poolId && p.privileged === privileged);
  const fresh = (row?.poll ?? 0) > ignoreThrough && progress.isFetchedAfterMount &&
    !progress.isError && !progress.isStale;
  return { scope, row, fresh, isError: progress.isError };
}

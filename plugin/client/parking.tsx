import { useRef } from "react";
import { Text, View } from "react-native";
import { useRpc } from "@getpaseo/plugin/client";
import { checkReceipt, parkingLookup, parkWorkspace, requeueWorkspace,
  type ParkingAction, type ParkingChange, type ParkingStatus } from "../shared/parking.js";
import { Button, type Theme } from "./components.js";
import { parkingExplanation } from "./availability.js";
import type { WorkspaceProgress } from "../shared/contracts.js";

export type ParkingRow = {
  route: string;
  parked?: boolean;
  pending?: ParkingChange & { action: ParkingAction };
  current?: ParkingStatus;
  expires?: number;
  failed?: boolean;
  receipt?: ParkingStatus;
};

// An explicit lookup can enable a change only while its independently
// observed runtime agrees. A receipt is never such an observation.
export function agrees(progress: WorkspaceProgress, current: ParkingStatus) {
  if (current.state === "held") {
    return current.holdReason !== "no_active_instance" && current.holdReason !== "no_route" ||
      progress.availability === current.holdReason;
  }
  if (progress.checkout || progress.setup && progress.setup.state !== "done" || progress.instanceLookupError) return false;
  if (current.state === "running") return progress.sandbox === "running" && !progress.parked &&
    !progress.noVisiblePods && !progress.availability;
  if (current.state === "parked") return !!progress.parked && !progress.availability &&
    (progress.sandbox === "unknown" || progress.sandbox === "absent");
  return current.state === progress.availability;
}

export function parkingLabel(row?: ParkingRow) {
  if (row?.pending) return row.pending.action === "park" ? "Park pending" : "Requeue pending";
  switch (row?.current?.state) {
    case "parked": return "Parked";
    case "parking": return "Parking";
    case "queued": return "Queued";
    case "restoring": return "Restoring";
  }
}

export function ParkingControls({ workspaceId, route, row, update, theme, disabled, run }: {
  workspaceId: string;
  route: string;
  row?: ParkingRow;
  update(row: ParkingRow): void;
  theme: Theme;
  disabled: boolean;
  run(task: () => Promise<void>): Promise<void>;
}) {
  const lookup = useRpc(parkingLookup);
  const park = useRpc(parkWorkspace);
  const requeue = useRpc(requeueWorkspace);
  const active = useRef(false);
  const current = row?.current;
  const receipt = row?.receipt;
  const pending = row?.pending;
  const parked = row?.parked || current?.state === "parked";
  const moved = !!pending && row.route !== route;

  function submit(change: boolean) {
    if (disabled || active.current || moved) return;
    active.current = true;
    void run(async () => {
      if (!change && !pending) {
        update({ route, parked });
        try {
          const status = await lookup({ workspaceId, availability: true });
          update({ route, current: status, expires: Date.now() + 30_000,
            parked: status.state === "parked" || (parked && status.state === "held") });
        } catch (error) {
          update({ route, parked, failed: true });
          throw error;
        }
        return;
      }
      let op = pending;
      let result: ParkingStatus;
      if (change) {
        if (op || !current || !row?.expires || row.expires <= Date.now() || !(current.canPark || current.canRequeue)) return;
        if (!globalThis.crypto?.randomUUID) throw new Error("This client cannot generate an operation ID.");
        const input = { workspaceId, operationId: globalThis.crypto.randomUUID(), expectedRevision: current.revision };
        op = { ...input, action: current.canPark ? "park" : "requeue" };
        update({ route, parked, pending: op });
        result = await (current.canPark ? park : requeue)(input);
      } else {
        if (!op) return;
        result = await lookup({ workspaceId, operationId: op.operationId });
      }
      checkReceipt(op, result);
      const done = result.state === "held" || result.state === "running" || result.state === "parked";
      update({ route, receipt: result, pending: done ? undefined : op,
        parked: result.state === "held" && (parked || op.action === "requeue") });
    }).finally(() => { active.current = false; });
  }

  const style = { color: theme.colors.foreground };
  const id = pending?.operationId ?? receipt?.operationId ?? current?.operationId;
  const reason = current?.holdReason ?? receipt?.holdReason;
  return (
    <>
      <Button theme={theme} label={pending ? "Check operation" : "Parking status"} quiet disabled={disabled || moved}
        onPress={() => submit(false)} />
      {(moved || receipt || reason || id || current?.canPark || current?.canRequeue) && (
        <View style={{ width: "100%", alignItems: "flex-start", gap: 4 }}>
          {moved && <Text style={style}>Routing changed. Check this operation on the original assignment.</Text>}
          {receipt && <Text style={style}>Operation result · {receipt.state}</Text>}
          {reason && <Text style={style}>{parkingExplanation(reason) ?? reason.replaceAll("_", " ")}</Text>}
          {id && <Text selectable style={style}>Operation {id}</Text>}
          {current?.canPark && <Text style={style}>Park stops temporary jobs and discards local files on temporary storage. Persistent mounts and sessions are kept.</Text>}
          {current?.canRequeue && <Text style={style}>Requeue restores the workspace. Paused jobs stay paused.</Text>}
          {(current?.canPark || current?.canRequeue) && <Button theme={theme} label={current.canPark ? "Park workspace" : "Requeue workspace"}
            danger={current.canPark} disabled={disabled || !!pending} onPress={() => submit(true)} />}
        </View>
      )}
    </>
  );
}

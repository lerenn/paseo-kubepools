import { useRef } from "react";
import { Text, View } from "react-native";
import { useRpc } from "@getpaseo/plugin/client";
import { checkReceipt, parkingLookup, parkWorkspace, requeueWorkspace,
  type ParkingAction, type ParkingChange, type ParkingStatus } from "../shared/parking.js";
import { Button, type Theme } from "./components.js";

export type ParkingRow = {
  route: string;
  parked?: boolean;
  pending?: ParkingChange & { action: ParkingAction };
  current?: ParkingStatus;
  receipt?: ParkingStatus;
};

export function parkingLabel(row?: ParkingRow) {
  if (row?.pending) return row.pending.action === "park" ? "Park pending" : "Requeue pending";
  if (row?.parked) return "Parked";
  if (row?.receipt && row.receipt.state !== "held") return "Check current status";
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
        const status = await lookup({ workspaceId });
        update({ route, current: status, parked: status.state === "parked" || (parked && status.state === "held") });
        return;
      }
      let op = pending;
      let result: ParkingStatus;
      if (change) {
        if (op || !current || !(current.canPark || current.canRequeue)) return;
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
    <View style={{ alignItems: "flex-start", gap: 4 }}>
      <Button theme={theme} label={pending ? "Check operation" : "Parking status"} quiet disabled={disabled || moved}
        onPress={() => submit(false)} />
      {moved && <Text style={style}>Routing changed. Check this operation on the original assignment.</Text>}
      {receipt && <Text style={style}>Operation result · {receipt.state}</Text>}
      {reason && <Text style={style}>{reason.replaceAll("_", " ")}</Text>}
      {id && <Text selectable style={style}>Operation {id}</Text>}
      {current?.canPark && <Text style={style}>Park stops temporary jobs and discards local files on temporary storage. Persistent mounts and sessions are kept.</Text>}
      {current?.canRequeue && <Text style={style}>Requeue restores the workspace. Paused jobs stay paused.</Text>}
      {(current?.canPark || current?.canRequeue) && <Button theme={theme} label={current.canPark ? "Park workspace" : "Requeue workspace"}
        danger={current.canPark} disabled={disabled || !!pending} onPress={() => submit(true)} />}
    </View>
  );
}

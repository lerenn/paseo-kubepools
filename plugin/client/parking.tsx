import { useRef, useState } from "react";
import { Text, View } from "react-native";
import { useRpc } from "@getpaseo/plugin/client";
import { parkingLookup, parkSandbox, requeueSandbox, type ParkingStatus } from "../shared/parking.js";
import { Button, type Theme } from "./components.js";

export function ParkingControls({ workspaceId, theme, disabled, run }: {
  workspaceId: string;
  theme: Theme;
  disabled: boolean;
  run(task: () => Promise<void>): Promise<void>;
}) {
  const lookup = useRpc(parkingLookup);
  const park = useRpc(parkSandbox);
  const requeue = useRpc(requeueSandbox);
  const [status, setStatus] = useState<ParkingStatus>();
  const [pending, setPending] = useState<string>();
  const active = useRef(false);

  function submit(change: boolean) {
    if (disabled || active.current) return;
    active.current = true;
    void run(async () => {
      setStatus(undefined);
      let result: ParkingStatus;
      if (change) {
        if (pending || !status || !(status.canPark || status.canRequeue)) return;
        if (!globalThis.crypto?.randomUUID) throw new Error("This client cannot generate an operation ID.");
        const operationId = globalThis.crypto.randomUUID();
        setPending(operationId);
        result = await (status.canPark ? park : requeue)({ workspaceId, operationId, expectedRevision: status.revision });
      } else {
        result = await lookup(pending ? { workspaceId, operationId: pending } : { workspaceId });
      }
      setStatus(result);
      if (result.state !== "unknown" && result.state !== "parking" && result.state !== "queued" && result.state !== "restoring") {
        setPending(undefined);
      }
    }).finally(() => { active.current = false; });
  }

  const style = { color: theme.colors.foreground };
  return (
    <View style={{ alignItems: "flex-start", gap: 4 }}>
      <Button theme={theme} label={pending ? "Check operation" : "Parking status"} quiet disabled={disabled}
        onPress={() => submit(false)} />
      {status && <Text style={style}>Sandbox {status.state}{status.holdReason ? " · " + status.holdReason.replaceAll("_", " ") : ""}</Text>}
      {(pending || status?.operationId) && <Text selectable style={style}>Operation {pending ?? status?.operationId}</Text>}
      {status?.canPark && <Text style={style}>Parking stops temporary workloads and discards temporary data. Persistent mounts and sessions are kept.</Text>}
      {status?.canRequeue && <Text style={style}>Requeue restores the sandbox. Paused jobs stay paused.</Text>}
      {(status?.canPark || status?.canRequeue) && <Button theme={theme} label={status.canPark ? "Park sandbox" : "Requeue sandbox"}
        danger={status.canPark} disabled={disabled || !!pending} onPress={() => submit(true)} />}
    </View>
  );
}

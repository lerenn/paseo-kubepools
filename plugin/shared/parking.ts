import { defineRpc } from "@getpaseo/plugin";
import { z } from "zod";

export const parkingId = z.string().regex(/^[A-Za-z0-9][A-Za-z0-9_.-]{0,199}$/);
const revision = z.string().regex(/^[0-9a-f]{64}$/);

export const parkingQuery = z.strictObject({
  workspaceId: parkingId,
  operationId: parkingId.optional(),
});
export const parkingChange = parkingQuery.required().extend({ expectedRevision: revision });
export type ParkingAction = "park" | "requeue";
export type ParkingQuery = z.infer<typeof parkingQuery>;
export type ParkingChange = z.infer<typeof parkingChange>;

const refusal = z.enum(["gateway_unavailable", "authority_unavailable", "operation_conflict", "revision_changed", "not_eligible"]);
export const parkingStatus = z.strictObject({
  workspaceId: parkingId,
  revision: z.union([revision, z.literal("unavailable")]),
  operationId: parkingId.optional(),
  state: z.enum(["running", "parking", "parked", "queued", "restoring", "held", "unknown"]),
  canPark: z.boolean(),
  canRequeue: z.boolean(),
  holdReason: z.string().optional(),
}).refine((s) => {
  if (s.canPark && s.state !== "running" || s.canRequeue && s.state !== "parked") return false;
  if ((s.canPark || s.canRequeue) && s.holdReason !== undefined) return false;
  if (s.state === "held") return s.revision === "unavailable" && refusal.safeParse(s.holdReason).success;
  if (s.state === "unknown") return s.revision === "unavailable" && !!s.operationId && s.holdReason === "operation_unknown";
  if (s.revision === "unavailable" || s.state !== "running" && !s.operationId) return false;
  switch (s.state) {
    case "running":
      return s.operationId ? !s.canPark && s.holdReason === undefined :
        s.holdReason === undefined || s.holdReason === "activity_unverified";
    case "parking": return s.holdReason === undefined || s.holdReason === "retirement_unconfirmed";
    case "parked": return s.holdReason === undefined || s.holdReason === "queue_unavailable";
    default: return s.holdReason === undefined;
  }
});
export type ParkingStatus = z.infer<typeof parkingStatus>;

export const parkingLookup = defineRpc({ name: "parking.status", input: parkingQuery, output: parkingStatus });
export const parkSandbox = defineRpc({ name: "parking.park", input: parkingChange, output: parkingStatus });
export const requeueSandbox = defineRpc({ name: "parking.requeue", input: parkingChange, output: parkingStatus });

// History never confers authority over the next transition.
export function readParkingResult(action: ParkingAction | "status", input: ParkingQuery | ParkingChange, value: unknown): ParkingStatus {
  const parsed = parkingStatus.safeParse(value);
  if (!parsed.success) throw new Error("Invalid parking response.");
  const s = parsed.data;
  if (s.workspaceId !== input.workspaceId ||
      action === "status" && input.operationId && s.state === "held" ||
      input.operationId && (s.operationId !== input.operationId || s.canPark || s.canRequeue) ||
      (s.state === "running" || s.state === "held" || s.state === "unknown") && input.operationId !== s.operationId ||
      "expectedRevision" in input && s.revision === input.expectedRevision) {
    throw new Error("Unconfirmed parking response.");
  }
  if (s.state !== "held" && s.state !== "unknown" &&
      (action === "park" && s.state !== "parking" && s.state !== "parked" ||
       action === "requeue" && s.state !== "queued" && s.state !== "restoring")) {
    throw new Error("Unexpected parking transition.");
  }
  return s;
}

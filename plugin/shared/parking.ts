import { defineRpc } from "@getpaseo/plugin";
import { z } from "zod";

// Workspace IDs are opaque launch identities. Count UTF-16 units, rejecting
// isolated surrogate code units without normalizing or decoding the string.
export const parkingWorkspaceId = z.string().refine(id => id.length > 0 && id.length <= 200 && !/[\0\uD800-\uDFFF]/u.test(id));
const operationId = z.string().regex(/^[A-Za-z0-9][A-Za-z0-9_.-]{0,199}$/);
const revision = z.string().regex(/^[0-9a-f]{64}$/);

export const parkingQuery = z.strictObject({
  workspaceId: parkingWorkspaceId,
  operationId: operationId.optional(),
});
export const parkingChange = parkingQuery.required().extend({ expectedRevision: revision });
export type ParkingAction = "park" | "requeue";
export type ParkingQuery = z.infer<typeof parkingQuery>;
export type ParkingChange = z.infer<typeof parkingChange>;

const refusal = z.enum(["gateway_unavailable", "authority_unavailable", "operation_conflict", "revision_changed", "not_eligible"]);
// Older Gateways can still return not_enrolled. It conveys no permission.
const availabilityReason = z.enum(["not_enrolled", "no_route", "no_active_instance"]);
export const parkingStatus = z.strictObject({
  workspaceId: parkingWorkspaceId,
  revision: z.union([revision, z.literal("unavailable")]),
  operationId: operationId.optional(),
  state: z.enum(["running", "parking", "parked", "queued", "restoring", "held", "unknown"]),
  canPark: z.boolean(),
  canRequeue: z.boolean(),
  holdReason: z.string().optional(),
}).refine((s) => {
  if (s.canPark && s.state !== "running" || s.canRequeue && s.state !== "parked") return false;
  if ((s.canPark || s.canRequeue) && s.holdReason !== undefined) return false;
  if (s.state === "held") return s.revision === "unavailable" && (refusal.safeParse(s.holdReason).success ||
    !s.operationId && availabilityReason.safeParse(s.holdReason).success);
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

const managementChange = parkingChange.extend({ operationId: z.uuidv4() });
// Existing SDK callers use the original API 2 result vocabulary. This flag
// selects current observations only and never becomes part of the JSON wire.
const lookupInput = parkingQuery.extend({ availability: z.literal(true).optional() }).refine(q => !q.availability || !q.operationId);
export const parkingLookup = defineRpc({ name: "parking.status", input: lookupInput, output: parkingStatus });
export const parkWorkspace = defineRpc({ name: "parking.park", input: managementChange, output: parkingStatus });
export const requeueWorkspace = defineRpc({ name: "parking.requeue", input: managementChange, output: parkingStatus });

// A lost acknowledgment may resolve to a completed operation. Its action
// must match even when the lookup itself is a generic status request.
export function checkReceipt(op: ParkingChange & { action: ParkingAction }, result: ParkingStatus) {
  if (result.workspaceId !== op.workspaceId || result.operationId !== op.operationId || result.canPark || result.canRequeue ||
      result.revision === op.expectedRevision || (result.state !== "held" && result.state !== "unknown" &&
        (op.action === "park" ? !["parking", "parked"].includes(result.state) : !["queued", "restoring", "running"].includes(result.state)))) {
    throw new Error("Unconfirmed parking transition. Check the original operation ID.");
  }
}

// History never confers authority over the next transition.
export function readParkingResult(action: ParkingAction | "status", input: ParkingQuery | ParkingChange, value: unknown, availability = false): ParkingStatus {
  const parsed = parkingStatus.safeParse(value);
  if (!parsed.success) throw new Error("Invalid parking response.");
  const s = parsed.data;
  if (s.workspaceId !== input.workspaceId ||
      availabilityReason.safeParse(s.holdReason).success && (!availability || action !== "status" || input.operationId) ||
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

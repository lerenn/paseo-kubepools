import type { WorkspaceProgress } from "../shared/contracts.js";
import { launchLabel } from "./worktree-setup.js";

export function parkingExplanation(reason?: string) {
  switch (reason) {
    case "not_enrolled": return "Parking is not enabled for this workspace.";
    case "no_route": return "Parking is unavailable until you launch this workspace.";
    case "no_active_instance": return "Parking requires a running workspace. Its retained session stays on this pool.";
    case "authority_unavailable": return "The controller could not verify parking status.";
    case "gateway_unavailable": return "The Gateway could not verify parking availability.";
    case "operation_conflict": case "conflict": return "Conflicting workspace information. Refresh status.";
    case "transport": return "Parking status could not be retrieved.";
    case "activity_unverified": return "Workspace activity could not be verified.";
    case "queue_unavailable": return "Requeue is unavailable.";
    case "retirement_unconfirmed": return "Waiting for the previous writer to retire.";
    case "revision_changed": return "Workspace changed. Refresh parking status.";
    case "not_eligible": return "This action is unavailable.";
    case "operation_unknown": return "Check the original operation before continuing.";
  }
}

// Keep lifecycle, parking verification and permission to act independent.
export function workspaceDisplay(row?: WorkspaceProgress, reconnecting = false) {
  const phase = launchLabel(row, reconnecting);
  const reason = row?.availability;
  const explanation = parkingExplanation(reason);
  if (!row || row.checkout || row.setup && row.setup.state !== "done" || row.instanceLookupError ||
      row.sandbox !== "unknown" && row.sandbox !== "absent") {
    const badge = phase === "Workspace ready" ? undefined : phase === "Workspace status unavailable" ? "Unavailable" : phase;
    return { phase, badge, explanation };
  }
  if (row.parked) return { phase: "Parked", badge: "Parked", parked: true };
  if (reason === "parking" || reason === "queued" || reason === "restoring") {
    const transition = { parking: "Parking", queued: "Queued", restoring: "Restoring" }[reason];
    return { phase: transition, badge: transition };
  }
  if (reason === "no_route") return { phase: "No active route", badge: "No active route", explanation };
  if (reason === "no_active_instance") return { phase: "No active Pod", badge: "No active Pod", explanation };
  if (reason === "not_enrolled") return { phase: row.noVisiblePods ? "No visible Pods" : phase, badge: "Parking off", explanation };
  if (row.noVisiblePods) return { phase: "No visible Pods", badge: "No visible Pods",
    explanation: explanation ?? "Parking availability could not be verified." };
  return { phase, badge: phase ? "Unavailable" : undefined, explanation };
}

import type { WorkspaceProgress } from "../shared/contracts.js";
import { launchLabel } from "./worktree-setup.js";

export function parkingExplanation(reason?: string) {
  switch (reason) {
    case "not_enrolled": return "This Gateway still uses an older parking policy. Ask an administrator to finish the upgrade, then check parking status again.";
    case "no_route": return "Parking is unavailable until you launch this workspace.";
    case "no_active_instance": return "Parking requires a running workspace. Its retained session stays on this pool.";
    case "authority_unavailable": return "The controller could not verify parking status. Check again after rollout or ask an administrator to verify the workspace and its storage.";
    case "gateway_unavailable": return "The Gateway could not verify parking availability.";
    case "operation_conflict": case "conflict": return "Conflicting workspace information. Refresh status.";
    case "transport": return "Parking status could not be retrieved.";
    case "activity_unverified": return "Workspace activity or launch evidence could not be verified. Check again after commands, port forwards and rollout finish. If an administrator confirms missing launch evidence, keep this workspace until its next requested normal launch on upgraded services.";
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
    // Only lifecycle progress and failures add text to the sidebar. Keep parking details in the panel.
    const badge = phase === "Workspace ready" || phase === "Workspace status unavailable" ? undefined : phase;
    return { phase, badge, explanation };
  }
  if (row.parked) return { phase: "Parked", parked: true };
  if (reason === "parking" || reason === "queued" || reason === "restoring") {
    const transition = { parking: "Parking", queued: "Queued", restoring: "Restoring" }[reason];
    return { phase: transition };
  }
  if (reason === "no_route") return { phase: "No active route", explanation };
  if (reason === "no_active_instance") return { phase: "No active Pod", explanation };
  if (reason === "not_enrolled") return { phase: row.noVisiblePods ? "No visible Pods" : phase, explanation };
  if (row.noVisiblePods) return { phase: "No visible Pods",
    explanation: explanation ?? "Parking availability could not be verified." };
  return { phase, explanation };
}

package parking

import "io"

// API 2 readers validate the exact set of hold reasons. Negotiate extensions
// on each hop, only for current observations (never receipts or commands).
const AvailabilityHeader = "X-Paseo-Parking-Availability"

func (q Request) Availability(action string, values []string) bool {
	return action == "status" && q.OperationID == "" && len(values) == 1 && values[0] == "1"
}

// ParseResult checks the controller's response before the Gateway translates
// the workspace back to the caller's address space.
func ParseResult(body io.Reader, action string, q Request) (Result, bool) {
	return ParseControllerResult(body, action, q, false)
}

func ParseControllerResult(body io.Reader, action string, q Request, availability bool) (Result, bool) {
	var v Result
	if !decode(body, &v) || v.WorkspaceID != q.WorkspaceID || q.OperationID != "" && v.OperationID != q.OperationID {
		return Result{}, false
	}
	switch v.State {
	case "held":
		if action == "status" && q.OperationID != "" {
			return Result{}, false
		}
		switch v.HoldReason {
		case "no_active_instance":
			return v, availability && action == "status" && q.OperationID == "" && v == q.Held(v.HoldReason)
		case "authority_unavailable", "revision_changed", "not_eligible", "operation_conflict":
			return v, v == q.Held(v.HoldReason)
		}
		return Result{}, false
	case "unknown":
		return v, q.OperationID != "" && v == q.Unknown()
	}
	if !revision.MatchString(v.Revision) || v.Revision == q.ExpectedRevision ||
		(v.CanPark || v.CanRequeue) && (q.OperationID != "" || v.HoldReason != "") {
		return Result{}, false
	}
	if v.OperationID != "" && !identifier.MatchString(v.OperationID) {
		return Result{}, false
	}
	if v.State != "running" && v.OperationID == "" {
		return Result{}, false
	}
	switch v.State {
	case "running":
		return v, action == "status" && v.OperationID == q.OperationID && !v.CanRequeue && (v.HoldReason == "" || q.OperationID == "" && v.HoldReason == "activity_unverified")
	case "parking":
		return v, (action == "status" || action == "park") && !v.CanPark && !v.CanRequeue && (v.HoldReason == "" || v.HoldReason == "retirement_unconfirmed")
	case "parked":
		return v, (action == "status" || action == "park") && !v.CanPark && (v.HoldReason == "" || v.HoldReason == "queue_unavailable")
	case "queued", "restoring":
		return v, (action == "status" || action == "requeue") && !v.CanPark && !v.CanRequeue && v.HoldReason == ""
	}
	return Result{}, false
}

//go:build linux

package shadowstorage

import "encoding/hex"

const CapacityVersion = "sandbox.capacity-return.v1"

// Allocation pins the original provider authority and pool at seal.
// Without this binding the cache must be retained.
type Allocation struct {
	AuthorityID string `json:"authorityId"`
	PoolID      string `json:"poolId"`
	Topology    string `json:"topology"`
}

func (a Allocation) valid() bool { return ids(a.AuthorityID, a.PoolID, a.Topology) }

// CapacityReturn is synthetic storage settlement only. Admission must
// independently authenticate it and verify usable fit. Never spend it here.
type CapacityReturn struct {
	Version         string `json:"version"`
	WorkspaceID     string `json:"workspaceId"`
	OwnerID         string `json:"ownerId"`
	OwnerGeneration uint64 `json:"ownerGeneration"`
	RouteID         string `json:"routeId"`
	RouteGeneration uint64 `json:"routeGeneration"`
	BarrierID       string `json:"barrierId"`
	Fence
	CycleID      string `json:"cycleId"`
	CheckpointID string `json:"checkpointId"`
	OperationID  string `json:"operationId"`
	PlanID       string `json:"planId"`
	Allocation
	StorageClass             string `json:"storageClass"`
	ClaimUID                 string `json:"claimUid"`
	VolumeUID                string `json:"volumeUid"`
	FinalizersSettled        bool   `json:"finalizersSettled"`
	ProvisionedReturnedBytes int64  `json:"provisionedReturnedBytes"`
	UsableCreditBytes        int64  `json:"usableCreditBytes"`
}

func (r record) expectedReturn() CapacityReturn {
	o := r.Current
	v := o.Volumes["go-cache"]
	a := r.Plan.accounting()
	return CapacityReturn{
		Version: CapacityVersion, WorkspaceID: o.WorkspaceID, OwnerID: o.OwnerID, OwnerGeneration: o.OwnerGeneration,
		RouteID: o.RouteID, RouteGeneration: o.RouteGeneration, BarrierID: o.BarrierID, Fence: o.Fence,
		CycleID: r.CycleID, CheckpointID: r.CheckpointID, OperationID: r.OperationID, PlanID: hex.EncodeToString(a.PlanID[:]),
		Allocation: o.Rebuild.Allocation, StorageClass: v.Class, ClaimUID: v.ClaimUID, VolumeUID: v.PVUID,
		FinalizersSettled: true, ProvisionedReturnedBytes: 8 << 30,
	}
}

// ConfirmReturn consumes a separate authenticated synthetic capacity
// authority observation. Pruning or detach alone produces no settlement.
func (s Store) ConfirmReturn(proof CapacityReturn) error {
	return s.locked(func(r *record) error {
		if r.Invalid || r.Stage != "parked" || r.Cold == "" || r.Capacity != nil || !ids(r.OperationID) ||
			!r.Current.retired() || r.Current.Return != (Reservation{}) || r.Plan.accounting().EligibleClaimBytes == 0 ||
			proof != r.expectedReturn() {
			return ErrHeld
		}
		if err := s.intact(r, false); err != nil {
			return err
		}
		r.Capacity = &proof
		return s.save(r)
	})
}

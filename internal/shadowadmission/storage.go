package shadowadmission

import "encoding/json"

// DiskScope comes from the independently approved storage operation. Match
// the provider record against this scope and the current capacity authority.
type DiskScope struct {
	WorkspaceID      string `json:"workspaceId"`
	CycleID          string `json:"cycleId"`
	OwnerID          string `json:"ownerId"`
	OwnerGeneration  int64  `json:"ownerGeneration"`
	RouteID          string `json:"routeId"`
	RouteGeneration  int64  `json:"routeGeneration"`
	ProviderTerm     int64  `json:"providerTerm"`
	BarrierID        string `json:"barrierId"`
	SnapshotRevision int64  `json:"snapshotRevision"`
	CheckpointID     string `json:"checkpointId"`
	OperationID      string `json:"operationId"`
	PlanID           string `json:"planId"`
	AuthorityID      string `json:"authorityId"`
	PoolID           string `json:"poolId"`
	Topology         string `json:"topology"`
	StorageClass     string `json:"storageClass"`
	ClaimUID         string `json:"claimUid"`
	VolumeUID        string `json:"volumeUid"`
}

type capacityReturn struct {
	DiskScope
	Version                  string `json:"version"`
	FinalizersSettled        bool   `json:"finalizersSettled"`
	ProvisionedReturnedBytes int64  `json:"provisionedReturnedBytes"`
	UsableCreditBytes        int64  `json:"usableCreditBytes"`
}

type credit struct {
	capacityReturn
	Applied int64
}

// DiskReport is a separate, authenticated inventory of a compatible pool.
// Bounds are absolute bytes inclusive of outstanding shadow reservations.
// Logical pruning is telemetry only. A zero value proves no headroom.
type DiskReport struct {
	Scope                       DiskScope
	Revision, ValidUntil        int64
	Confirmed                   bool
	Allocatable, Quota, Backing int64
	PrunedBytes                 uint64
}

func decodeCapacity(data []byte, expected DiskScope) (capacityReturn, error) {
	var c capacityReturn
	fields, ok := object(data)
	if !ok || json.Unmarshal(data, &c) != nil || c.DiskScope != expected ||
		c.Version != "sandbox.capacity-return.v1" || !c.FinalizersSettled ||
		!positive(c.ProvisionedReturnedBytes) || c.UsableCreditBytes != 0 ||
		!positive(c.OwnerGeneration) || !positive(c.RouteGeneration) || !positive(c.ProviderTerm) || !positive(c.SnapshotRevision) ||
		!present(c.WorkspaceID, c.CycleID, c.OwnerID, c.RouteID, c.BarrierID, c.CheckpointID,
			c.OperationID, c.PlanID, c.AuthorityID, c.PoolID, c.Topology, c.StorageClass, c.ClaimUID, c.VolumeUID) {
		return capacityReturn{}, ErrInvalid
	}
	// Require every exact wire key, including the zero-credit field.
	canonical, _ := json.Marshal(c)
	required, _ := object(canonical)
	if len(fields) != len(required) {
		return capacityReturn{}, ErrInvalid
	}
	for name := range required {
		if fields[name] == nil {
			return capacityReturn{}, ErrInvalid
		}
	}
	return c, nil
}

// RecordDisk accepts a settled return and independent evidence of usable
// space. Replaying a receipt, even with a refreshed inventory, cannot mint
// another credit. Pool topology and authority are pinned on first evidence.
func (q *Queue) RecordDisk(now int64, expected DiskScope, wire []byte, d DiskReport) error {
	c, err := decodeCapacity(wire, expected)
	if err != nil || d.Scope != expected || !positive(d.Revision) ||
		d.Allocatable < 0 || d.Quota < 0 || d.Backing < 0 {
		return ErrInvalid
	}
	return q.transaction(func(s *state) error {
		if err := s.tick(now); err != nil {
			return err
		}
		p := s.Pools[c.PoolID]
		if p == nil {
			return ErrInvalid
		}
		prev := p.Disk.Scope
		if prev.PoolID != "" && (prev.AuthorityID != c.AuthorityID || prev.Topology != c.Topology ||
			prev.StorageClass != c.StorageClass) {
			return ErrConflict
		}
		old, known := s.Credits[c.OperationID]
		if known && old.capacityReturn != c {
			return ErrConflict
		}
		if known && d == p.Disk {
			return nil
		}
		if d.Revision <= p.Disk.Revision {
			return ErrFenced
		}
		if !known {
			for _, prior := range s.Credits {
				if prior.ClaimUID == c.ClaimUID || prior.VolumeUID == c.VolumeUID {
					return ErrConflict
				}
			}
			old.capacityReturn = c
		}
		if old.Applied == 0 && d.Confirmed && d.ValidUntil > now {
			old.Applied = min(c.ProvisionedReturnedBytes, p.Size.NewDisk-p.Unspent, d.Allocatable, d.Quota, d.Backing)
			p.Unspent += old.Applied
		}
		s.Credits[c.OperationID] = old
		p.Disk = d
		p.SpentSinceInventory = 0
		return nil
	})
}

func (p *pool) budget(now int64) int64 {
	d := p.Disk
	if !d.Confirmed || d.ValidUntil <= now {
		return 0
	}
	limits := min(d.Allocatable, d.Quota, d.Backing)
	return min(p.Unspent, max(0, limits-p.SpentSinceInventory))
}

func (s *state) covered(e *entry) bool {
	if e.Cost.NewDisk == 0 {
		return true
	}
	free := s.Pools[e.Pool].budget(s.Now)
	for _, c := range s.Reservations {
		other := s.Entries[c.RequestID]
		if !c.Closed && other.Pool == e.Pool {
			free -= other.Cost.NewDisk
			if free < 0 {
				return false
			}
		}
	}
	return true
}

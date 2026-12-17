//go:build linux

// Package shadowstorage is an opt-in filesystem experiment for isolated
// synthetic fixtures. It has no controller, session launcher or scheduler.
package shadowstorage

import (
	"crypto/sha256"
	"maps"
	"strings"
	"unicode/utf8"
)

type Digest [sha256.Size]byte

// The host issues a new snapshot revision on any change, gap or expiry.
// Provider leadership is independent of owner, route and admission leadership.
type Fence struct {
	ProviderTerm     uint64 `json:"providerTerm"`
	SnapshotRevision uint64 `json:"snapshotRevision"`
}

type Subject struct {
	WorkspaceID     string `json:"workspaceId"`
	OwnerID         string `json:"ownerId"`
	OwnerGeneration uint64 `json:"ownerGeneration"`
	RouteID         string `json:"routeId"`
	RouteGeneration uint64 `json:"routeGeneration"`
	BarrierID       string `json:"barrierId"`
	SessionID       string `json:"sessionId"`
}

// Opaque identities and transcript digest, never the prompt or a credential.
type Native struct {
	Thread, Provider, Mode, Format, Parent, Account, Agent, Conversation string
	Transcript                                                           Digest
}

func (n Native) sameSession(old Native) bool {
	// Authorized turns may append to the transcript between settled cycles.
	n.Transcript = old.Transcript
	return n == old
}

type Volume struct {
	Kind, ClaimUID, PVUID, Owner, Class, Access      string
	GiB                                              int
	Bound, Retained, TeardownFree, OwnershipVerified bool
	Contents                                         Digest
}

type Mount struct {
	Volume, Source, Destination, Access string
	Direct                              bool
}

type Layout struct {
	Profile string
	Volumes map[string]Volume
	Mounts  map[string]Mount
}

type Capability struct {
	Version, Authorities, Until                                  uint64
	Barrier, ConditionalClose, ExactSession, Receipts, RetainAll bool
}

type Detachment struct {
	OldPod                                                   string
	PodGone, WriterStopped, SessionRetired, BindingExclusive bool
	// Claims covered by the same, fresh retirement observation.
	Claims map[string]Volume
}

type Activity struct {
	At     Fence
	Status string
}

type Reservation struct {
	RequestID, ReservationID, Candidate string
	// Host-verified immutable action scope, including consumer and decision revision.
	Action                   Digest
	Authorized, HoldsCleared bool
}

// Snapshot is one atomic, authenticated host observation in the experiment.
// Quiet maps contain affirmative proofs only. Omitted, active or unknown
// categories, including another client writing shared refs, cannot pass.
type Snapshot struct {
	Rebuild     Manifest
	Rehydration Rehydration
	Subject
	Fence
	Layout
	Native                                                                 Native
	PodID, State                                                           string
	Host, Gateway, Provider                                                Capability
	Complete, Continuous, Sealed, Authorized, Flushed, Restorable, Settled bool
	Terminal, Canceled, SafetyStop, Fallback                               bool
	MappedPods                                                             int
	Quiet                                                                  map[string]Activity
	Fingerprints                                                           map[string]Digest
	Detached                                                               Detachment
	Return                                                                 Reservation
}

var activity = strings.Fields("session worktree repository shared-refs shared-home other-mounts daemon runtime " +
	"exec direct-exec detached terminal service socket forward docker firecracker handoff replacement demand writable-layer unknown-children " +
	"pending-prompt permission reply decision queued-launch setup child restart-policy guest-storage")
var fingerprints = strings.Fields("session-id session-format transcript head index staged unstaged untracked ignored nested symlinks modes shared-refs objects git-admin git-logs")

func ids(values ...string) bool {
	for _, v := range values {
		if strings.TrimSpace(v) == "" || !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
			return false
		}
	}
	return true
}

func number(n uint64) bool { return n > 0 && n < 1<<53 }

func (c Capability) valid(now uint64) bool {
	return c.Version == 1 && c.Authorities == 1 && now < c.Until && c.Barrier && c.ConditionalClose && c.ExactSession && c.Receipts && c.RetainAll
}

func (s Snapshot) valid(now uint64) bool {
	n := s.Native
	if !s.Host.valid(now) || !s.Gateway.valid(now) || !s.Provider.valid(now) ||
		!number(s.OwnerGeneration) || !number(s.RouteGeneration) || !number(s.ProviderTerm) || !number(s.SnapshotRevision) ||
		!ids(s.WorkspaceID, s.RouteID, s.OwnerID, s.BarrierID, s.PodID, s.SessionID, n.Provider, n.Format, n.Mode, n.Account, n.Parent, n.Agent, n.Conversation) ||
		n.Thread != s.SessionID || n.Transcript == (Digest{}) || !s.Complete || !s.Continuous || !s.Sealed || !s.Authorized ||
		!s.Flushed || !s.Restorable || !s.Settled || s.Terminal || s.Canceled || s.SafetyStop || s.Fallback ||
		len(s.Quiet) != len(activity) || len(s.Fingerprints) != len(fingerprints) {
		return false
	}
	for _, k := range activity {
		if s.Quiet[k] != (Activity{s.Fence, "quiet"}) {
			return false
		}
	}
	for _, k := range fingerprints {
		if s.Fingerprints[k] == (Digest{}) {
			return false
		}
	}
	return s.Layout.valid(s.WorkspaceID)
}

func (s Snapshot) canPark() bool {
	switch s.State {
	case "idle", "gated", "paused", "stopped":
		return s.MappedPods == 1 && s.Return == (Reservation{}) && s.Detached.OldPod == "" && !s.Detached.PodGone
	}
	return false
}

func (s Snapshot) retired() bool {
	d := s.Detached
	return s.MappedPods == 0 && d.OldPod == s.PodID && d.PodGone && d.WriterStopped &&
		d.SessionRetired && d.BindingExclusive && maps.Equal(d.Claims, s.Volumes)
}

// The positive layouts are deliberately narrow. Each Git overlay must
// already have independent durable storage and a direct, disjoint mapping.
// A copy never makes a pod-owned claim or emptyDir eligible.
func (l Layout) valid(workspace string) bool {
	sizes := map[string]int{"home": 200, "sessions": 5}
	mounts := map[string]Mount{
		"home":       {"home", "home", "/home/example", "rw", true},
		"repository": {"home", "repository", "/repo", "ro", true},
		"worktree":   {"home", "worktree", "/work", "rw", true},
		"sessions":   {"sessions", "sessions", "/var/run/paseo-sessions", "rw", true},
	}
	switch l.Profile {
	case "standard":
	case "stack":
		sizes["docker-state"], sizes["go-cache"] = 64, 8
		mounts["docker"] = Mount{"docker-state", "docker", "/var/lib/docker", "rw", true}
		mounts["containerd"] = Mount{"docker-state", "containerd", "/var/lib/containerd", "rw", true}
		mounts["go-cache"] = Mount{"go-cache", "go-cache", "/tmp/go-cache", "rw", true}
	default:
		return false
	}
	for _, k := range []string{"git-logs", "git-worktrees", "git-admin-logs", "git-submodule-logs"} {
		if _, ok := l.Volumes[k]; ok {
			sizes[k] = 1
			mounts[k] = Mount{k, k, "/git-state/" + k, "rw", true}
		}
	}
	if !maps.Equal(l.Mounts, mounts) || len(l.Volumes) != len(sizes) {
		return false
	}
	claims, pvs := map[string]bool{}, map[string]bool{}
	for name, size := range sizes {
		v := l.Volumes[name]
		access, owner := "ReadWriteOncePod", workspace
		if name == "home" || name == "sessions" {
			access, owner = "ReadWriteMany", "shared"
		}
		if v.Kind != "persistent" || v.Owner != owner || v.Access != access || v.GiB != size ||
			!v.Bound || !v.Retained || !v.TeardownFree || !v.OwnershipVerified ||
			!ids(v.Class, v.ClaimUID, v.PVUID) || v.Contents == (Digest{}) || claims[v.ClaimUID] || pvs[v.PVUID] {
			return false
		}
		claims[v.ClaimUID], pvs[v.PVUID] = true, true
	}
	return true
}

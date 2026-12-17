// Package preservation assesses supplied, synthetic sandbox inventories offline.
// It has no collectors or lifecycle hooks. Passing only permits a simulation.
package preservation

import (
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
)

// Target identifies one incarnation. Route includes the policy and profile revision.
type Target struct {
	Workspace, Owner, Route, Profile, PodUID string
	Generation                               uint64
}

// Cut is the caller's independent freshness fence. The source must invalidate
// the revision on any change, gap or expiry, including new demand.
type Cut struct {
	Target
	Epoch, Revision uint64
}

type Evidence[T comparable] struct {
	At    Cut
	Value T
}

// Fingerprint is an opaque checkpoint digest. Zero means no proof.
type Fingerprint [32]byte

// Volume describes a physical claim. Several mounts can share one claim.
// State is an opaque fingerprint of the retained contents, even for caches.
type Volume struct {
	Kind, ClaimUID, PVUID, Owner, Class, Access      string
	GiB                                              int
	Bound, Retained, TeardownFree, OwnershipVerified bool
	State                                            Fingerprint
}

// Mount keys identify logical destinations. Source pins the backing subpath,
// including any linked worktree administration mapping.
type Mount struct {
	Volume, ClaimUID, Source, Destination, Access string
	Direct                                        bool // proven free of overlays
}

type Inventory struct {
	At                                          Cut
	Complete, PodResolved, HostSealed           bool
	RouteAuthorized, Flushed, SessionRestorable bool
	Volumes                                     map[string]Evidence[Volume]
	Mounts                                      map[string]Evidence[Mount]
	// Each category covers every instance, including other clients of shared storage.
	Writers, Processes map[string]Evidence[string]
	// Opaque fingerprints only. A verified empty set also has a fingerprint.
	State map[string]Evidence[Fingerprint]
}

type Finding struct {
	Kind, Name  string
	Fresh, Pass bool
	Reason      string
}

type Report []Finding

func (r Report) AllowsSimulation() bool {
	return len(r) > 0 && !slices.ContainsFunc(r, func(f Finding) bool { return !f.Pass })
}

// Assess checks the entire inventory, even after a veto. The allowlist describes
// just two synthetic layouts. Additional storage or activity needs separate proof.
func Assess(current Cut, in Inventory) Report {
	var report Report
	add := func(name string, ok bool, reason string) {
		fresh := current.valid() && in.At == current
		if !fresh {
			ok, reason = false, "missing or stale inventory fence"
		} else if ok {
			reason = "confirmed"
		}
		report = append(report, Finding{"inventory", name, fresh, ok, reason})
	}
	add("profile", current.Profile == "standard" || current.Profile == "stack", "unsupported profile")
	add("coverage", in.Complete, "incomplete enumeration or unknown consumers")
	add("pod", in.PodResolved, "absent or ambiguous pod mapping")
	add("route", in.RouteAuthorized, "route or permissions unverified")
	add("flush", in.Flushed, "state not durably flushed")
	add("session", in.SessionRestorable, "original native session not proven resumable")
	add("host", in.HostSealed, "no exclusive host admission and prompt barrier")

	claims := map[string]int{"home": 200, "sessions": 5}
	mounts := map[string]string{
		"home": "home", "worktree": "home", "repository": "home", "sessions": "sessions",
	}
	if current.Profile == "stack" {
		claims["docker-state"], claims["go-cache"] = 64, 8
		mounts["docker"], mounts["containerd"], mounts["go-cache"] = "docker-state", "docker-state", "go-cache"
	}
	claimCount, pvCount, destinations := map[string]int{}, map[string]int{}, map[string]int{}
	for _, v := range in.Volumes {
		claimCount[v.Value.ClaimUID]++
		pvCount[v.Value.PVUID]++
	}
	for _, m := range in.Mounts {
		destinations[m.Value.Destination]++
	}

	check(&report, current, "volume", slices.Collect(maps.Keys(claims)), in.Volumes, "bound and retained", func(name string, v Volume) string {
		switch v.Kind {
		case "pod-owned":
			return "pod-owned claim can be collected with the pod"
		case "emptyDir":
			return "pod-local data would be lost"
		case "persistent":
		default:
			return "unknown or legacy storage"
		}
		if !v.OwnershipVerified || !v.Bound || !v.TeardownFree || !v.Retained {
			return "owner, binding, retention or teardown exclusion unproven"
		}
		if blank(v.ClaimUID, v.PVUID, v.Class, v.Owner) || v.State == (Fingerprint{}) || claimCount[v.ClaimUID] != 1 || pvCount[v.PVUID] != 1 {
			return "missing or ambiguous durable identity or contents"
		}
		access := "ReadWriteMany"
		if name == "docker-state" || name == "go-cache" {
			access = "ReadWriteOncePod"
			if v.Owner != current.Workspace {
				return "foreign workspace claim"
			}
		}
		if v.GiB != claims[name] || v.Access != access {
			return "unexpected volume size or access mode"
		}
		return ""
	})
	check(&report, current, "mount", slices.Collect(maps.Keys(mounts)), in.Mounts, "direct original binding", func(name string, m Mount) string {
		if !m.Direct {
			return "overlay or unverified mount"
		}
		v, exists := in.Volumes[m.Volume]
		if !exists || v.At != current || m.Volume != mounts[name] || m.ClaimUID != v.Value.ClaimUID ||
			blank(m.ClaimUID, m.Source, m.Destination) || destinations[m.Destination] != 1 {
			return "missing, ambiguous or mismatched claim mapping"
		}
		if strings.ContainsRune(m.Source+m.Destination, 0) || !fs.ValidPath(m.Source) || m.Source == "." || !path.IsAbs(m.Destination) ||
			path.Clean(m.Destination) != m.Destination || m.Destination == "/" {
			return "ambiguous mount path"
		}
		if m.Access != "rw" && !(name == "repository" && m.Access == "ro") {
			return "unknown or incompatible mount access"
		}
		for other, peer := range in.Mounts {
			if name == other {
				continue
			}
			n := peer.Value
			if nested(m.Destination, n.Destination) || (m.ClaimUID == n.ClaimUID && nested(m.Source, n.Source)) {
				return "overlapping mounts or shared writable subpaths"
			}
		}
		if name == "go-cache" && m.Destination != "/tmp/go-cache" ||
			name == "sessions" && m.Destination != "/var/run/paseo-sessions" ||
			(name == "docker" || name == "containerd") && (m.Source != name || m.Destination != "/var/lib/"+name) {
			return "incorrect runtime data mapping"
		}
		return ""
	})

	quiet := func(_ string, value string) string {
		if value != "quiet" {
			return "active, shared or unknown activity"
		}
		return ""
	}
	check(&report, current, "writer", []string{
		"session", "worktree", "repository", "shared-refs", "shared-home", "other-mounts", "daemon", "runtime",
	}, in.Writers, "quiescent and exclusive", quiet)
	check(&report, current, "process", []string{
		"exec", "direct-exec", "detached", "terminal", "service", "socket", "forward", "docker",
		"firecracker", "handoff", "replacement", "demand", "writable-layer", "unknown-children",
	}, in.Processes, "quiescent", quiet)
	check(&report, current, "state", []string{
		"session-id", "session-format", "transcript", "head", "index", "staged", "unstaged",
		"untracked", "ignored", "nested", "symlinks", "modes", "shared-refs", "objects", "git-admin", "git-logs",
	}, in.State, "checkpointed", func(_ string, value Fingerprint) string {
		if value == (Fingerprint{}) {
			return "missing checkpoint"
		}
		return ""
	})
	return report
}

func (c Cut) valid() bool {
	return !blank(c.Workspace, c.Owner, c.Route, c.PodUID) && c.Generation > 0 && c.Epoch > 0 && c.Revision > 0
}

func nested(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func blank(values ...string) bool {
	return slices.ContainsFunc(values, func(s string) bool { return strings.TrimSpace(s) == "" })
}

// Report missing and unexpected entries as well as every supplied observation.
// Stable ordering makes two reports directly comparable.
func check[T comparable](report *Report, current Cut, kind string, required []string, observed map[string]Evidence[T], pass string, veto func(string, T) string) {
	names := slices.Clone(required)
	for name := range observed {
		if !slices.Contains(required, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		e, found := observed[name]
		f := Finding{Kind: kind, Name: name, Fresh: found && current.valid() && e.At == current}
		switch {
		case !found:
			f.Reason = "missing evidence"
		case !f.Fresh:
			f.Reason = "stale or foreign evidence"
		default:
			f.Reason = veto(name, e.Value)
			if f.Reason == "" && !slices.Contains(required, name) {
				f.Reason = "unrecognized inventory entry"
			}
			if f.Reason == "" {
				f.Pass, f.Reason = true, pass
			}
		}
		*report = append(*report, f)
	}
}

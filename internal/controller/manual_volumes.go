package controller

import (
	"context"
	"encoding/json"
	"maps"
	"slices"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/podspec"
)

type claimPin struct{ UID, Volume string }
type mountPin struct {
	Name, MountPath, SubPath, SubPathExpr, MountPropagation string
	ReadOnly                                                bool
}
type volumePin struct {
	Name, Kind, Claim string
	ReadOnly          bool
}

func classify(raw json.RawMessage) (volumePin, error) {
	var fields map[string]json.RawMessage
	var v volumePin
	if json.Unmarshal(raw, &fields) != nil || len(fields) != 2 || json.Unmarshal(fields["name"], &v.Name) != nil || v.Name == "" {
		return v, errParkingUnavailable
	}
	delete(fields, "name")
	for kind, b := range fields {
		var data map[string]json.RawMessage
		if json.Unmarshal(b, &data) != nil || data == nil {
			return v, errParkingUnavailable
		}
		v.Kind = kind
		switch kind {
		case "persistentVolumeClaim":
			if json.Unmarshal(data["claimName"], &v.Claim) != nil || v.Claim == "" {
				return v, errParkingUnavailable
			}
			if b, ok := data["readOnly"]; ok && json.Unmarshal(b, &v.ReadOnly) != nil {
				return v, errParkingUnavailable
			}
		case "emptyDir":
		case "ephemeral":
			var template struct{ Spec map[string]any }
			if json.Unmarshal(data["volumeClaimTemplate"], &template) != nil || len(template.Spec) == 0 {
				return v, errParkingUnavailable
			}
		case "projected", "secret", "configMap", "downwardAPI":
		default:
			return v, errParkingUnavailable
		}
	}
	return v, nil
}

type mountSet struct {
	RestartPolicy string
	Name          string
	VolumeMounts  []mountPin
	VolumeDevices []json.RawMessage
}
type parkingSpec struct {
	Volumes                    []json.RawMessage
	Containers, InitContainers []mountSet
}

// Compare the effective mounts against the independently rebuilt pool.
// Keep dynamic expressions and raw devices out of this lifecycle.
func (m podManifest) storage() (parkingSpec, error) {
	var s parkingSpec
	pod := m.object.(podspec.Pod)
	if json.Unmarshal(wireJSON(pod.Spec), &s) != nil || len(s.Containers) == 0 {
		return s, errParkingUnavailable
	}
	return s, nil
}

func (r coldLaunch) layout(c *Controller, p *leadership.WorkspacePod, m podManifest) bool {
	if !r.matches(c, p) {
		return false
	}
	for k, v := range m.annotations {
		if x, ok := p.Metadata.Annotations[k]; !ok || x != v {
			return false
		}
	}
	spec, err := m.storage()
	if err != nil || len(spec.Volumes) != len(p.Spec.Volumes) || len(spec.Containers) != len(p.Spec.Containers) || len(spec.InitContainers) != len(p.Spec.InitContainers) || len(p.Spec.EphemeralContainers) > 0 {
		return false
	}
	volumes := map[string]volumePin{}
	for i, raw := range p.Spec.Volumes {
		got, e := classify(raw)
		want, e2 := classify(spec.Volumes[i])
		if e != nil || e2 != nil || got != want || volumes[got.Name].Name != "" {
			return false
		}
		volumes[got.Name] = got
	}
	for i, container := range spec.Containers {
		actual := p.Spec.Containers[i]
		if !container.matches(actual.Name, actual.VolumeMounts, actual.VolumeDevices, volumes) {
			return false
		}
	}
	for i, container := range spec.InitContainers {
		actual := p.Spec.InitContainers[i]
		if actual.RestartPolicy != "" || container.RestartPolicy != "" {
			return false
		}
		if !container.matches(actual.Name, actual.VolumeMounts, actual.VolumeDevices, volumes) {
			return false
		}
	}
	return true
}

func (s mountSet) matches(name string, mounts, devices []json.RawMessage, volumes map[string]volumePin) bool {
	if name != s.Name || len(mounts) != len(s.VolumeMounts) || len(devices) != 0 || len(s.VolumeDevices) != 0 {
		return false
	}
	for i, raw := range mounts {
		var m mountPin
		if json.Unmarshal(raw, &m) != nil || m != s.VolumeMounts[i] || m.SubPathExpr != "" || m.MountPropagation != "" && m.MountPropagation != "None" || volumes[m.Name].Name == "" {
			return false
		}
	}
	return true
}

// Read each distinct PVC by name. Shared subpaths keep the same backing
// identity. Temporary volumes and projected inputs have no retained claim.
func (r coldLaunch) claims(ctx context.Context, c *Controller, m podManifest, initial bool) (map[string]claimPin, error) {
	s, err := m.storage()
	if err != nil {
		return nil, err
	}
	pins := map[string]claimPin{}
	for _, raw := range s.Volumes {
		v, err := classify(raw)
		if err != nil {
			return nil, err
		}
		if v.Claim == "" || pins[v.Claim].UID != "" {
			continue
		}
		claim, err := c.client.GetVolumeClaim(ctx, v.Claim)
		if err != nil || claim == nil || claim.Metadata.Name != v.Claim || claim.Metadata.UID == "" || claim.Metadata.DeletionTimestamp != nil || !initial && (claim.Spec.VolumeName == "" || claim.Status.Phase != "Bound") || slices.ContainsFunc(claim.Metadata.Owners, func(o leadership.Owner) bool { return o.Kind == "Pod" }) {
			return nil, errParkingUnavailable
		}
		for _, old := range pins {
			if old.UID == claim.Metadata.UID || old.Volume != "" && old.Volume == claim.Spec.VolumeName {
				return nil, errParkingUnavailable
			}
		}
		pins[v.Claim] = claimPin{claim.Metadata.UID, claim.Spec.VolumeName}
	}
	if !initial && !maps.EqualFunc(r.Claims, pins, func(old, next claimPin) bool {
		return old.UID == next.UID && (old.Volume == "" || old.Volume == next.Volume)
	}) {
		return nil, errParkingUnavailable
	}
	return pins, nil
}

func temporaryNames(m podManifest, pod string) ([]string, error) {
	spec, err := m.storage()
	if err != nil {
		return nil, err
	}
	var names []string
	for _, raw := range spec.Volumes {
		v, err := classify(raw)
		if err != nil {
			return nil, err
		}
		if v.Kind == "ephemeral" {
			names = append(names, pod+"-"+v.Name)
		}
	}
	return names, nil
}

// The generic ephemeral controller deletes its claim asynchronously. A new
// Pod with the same name must not race the old claim or adopt a replacement.
func (r coldLaunch) temporaryGone(ctx context.Context, c *Controller) bool {
	if !r.destinationFree(ctx, c) {
		return false
	}
	for _, name := range r.Temporary {
		if claim, err := c.client.GetVolumeClaim(ctx, name); err != nil || claim != nil {
			return false
		}
	}
	return true
}

//go:build linux

package shadowstorage

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Evidence for a synthetic, independently reproducible regular file. Only
// explicit cache namespaces are candidates. Unclassified files are essential.
type RebuildProof struct {
	Recipe                                        Recipe
	At                                            Fence
	Kind, ClaimUID, PVUID                         string
	Contents                                      Digest
	Inventoried, Isolated, Reproducible, ColdSafe bool
	LocalOnly, Writable, Database, CustomVolume   bool
}

type Manifest struct {
	Allocation                  Allocation
	Supported, CacheOnlyRuntime bool
	NewClaimUID, NewPVUID       string
	DedicatedGo                 bool
	Files                       map[string]RebuildProof
}

// Rehydration evidence is part of the authoritative return snapshot. It
// cannot alter the immutable identity of any retained volume.
type Rehydration struct {
	At                    Fence
	PlanID                Digest
	ColdSafe, Provisioned bool
	Cache                 Volume
	CacheMount            Mount
}

type item struct {
	Action string
	Size   int64
	Mode   fs.FileMode
}

type plan struct {
	CycleID, CheckpointID string
	At                    Fence
	Evidence              Digest
	Items                 map[string]item
}

type Accounting struct {
	PlanID Digest
	// Distinct units. File lengths omitted from a retained claim give no
	// provisioned capacity credit. Nothing in this module actually frees disk.
	SimulatedPrunedBytes, EligibleClaimBytes int64
	RebuildItems                             int
}

func (p plan) accounting() Accounting {
	data, _ := json.Marshal(p)
	a := Accounting{PlanID: sha256.Sum256(data)}
	for name, it := range p.Items {
		if it.Action != "rebuild" {
			continue
		}
		a.RebuildItems++
		if strings.HasPrefix(name, "go-cache/") {
			a.EligibleClaimBytes = 8 << 30
		} else {
			a.SimulatedPrunedBytes += it.Size
		}
	}
	return a
}

func (p RebuildProof) allowed(name string, v Volume) bool {
	if !p.Inventoried || !p.Isolated || !p.Reproducible || !p.ColdSafe ||
		p.LocalOnly || p.Writable || p.Database || p.CustomVolume || p.Contents == (Digest{}) ||
		p.ClaimUID != v.ClaimUID || p.PVUID != v.PVUID {
		return false
	}
	parts := strings.Split(name, "/")
	if len(parts) == 3 && parts[0] == "go-cache" && parts[1] == "go-cache" {
		return p.Kind == "go-cache"
	}
	if len(parts) != 4 || parts[0] != "docker-state" || (parts[1] != "docker" && parts[1] != "containerd") {
		return false
	}
	return parts[2] == "images" && p.Kind == "image" || parts[2] == "cache" && p.Kind == "build-cache"
}

func material(root string, d Digest) string {
	return filepath.Join(root, "materials", fmt.Sprintf("%x", d))
}

func identical(path string, d Digest) bool {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	return err == nil && Digest(h.Sum(nil)) == d
}

// Plan against the immutable checkpoint. Even a single unknown member
// rules out reclaiming the dedicated Go claim. The runtime claim stays.
func (s Store) makePlan(r *record) (plan, error) {
	o := r.Current
	manifest, err := json.Marshal(o)
	if err != nil {
		return plan{}, err
	}
	p := plan{r.CycleID, r.CheckpointID, o.Fence, sha256.Sum256(manifest), map[string]item{}}
	base := filepath.Join(s.Root, r.CheckpointID)
	dedicated := o.Rebuild.DedicatedGo && o.Rebuild.Allocation.valid() && ids(o.Rebuild.NewClaimUID, o.Rebuild.NewPVUID)
	for _, v := range o.Volumes {
		if o.Rebuild.NewClaimUID == v.ClaimUID || o.Rebuild.NewPVUID == v.PVUID {
			dedicated = false
		}
	}
	runtimeOnly := o.Rebuild.CacheOnlyRuntime
	err = filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if strings.HasPrefix(name, "docker-state/") {
				switch name {
				case "docker-state/docker", "docker-state/containerd", "docker-state/docker/images", "docker-state/docker/cache", "docker-state/containerd/images", "docker-state/containerd/cache":
				default:
					runtimeOnly = false
				}
			}
			if strings.HasPrefix(name, "go-cache/") && name != "go-cache/go-cache" {
				dedicated = false
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		it := item{"preserve", info.Size(), info.Mode()}
		volume, _, _ := strings.Cut(name, "/")
		proof, ok := o.Rebuild.Files[name]
		if ok && proof.At != o.Fence {
			return ErrHeld
		}
		if o.Rebuild.Supported && ok && info.Mode().IsRegular() && proof.allowed(name, o.Volumes[volume]) {
			if d, err := output(path); err != nil || d != proof.Contents {
				return ErrHeld
			}
			if s.trial(proof, it) {
				it.Action = "rebuild"
			}
		}
		if volume == "docker-state" && it.Action != "rebuild" {
			runtimeOnly = false
		}
		if volume == "go-cache" && it.Action != "rebuild" {
			dedicated = false
		}
		p.Items[name] = it
		return nil
	})
	if err != nil {
		return plan{}, err
	}
	for key := range o.Rebuild.Files {
		if _, ok := p.Items[key]; !ok {
			return plan{}, ErrHeld
		}
	}
	// A mixed runtime claim is retained in full, even its cache entries.
	for k, it := range p.Items {
		if (!dedicated && strings.HasPrefix(k, "go-cache/")) || (!runtimeOnly && strings.HasPrefix(k, "docker-state/")) {
			it.Action = "preserve"
			p.Items[k] = it
		}
	}
	return p, nil
}

// Reclaim creates an independent cold fixture. No deletion, volume change
// or capacity reservation occurs. The journal commits the effect only once.
func (s Store) Reclaim(c Cycle, at Fence) (Accounting, error) {
	var result Accounting
	err := s.locked(func(r *record) error {
		o := r.Current
		if r.Invalid || r.Stage != "parked" || r.Cold != "" || o.Return != (Reservation{}) ||
			r.CycleID != c.ID || r.CheckpointID != c.CheckpointID || o.Fence != at || !o.retired() {
			return ErrHeld
		}
		if !directory(filepath.Join(s.Root, "materials")) {
			return ErrHeld
		}
		if err := s.intact(r, false); err != nil {
			return err
		}
		a := r.Plan.accounting()
		if a.RebuildItems == 0 {
			return ErrHeld
		}
		cold, err := os.MkdirTemp(s.Root, "image-")
		if err != nil {
			return err
		}
		r.Cold = filepath.Base(cold)
		r.OperationID = rand.Text()
		for volume := range o.Volumes {
			_, err := project(filepath.Join(s.Root, r.CheckpointID, volume), filepath.Join(cold, volume), func(name string) bool {
				return r.Plan.Items[volume+"/"+name].Action == "rebuild"
			})
			if err != nil {
				return err
			}
		}
		if err = syncDir(cold); err != nil {
			return err
		}
		if err = syncDir(s.Root); err != nil {
			return err
		}
		if err = s.intact(r, false); err != nil {
			return err
		}
		if err = s.save(r); err != nil {
			return err
		}
		result = a
		return nil
	})
	return result, err
}

func (s Store) checkCold(r *record) error {
	if !image(r.Cold) {
		return ErrHeld
	}
	cold := filepath.Join(s.Root, r.Cold)
	if !directory(cold) {
		return errStorage
	}
	entries, err := os.ReadDir(cold)
	if err != nil || len(entries) != len(r.Current.Volumes) {
		return errStorage
	}
	for volume := range r.Current.Volumes {
		expected, err := project(filepath.Join(s.Root, r.CheckpointID, volume), "", func(name string) bool {
			return r.Plan.Items[volume+"/"+name].Action == "rebuild"
		})
		if err != nil {
			return err
		}
		got, err := tree(filepath.Join(cold, volume), "")
		if err != nil || got != expected {
			return errStorage
		}
	}
	return nil
}

func (r *record) prepared() bool {
	a := r.Plan.accounting()
	if a.RebuildItems == 0 {
		return r.Cold == "" && r.Current.Rehydration == (Rehydration{})
	}
	v := r.Current
	proof := v.Rehydration
	if r.Cold == "" || proof.At != v.Fence || proof.PlanID != a.PlanID || !proof.ColdSafe {
		return false
	}
	if a.EligibleClaimBytes == 0 {
		return !proof.Provisioned && proof.Cache == (Volume{}) && proof.CacheMount == (Mount{})
	}
	expected := v.Volumes["go-cache"]
	expected.ClaimUID, expected.PVUID = v.Rebuild.NewClaimUID, v.Rebuild.NewPVUID
	expected.Contents = Digest{} // replacement is empty prior to isolated reconstruction
	return r.Capacity != nil && r.Capacity.ProviderTerm == v.ProviderTerm && proof.Provisioned &&
		proof.Cache == expected && proof.CacheMount == v.Mounts["go-cache"]
}

// Rebuild solely from the cold view and independent content-addressed
// fixture inputs. Never use a preserved checkpoint as a fallback recipe.
func (s Store) restore(r *record) (string, error) {
	if r.Cold == "" {
		return cloneTree(s.Root, filepath.Join(s.Root, r.CheckpointID), r.Current)
	}
	if err := s.checkCold(r); err != nil {
		return "", err
	}
	dst, err := os.MkdirTemp(s.Root, "image-")
	if err != nil {
		return "", err
	}
	for volume := range r.Current.Volumes {
		if _, err = tree(filepath.Join(s.Root, r.Cold, volume), filepath.Join(dst, volume)); err != nil {
			return "", err
		}
	}
	for name, it := range r.Plan.Items {
		if it.Action != "rebuild" {
			continue
		}
		p := r.Current.Rebuild.Files[name]
		if !s.inputs(p) {
			return "", errStorage
		}
		dest := filepath.Join(dst, name)
		if err = build(dest, p.Recipe, it.Size, it.Mode); err != nil {
			return "", err
		}
		if got, err := output(dest); err != nil || got != p.Contents {
			return "", errStorage
		}
		if err = syncDir(filepath.Dir(dest)); err != nil {
			return "", err
		}
	}
	if err = syncDir(dst); err != nil {
		return "", err
	}
	if err = syncDir(s.Root); err != nil {
		return "", err
	}
	if err = checkTree(dst, r.Current); err != nil {
		return "", err
	}
	return filepath.Base(dst), nil
}

// Across cycles the only permitted physical substitution is the cache
// explicitly reprovisioned in the previous acknowledged restoration.
func (r *record) sameClaims(next Snapshot) bool {
	old := r.Current
	if old.Profile != next.Profile || !maps.Equal(old.Mounts, next.Mounts) || len(old.Volumes) != len(next.Volumes) {
		return false
	}
	for name, v := range old.Volumes {
		if name == "go-cache" && r.Plan.accounting().EligibleClaimBytes > 0 {
			v.ClaimUID, v.PVUID = old.Rehydration.Cache.ClaimUID, old.Rehydration.Cache.PVUID
		}
		v.Contents = next.Volumes[name].Contents
		if v != next.Volumes[name] {
			return false
		}
	}
	return true
}

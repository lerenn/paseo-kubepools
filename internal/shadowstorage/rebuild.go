//go:build linux

package shadowstorage

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
)

// Each digest names an immutable fixture input outside the workspace.
// The real dependency graph and authority are trusted host attestations.
type Recipe struct {
	Source, Dependencies, Toolchain, Platform, Instructions Digest
	Index, Config                                           Digest
	Layers                                                  []Digest
	GraphComplete, Exclusive, Authorized                    bool
	Until                                                   uint64
}

func (s Store) inputs(p RebuildProof) bool {
	r := p.Recipe
	if !r.GraphComplete || !r.Exclusive || !r.Authorized || r.Until <= s.Now() || !directory(filepath.Join(s.Root, "materials")) {
		return false
	}
	required := []Digest{r.Source, r.Dependencies, r.Toolchain, r.Platform, r.Instructions}
	if p.Kind != "go-cache" {
		if len(r.Layers) == 0 {
			return false
		}
		required = append(required, r.Index, r.Config)
		required = append(required, r.Layers...)
	}
	for _, d := range required {
		if d == (Digest{}) || !identical(material(s.Root, d), d) {
			return false
		}
	}
	return true
}

// A deterministic synthetic builder, never a command or registry client.
// Output is a digest of pinned inputs followed by optional sparse padding.
// Reconstruct in isolation and compare against an independent output digest.
func build(path string, recipe Recipe, size int64, mode os.FileMode) error {
	if size < sha256.Size {
		return errStorage
	}
	data, err := json.Marshal(recipe)
	if err != nil {
		return err
	}
	seed := sha256.Sum256(data)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err = f.Write(seed[:]); err != nil {
		return err
	}
	if err = f.Truncate(size); err != nil {
		return err
	}
	if err = f.Chmod(mode.Perm()); err != nil {
		return err
	}
	return f.Sync()
}

func output(path string) (Digest, error) {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() {
		return Digest{}, errStorage
	}
	h := sha256.New()
	if err = regular(h, path, "", st); err != nil {
		return Digest{}, err
	}
	return Digest(h.Sum(nil)), nil
}

func (s Store) trial(p RebuildProof, it item) bool {
	if !s.inputs(p) {
		return false
	}
	dir, err := os.MkdirTemp(s.Root, "trial-")
	if err != nil {
		return false
	}
	path := filepath.Join(dir, "result")
	if build(path, p.Recipe, it.Size, it.Mode) != nil {
		return false
	}
	got, err := output(path)
	return err == nil && got == p.Contents
}

// Evaluate every selected recipe and the host at the same instant, after
// expensive hashing and again at the journal publication boundary.
func (r *record) authorizedAt(now uint64) bool {
	if !r.Current.valid(now) {
		return false
	}
	for name, it := range r.Plan.Items {
		if it.Action == "rebuild" && r.Current.Rebuild.Files[name].Recipe.Until <= now {
			return false
		}
	}
	return true
}

func (s Store) checkInputs(r *record) error {
	for name, it := range r.Plan.Items {
		if it.Action == "rebuild" && !s.inputs(r.Current.Rebuild.Files[name]) {
			return ErrHeld
		}
	}
	return nil
}

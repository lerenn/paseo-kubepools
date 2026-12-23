package controller

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
)

type mountMapping struct {
	ClaimName string `json:"claimName"`
	SubPath   string `json:"subPath"`
	MountPath string `json:"mountPath"`
	Access    string `json:"access"`
}

type approvedMount struct {
	ID string `json:"id"`
	mountMapping
}

type availableMount struct {
	approvedMount
	Revision string `json:"revision"`
	Enabled  bool   `json:"enabled"`
}

type mountClient interface {
	GetConfigMap(context.Context, string) (*leadership.ConfigMap, error)
	UpdateConfigMap(context.Context, *leadership.ConfigMap, map[string]string) (*leadership.ConfigMap, error)
}

type mountSelections struct {
	mu       sync.Mutex
	client   mountClient
	name     string
	record   *leadership.ConfigMap
	selected map[string]map[string]string
}

func (s *mountSelections) reload(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.load(ctx)
}

func (s *mountSelections) load(ctx context.Context) error {
	if s.name == "" {
		s.selected = make(map[string]map[string]string)
		return nil
	}
	record, err := s.client.GetConfigMap(ctx, s.name)
	if err != nil {
		return err
	}
	decoded := make(map[string]map[string]string)
	if source := record.Data["selections.json"]; source != "" {
		if err := json.Unmarshal([]byte(source), &decoded); err != nil {
			return err
		}
		if decoded == nil {
			return errors.New("invalid mount selections record")
		}
	}
	s.record, s.selected = record, decoded
	return nil
}

func approvedMounts(values map[string]mountMapping) []approvedMount {
	approved := make([]approvedMount, 0, len(values))
	for id, mapping := range values {
		if mapping.Access == "" {
			mapping.Access = "ro"
		}
		approved = append(approved, approvedMount{ID: id, mountMapping: mapping})
	}
	slices.SortFunc(approved, func(a, b approvedMount) int { return strings.Compare(a.ID, b.ID) })
	return approved
}

func (s *mountSelections) available(principal, name string, approved []approvedMount) []availableMount {
	s.mu.Lock()
	defer s.mu.Unlock()
	selected := s.selected[revision([]string{principal, name})]
	result := make([]availableMount, 0, len(approved))
	for _, mount := range approved {
		rev := revision(mount)
		result = append(result, availableMount{approvedMount: mount, Revision: rev, Enabled: selected[mount.ID] == rev})
	}
	return result
}

func (s *mountSelections) effective(principal, name string, approved []approvedMount) []mountMapping {
	result := make([]mountMapping, 0, len(approved))
	for _, mount := range s.available(principal, name, approved) {
		if mount.Enabled {
			result = append(result, mount.mountMapping)
		}
	}
	return result
}

func (s *mountSelections) set(ctx context.Context, call Request, approved []approvedMount, editable bool, check func([]mountMapping) error) error {
	if !editable {
		return &Refusal{Status: 403, Message: "This credential cannot edit mounts for this pool."}
	}
	var id, rev string
	var enabled *bool
	if len(call.Body) > 3 || json.Unmarshal(call.Body["id"], &id) != nil ||
		json.Unmarshal(call.Body["enabled"], &enabled) != nil || enabled == nil {
		return &Refusal{Status: 400, Message: "Choose an approved optional mount."}
	}
	index := slices.IndexFunc(approved, func(mount approvedMount) bool { return mount.ID == id })
	if index < 0 {
		return &Refusal{Status: 400, Message: "Choose an approved optional mount."}
	}
	for key := range call.Body {
		if key != "id" && key != "enabled" && key != "revision" {
			return &Refusal{Status: 400, Message: "Choose an approved optional mount."}
		}
	}
	expected := revision(approved[index])
	if json.Unmarshal(call.Body["revision"], &rev) != nil || rev != expected {
		return &Refusal{Status: 409, Message: "The approved mount changed. Refresh mounts and try again."}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.record == nil || s.name == "" {
		return &Refusal{Status: 503, Message: "Mount settings storage is unavailable."}
	}
	key := revision([]string{call.Principal, call.Pool})
	if (s.selected[key][id] == rev) == *enabled {
		return nil
	}
	current := maps.Clone(s.selected[key])
	if current == nil {
		current = make(map[string]string)
	}
	if *enabled {
		current[id] = rev
	} else {
		delete(current, id)
	}
	var proposed []mountMapping
	for _, m := range approved {
		if current[m.ID] == revision(m) {
			proposed = append(proposed, m.mountMapping)
		}
	}
	if err := check(proposed); err != nil {
		return err
	}
	next := maps.Clone(s.selected)
	if len(current) == 0 {
		delete(next, key)
	} else {
		next[key] = current
	}
	updated, err := s.client.UpdateConfigMap(ctx, s.record, map[string]string{"selections.json": string(wireJSON(next))})
	if err != nil {
		_ = s.load(ctx)
		return &Refusal{Status: 503, Message: "Could not read or save pool mounts."}
	}
	s.record, s.selected = updated, next
	return nil
}

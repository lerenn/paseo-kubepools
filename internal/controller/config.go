package controller

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/podspec"
)

// Run starts the controller using the chart's config, credentials, Service and
// session volume. It drains streams and releases leadership when ctx ends.
func Run(ctx context.Context, logError func(error)) error {
	return runController(ctx, loadProfiles, logError)
}

func loadProfiles(raw map[string]json.RawMessage, owner leadership.Metadata, releaseRevision string) (map[string]controllerProfile, uint32, error) {
	decoded, err := podspec.DecodeProfiles(raw)
	if err != nil {
		return nil, 0, err
	}
	profiles := make(map[string]controllerProfile, len(decoded))
	var claim string
	var gid uint32
	for name, profile := range decoded {
		storage := profile.SessionPersistence
		if storage == nil || storage.Harnesses["claude"].ConfigDir == "" || storage.Harnesses["codex"].ConfigDir == "" {
			return nil, 0, errors.New("every backend profile requires durable Claude and Codex session storage")
		}
		if claim != "" && (claim != storage.ClaimName || gid != uint32(storage.GID)) {
			return nil, 0, errors.New("profiles on the same controller must share session storage and GID")
		}
		claim, gid = storage.ClaimName, uint32(storage.GID)
		idle := 120 * time.Minute
		if profile.IdleMinutes != nil {
			idle = time.Duration(*profile.IdleMinutes) * time.Minute
		}
		optional := make(map[string]mountMapping, len(profile.OptionalMounts))
		for id, mount := range profile.OptionalMounts {
			optional[id] = mountMapping{ClaimName: mount.ClaimName, MountPath: mount.MountPath, SubPath: mount.SubPath, Access: mount.Access}
		}
		required, err := profile.RequiredMounts()
		if err != nil {
			return nil, 0, err
		}
		profileRevision, settingsRevision := profile.Revisions()
		warmCount := profile.WarmPoolCount
		if profile.WarmPoolSizing != nil {
			warmCount = *profile.WarmPoolSizing.Max
		}
		profiles[name] = controllerProfile{
			info: profile.Info(name), requiredMounts: required,
			idle: idle, docker: profile.Privileged(), warmCount: warmCount, dynamicWarm: profile.WarmPoolSizing != nil, immediate: profile.ProfileChange == "immediate",
			settingsRevision: settingsRevision, profileRevision: profileRevision, mappings: storage.Mappings(), optional: approvedMounts(optional),
			build: func(podName, principal string, request map[string]json.RawMessage, optional []mountMapping) (podManifest, error) {
				selected := make([]podspec.Mount, 0, len(optional))
				for _, mount := range optional {
					selected = append(selected, podspec.Mount{ClaimName: mount.ClaimName, MountPath: mount.MountPath, SubPath: mount.SubPath, Access: mount.Access})
				}
				pod, err := podspec.Build(podName, principal, name, profile, request, podspec.Object{
					"apiVersion": "v1", "kind": "Service", "name": owner.Name, "uid": owner.UID,
				}, selected, releaseRevision)
				if err != nil {
					return podManifest{}, err
				}
				return podManifest{object: pod, name: pod.Metadata.Name, labels: pod.Metadata.Labels, annotations: pod.Metadata.Annotations}, nil
			},
		}
	}
	return profiles, gid, nil
}

// Preserve the profile's literal environment in the main container. Only
// names are used to filter conflicting entries from client start frames.
func literalKeys(raw json.RawMessage) []string {
	var profile struct {
		Container struct {
			Env []struct {
				Name  string
				Value *string
			}
		}
	}
	if json.Unmarshal(raw, &profile) != nil {
		return nil
	}
	var keys []string
	for _, entry := range profile.Container.Env {
		if entry.Value != nil && entry.Name != "" {
			keys = append(keys, entry.Name)
		}
	}
	return keys
}

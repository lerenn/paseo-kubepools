package controller

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/podspec"
)

// Run starts the controller using the chart's config, credentials, Service and
// session volume. It drains streams and releases leadership when ctx ends.
func Run(ctx context.Context, logError func(error)) error {
	return runController(ctx, loadPools, logError)
}

func loadPools(raw map[string]json.RawMessage, owner leadership.Metadata, releaseRevision string) (map[string]controllerPool, uint32, error) {
	decoded, err := podspec.DecodePools(raw)
	if err != nil {
		return nil, 0, err
	}
	pools := make(map[string]controllerPool, len(decoded))
	var claim string
	var gid uint32
	for name, pool := range decoded {
		storage := pool.SessionPersistence
		if storage == nil || storage.Harnesses["claude"].ConfigDir == "" || storage.Harnesses["codex"].ConfigDir == "" {
			return nil, 0, errors.New("every backend pool requires durable Claude and Codex session storage")
		}
		if claim != "" && (claim != storage.ClaimName || gid != uint32(storage.GID)) {
			return nil, 0, errors.New("pools on the same controller must share session storage and GID")
		}
		claim, gid = storage.ClaimName, uint32(storage.GID)
		idle := 120 * time.Minute
		if pool.IdleMinutes != nil {
			idle = time.Duration(*pool.IdleMinutes) * time.Minute
		}
		optional := make(map[string]mountMapping, len(pool.OptionalMounts))
		for id, mount := range pool.OptionalMounts {
			optional[id] = mountMapping{ClaimName: mount.ClaimName, MountPath: mount.MountPath, SubPath: mount.SubPath, Access: mount.Access}
		}
		required, err := pool.RequiredMounts()
		if err != nil {
			return nil, 0, err
		}
		executionRevision, settingsRevision := pool.Revisions()
		warmCount := pool.WarmPoolCount
		if pool.WarmPoolSizing != nil {
			warmCount = *pool.WarmPoolSizing.Max
		}
		pools[name] = controllerPool{
			info: pool.Info(name), requiredMounts: required,
			idle: idle, docker: pool.Privileged(), warmCount: warmCount, dynamicWarm: pool.WarmPoolSizing != nil, immediate: pool.PoolChange == "immediate",
			settingsRevision: settingsRevision, executionRevision: executionRevision, mappings: storage.Mappings(), optional: approvedMounts(optional),
			build: func(podName, principal string, request map[string]json.RawMessage, optional []mountMapping) (podManifest, error) {
				selected := make([]podspec.Mount, 0, len(optional))
				for _, mount := range optional {
					selected = append(selected, podspec.Mount{ClaimName: mount.ClaimName, MountPath: mount.MountPath, SubPath: mount.SubPath, Access: mount.Access})
				}
				pod, err := podspec.Build(podName, principal, name, pool, request, podspec.Object{
					"apiVersion": "v1", "kind": "Service", "name": owner.Name, "uid": owner.UID,
				}, selected, releaseRevision)
				if err != nil {
					return podManifest{}, err
				}
				return podManifest{object: pod, name: pod.Metadata.Name, labels: pod.Metadata.Labels, annotations: pod.Metadata.Annotations}, nil
			},
		}
	}
	return pools, gid, nil
}

// Preserve the pool's literal environment in the main container. Only
// names are used to filter conflicting entries from client start frames.
func literalKeys(raw json.RawMessage) []string {
	var pool struct {
		Container struct {
			Env []struct {
				Name  string
				Value *string
			}
		}
	}
	if json.Unmarshal(raw, &pool) != nil {
		return nil
	}
	var keys []string
	for _, entry := range pool.Container.Env {
		if entry.Value != nil && entry.Name != "" {
			keys = append(keys, entry.Name)
		}
	}
	return keys
}

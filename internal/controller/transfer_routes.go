package controller

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lerenn/paseo-kubepools/internal/gateway"
)

// RouteExport is private inventory, transported offline between the two
// storage identities. Only the selected backend's records leave the Gateway.
type RouteExport struct {
	Records map[string]gateway.Record
	Other   string
	Plan    string
}

func (p TransferPlan) routeTarget(export RouteExport) (map[string]gateway.Record, string, error) {
	if export.Plan != revision(p) || export.Records == nil || !tokenHash.MatchString(export.Other) {
		return nil, "", errors.New("wrong or incomplete Gateway export")
	}
	target := maps.Clone(export.Records)
	for key, r := range target {
		if !tokenHash.MatchString(key) || r.Backend != p.Backend || r.Origin != p.From.origin() && r.Origin != p.To.origin() {
			return nil, "", errors.New("unexpected route identity")
		}
		r.Origin = p.To.origin()
		target[key] = r
	}
	return target, revision(RouteExport{target, export.Other, export.Plan}), nil
}

// TransferRoutes runs only as the Gateway. Check all files before the first
// rename, including unrelated backends. Never chown or share a live route.
func (p TransferPlan) TransferRoutes(routes gateway.RouteStore, uid int, approve string) (RouteExport, error) {
	if os.Geteuid() != uid {
		return RouteExport{}, errors.New("run the route step as the Gateway storage user")
	}
	if err := p.check(); err != nil {
		return RouteExport{}, err
	}
	current, err := p.exportRoutes(routes, uid)
	if err != nil || approve == "" {
		return current, err
	}
	target, digest, err := p.routeTarget(current)
	if err != nil || digest != approve {
		return RouteExport{}, errors.New("route inventory changed")
	}
	for _, key := range slices.Sorted(maps.Keys(target)) {
		if current.Records[key] == target[key] {
			continue
		}
		if r, err := routes.Load(key); err != nil || r != current.Records[key] {
			return RouteExport{}, errors.New("route changed before write")
		}
		if err := routes.Save(key, target[key]); err != nil {
			return RouteExport{}, err
		}
	}
	got, err := p.exportRoutes(routes, uid)
	if err != nil || revision(got) != approve {
		return RouteExport{}, errors.New("Gateway route readback failed")
	}
	return got, nil
}

func (p TransferPlan) exportRoutes(routes gateway.RouteStore, uid int) (RouteExport, error) {
	entries, err := os.ReadDir(routes.Directory)
	if err != nil {
		return RouteExport{}, err
	}
	out := RouteExport{Records: map[string]gateway.Record{}, Plan: revision(p)}
	other := map[string]string{}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(routes.Directory, entry.Name())
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Sys().(*syscall.Stat_t).Uid != uint32(uid) {
			return RouteExport{}, errors.New("expected private Gateway-owned route files with mode 0600")
		}
		key := strings.TrimSuffix(entry.Name(), ".json")
		r, err := routes.Load(key)
		if err != nil {
			return RouteExport{}, err
		}
		if r.Backend != p.Backend {
			if r.Origin == p.From.origin() || r.Origin == p.To.origin() {
				return RouteExport{}, errors.New("ambiguous backend identity")
			}
			other[key] = revision(r)
			continue
		}
		out.Records[key] = r
	}
	out.Other = revision(other)
	// Re-sync even on retry after a successful rename and failed directory sync.
	if err := routes.Check(); err != nil {
		return RouteExport{}, err
	}
	return out, nil
}

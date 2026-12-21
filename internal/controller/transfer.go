package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/lerenn/paseo-kubepools/internal/gateway"
	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/podspec"
	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
	"github.com/lerenn/paseo-kubepools/internal/workspaceid"
)

// TransferPlan is an operator-reviewed, offline inventory. No cluster credentials
// are consumed. Both controllers and the Gateway must remain stopped throughout.
type TransferPlan struct {
	Namespace, Backend, SessionClaim, PodRevision string
	From, To                                      TransferEndpoint
	Claims                                        map[string]claimPin
	// Each list must be present, including when empty.
	ActiveWriters, ActiveLeases, Pods, Jobs []string
	// Actual claim inventory, including any unexpected temporary claims.
	Inventory  []leadership.VolumeClaim
	Selections map[string]map[string]string
	// Direct endpoints lack Gateway records. Supply every retained logical ID.
	Direct []struct{ Principal, Workspace string }
}

type TransferEndpoint struct {
	Name, UID, Origin string
	LegacyLabels      bool
	Pools             map[string]json.RawMessage
}

func (e TransferEndpoint) dns(namespace string) string { return e.Name + "." + namespace + ".svc" }
func (e TransferEndpoint) origin() string              { return strings.TrimSuffix(e.Origin, ":443") }

var dnsLabel = regexp.MustCompile("^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$")

func (p TransferPlan) check() error {
	for _, list := range [][]string{p.ActiveWriters, p.ActiveLeases, p.Pods, p.Jobs} {
		if list == nil || len(list) != 0 {
			return errors.New("need explicit empty writer, Lease holder, Pod and Job inventories")
		}
	}
	if !dnsLabel.MatchString(p.Namespace) || !dnsLabel.MatchString(p.Backend) || p.From.Name == p.To.Name || p.From.UID == p.To.UID || p.SessionClaim == "" || p.Claims[p.SessionClaim].UID == "" || len(p.From.Pools) == 0 || len(p.From.Pools) != len(p.To.Pools) || p.Selections == nil || p.PodRevision != "" && !tokenHash.MatchString(p.PodRevision) {
		return errors.New("incomplete or conflicting controller identity")
	}
	for _, e := range []TransferEndpoint{p.From, p.To} {
		if !dnsLabel.MatchString(e.Name) || e.UID == "" || e.origin() != "https://"+e.dns(p.Namespace) {
			return errors.New("expected exact Service UID and HTTPS service.namespace.svc origin")
		}
	}
	// Only this dual-prefix reader can enforce a destination receipt. Its
	// managed-by label is independent of the name prefix and Service name.
	if p.To.LegacyLabels {
		return errors.New("destination requires the current managed-by label")
	}
	// Compare ordered pool definitions before accepting either pair of revisions.
	// Only an exact HTTPS authority and the generated SSH ConfigMap may change.
	old, newDNS := p.From.dns(p.Namespace), p.To.dns(p.Namespace)
	host := regexp.MustCompile(`"https://` + regexp.QuoteMeta(old) + `([:/"])`)
	for id, src := range p.From.Pools {
		var a, b bytes.Buffer
		if json.Compact(&a, src) != nil || json.Compact(&b, p.To.Pools[id]) != nil {
			return errors.New("missing or invalid pool")
		}
		expected := host.ReplaceAllString(a.String(), `"https://`+newDNS+`$1`)
		gitName := func(e TransferEndpoint) string {
			suffix := "-workspace-git"
			if e.LegacyLabels {
				suffix = "-sandbox-git"
			}
			return strings.TrimSuffix(e.Name[:min(49, len(e.Name))], "-") + suffix
		}
		expected = strings.ReplaceAll(expected, `"gitConfigMap":"`+gitName(p.From)+`"`, `"gitConfigMap":"`+gitName(p.To)+`"`)
		if expected != b.String() {
			return fmt.Errorf("unrelated configuration drift in pool %s", id)
		}
		var pool struct{ SessionPersistence struct{ ClaimName string } }
		if json.Unmarshal(src, &pool) != nil || pool.SessionPersistence.ClaimName != p.SessionClaim {
			return errors.New("session claim mismatch")
		}
	}
	seen, uids, volumes := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, q := range p.Inventory {
		m := q.Metadata
		if m.Name == "" || seen[m.Name] || uids[m.UID] || volumes[q.Spec.VolumeName] || m.DeletionTimestamp != nil || len(m.Owners) != 0 || q.Status.Phase != "Bound" || m.UID == "" || q.Spec.VolumeName == "" || p.Claims[m.Name] != (claimPin{m.UID, q.Spec.VolumeName}) {
			return errors.New("claim ownership, UID or bound volume mismatch")
		}
		seen[m.Name], uids[m.UID], volumes[q.Spec.VolumeName] = true, true, true
	}
	if len(seen) != len(p.Claims) {
		return errors.New("incomplete claim inventory")
	}
	return nil
}

func (e TransferEndpoint) load(p TransferPlan) (*Controller, error) {
	pools, _, err := loadPools(e.Pools, leadership.Metadata{Name: e.Name, UID: e.UID}, p.PodRevision)
	if err != nil {
		return nil, err
	}
	c := &Controller{pools: pools}
	c.mounts.selected = p.Selections
	return c, nil
}

func (e TransferEndpoint) shape(c *Controller, r coldLaunch) (string, error) {
	pool, ok := c.pools[r.Pool]
	if !ok {
		return "", errParkingUnavailable
	}
	r.Shape = ""
	m, _, err := r.render(c, pool)
	if err != nil {
		return "", err
	}
	if err := r.verifyStorage(m); err != nil {
		return "", err
	}
	pod := m.object.(podspec.Pod)
	if e.LegacyLabels {
		pod.Metadata.Labels[managedLabel] = legacyManager
	}
	return revision(pod), nil
}

// Rebuild the complete claim set independently from each rendered Pod. A
// repeated mount of the same claim is one pin. No temporary claim may survive.
func (r coldLaunch) verifyStorage(m podManifest) error {
	spec, err := m.storage()
	if err != nil {
		return err
	}
	required := map[string]claimPin{}
	var temporary []string
	for _, raw := range spec.Volumes {
		v, err := classify(raw)
		if err != nil {
			return err
		}
		if v.Claim != "" {
			required[v.Claim] = r.Claims[v.Claim]
		}
		if v.Kind == "ephemeral" {
			temporary = append(temporary, r.Sandbox+"-"+v.Name)
		}
	}
	if !maps.Equal(required, r.Claims) || !slices.Equal(temporary, r.Temporary) {
		return errors.New("parked claims do not match rendered storage")
	}
	return nil
}

type TransferReport struct {
	Pools                      map[string][2][2]string
	Routes, Sessions, Journals int
	Digest, RouteDigest        string
	AwaitingRoutes             bool
}

type journalChange struct {
	seq int
	raw []byte
}

type transferState struct {
	TransferReport
	owner     sessionstorage.Owner
	pending   string
	committed bool
	journals  map[string]journalChange
}

// Transfer first validates the entire inventory. Never print workspace IDs,
// mount paths or pool configuration in a report. On a populated Gateway,
// interlock the sessions before the separate Gateway UID changes any routes.
func (p TransferPlan) Transfer(store *sessionstorage.Store, readRoutes func() (RouteExport, error), approve string) (TransferReport, error) {
	state, err := p.inspect(store, readRoutes)
	if err != nil || approve == "" {
		return state.TransferReport, err
	}
	if approve != state.Digest {
		return TransferReport{}, errors.New("reviewed inventory changed")
	}
	if !state.committed {
		if err := store.BeginTransfer(approve); err != nil {
			return TransferReport{}, err
		}
		state.pending = approve
		if state.AwaitingRoutes {
			return state.TransferReport, nil
		}
		for _, name := range slices.Sorted(maps.Keys(state.journals)) {
			item := state.journals[name]
			if err := store.AppendParking(name, item.seq, item.raw); err != nil {
				return TransferReport{}, err
			}
		}
		if err := store.CommitOwner(state.owner); err != nil {
			return TransferReport{}, err
		}
	}
	err = store.FinishTransfer(state.owner, state.pending, func() error {
		got, err := p.inspect(store, readRoutes)
		if err != nil {
			return err
		}
		if !got.committed || got.Digest != approve || got.pending != state.pending {
			return errors.New("destination readback failed")
		}
		return nil
	})
	return state.TransferReport, err
}

func (p TransferPlan) inspect(store *sessionstorage.Store, readRoutes func() (RouteExport, error)) (report transferState, err error) {
	if err = p.check(); err != nil {
		return
	}
	from, err := p.From.load(p)
	if err != nil {
		return
	}
	to, err := p.To.load(p)
	if err != nil {
		return
	}
	report.Pools = map[string][2][2]string{}
	for id, pool := range from.pools {
		next := to.pools[id]
		report.Pools[id] = [2][2]string{{pool.executionRevision, pool.settingsRevision}, {next.executionRevision, next.settingsRevision}}
	}
	keys, err := store.DrainedKeys()
	if err != nil {
		return
	}
	prior, err := store.Owner()
	if err != nil {
		return
	}
	pin := p.Claims[p.SessionClaim]
	owner := sessionstorage.Owner{Name: p.To.Name, UID: p.To.UID, Claim: p.SessionClaim, ClaimUID: pin.UID, Volume: pin.Volume, Keys: map[string]string{}}
	report.pending, err = store.PendingTransfer()
	if err != nil {
		return
	}
	report.committed = prior.Name == owner.Name && prior.UID == owner.UID
	if prior.Name != "" && (!report.committed && (prior.Name != p.From.Name || prior.UID != p.From.UID) || prior.Claim != owner.Claim || prior.ClaimUID != pin.UID || prior.Volume != pin.Volume) {
		return report, errors.New("source session ownership mismatch")
	}
	type binding struct{ principal, pool string }
	known := map[string]binding{}
	register := func(principal, id, pool string) error {
		if principal == "" || id == "" {
			return errors.New("missing logical workspace")
		}
		src := instanceName(p.From.Name, principal, id)
		dst := instanceName(p.To.Name, principal, id)
		if report.committed {
			src = prior.Keys[dst]
			if src == "" {
				return errors.New("missing destination workspace key")
			}
		} else if original := prior.Keys[src]; original != "" {
			src = original
		}
		if _, ok := known[src]; ok || owner.Keys[dst] != "" {
			return identityConflict()
		}
		known[src] = binding{principal, pool}
		owner.Keys[dst] = src
		return nil
	}
	for _, item := range p.Direct {
		if err = register(item.Principal, item.Workspace, ""); err != nil {
			return
		}
	}
	export, err := readRoutes()
	if err != nil {
		return report, err
	}
	target, digest, err := p.routeTarget(export)
	if err != nil {
		return report, err
	}
	report.RouteDigest = digest
	report.AwaitingRoutes = !maps.Equal(target, export.Records)
	for key, record := range export.Records {
		pool, ok := from.pools[record.Pool]
		if !ok || pool.docker != record.Privileged || record.Alias == "" ||
			report.committed && record.Origin != p.To.origin() ||
			!report.committed && report.pending == "" && record.Origin != p.From.origin() {
			return report, errors.New("route does not match the reviewed backend")
		}
		id := strings.TrimPrefix(gateway.WorkspacePath(key, record.Alias), "/v1/sandboxes/")
		if err = register(record.Principal, id, record.Pool); err != nil {
			return
		}
	}
	report.journals = map[string]journalChange{}
	evidence := map[string]string{}
	for name := range keys {
		key, _ := workspaceid.Pair(name)
		b, ok := known[key]
		if !ok {
			return report, errors.New("retained session has no unique route or direct ID")
		}
		inode, e := store.SessionInode(name, "")
		if e != nil {
			return report, e
		}
		evidence[name] = revision(inode)
		raw, seq, e := store.Parking(name)
		if e != nil {
			return report, e
		}
		if seq == 0 {
			continue
		}
		var r parkingRecord
		if json.Unmarshal(raw, &r) != nil || !bytes.Equal(raw, wireJSON(r)) || r.Launch.Sandbox != name || r.Launch.Principal != b.principal || b.pool != "" && r.Launch.Pool != b.pool || r.Launch.PodUID == "" || r.Launch.Session != inode || r.State != "parking" || len(r.History) == 0 || r.History[len(r.History)-1].Action != "park" || len(r.Launch.Claims) == 0 {
			return report, errParkingUnavailable
		}
		for claim, ref := range r.Launch.Claims {
			if ref != p.Claims[claim] || ref.UID == "" || ref.Volume == "" {
				return report, errors.New("parked claim identity mismatch")
			}
		}
		for _, claim := range r.Launch.Temporary {
			if _, present := p.Claims[claim]; present {
				return report, errParkingUnavailable
			}
		}
		before, e := p.From.shape(from, r.Launch)
		if e != nil {
			return report, e
		}
		after, e := p.To.shape(to, r.Launch)
		if e != nil {
			return report, e
		}
		if !report.committed && r.Launch.ServiceUID == p.From.UID && r.Launch.Shape == before {
			r.Launch.ServiceUID, r.Launch.Shape = p.To.UID, after
			report.journals[name] = journalChange{seq, wireJSON(r)}
		} else if (!report.committed && report.pending == "") || r.Launch.ServiceUID != p.To.UID || r.Launch.Shape != after {
			return report, errParkingUnavailable
		}
		history, e := store.ParkingDigest(name, seq, report.journals[name].raw)
		if e != nil {
			return report, e
		}
		evidence[name] = revision([]any{inode, history})
	}
	report.Routes, report.Sessions, report.Journals = len(target), len(keys), len(report.journals)
	report.Digest = revision([]any{p, owner, evidence, report.RouteDigest, report.Pools})
	owner.Digest = report.Digest
	report.owner = owner
	if report.pending != "" && report.pending != report.Digest {
		return report, errors.New("pending inventory changed")
	}
	if report.committed && (prior.Digest != report.Digest || !maps.Equal(prior.Keys, owner.Keys)) {
		return report, errors.New("destination receipt does not match the reviewed transfer")
	}
	return report, nil
}

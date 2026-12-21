package gateway

import (
	"encoding/json"
	"github.com/lerenn/paseo-kubepools/internal/workspaceid"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/lerenn/paseo-kubepools/internal/podspec"
)

var inventoryReservationID = regexp.MustCompile(`^[a-f0-9]{32}$`)

func (g *Gateway) listPods(w http.ResponseWriter, r *http.Request, principal Principal) error {
	// Resolve only caller-supplied workspace IDs under this credential's saved routes.
	type workspaceRoute struct {
		id, backendWorkspace string
		route                Route
	}
	workspaces := make(map[string][]workspaceRoute)
	if r.Method == http.MethodPost {
		input, err := requestJSON(w, r, 1024*1024)
		var ids []string
		if err != nil || json.Unmarshal(input["workspaceIds"], &ids) != nil || ids == nil {
			sendError(w, http.StatusBadRequest, "Invalid workspace IDs.")
			return nil
		}
		slices.Sort(ids)
		for _, id := range slices.Compact(ids) {
			if id == "" || len(utf16.Encode([]rune(id))) > 200 || strings.ContainsRune(id, 0) {
				sendError(w, http.StatusBadRequest, "Invalid workspace ID.")
				return nil
			}
			key := WorkspaceKey(principal.Name, id)
			record, err := g.store.Load(key)
			if err != nil {
				continue
			}
			route, ok := principal.Route(record.Alias)
			if ok && route.Record == record {
				workspaces[route.Backend] = append(workspaces[route.Backend], workspaceRoute{
					id, strings.TrimPrefix(WorkspacePath(key, route.Alias), "/v1/sandboxes/"), route,
				})
			}
		}
	}
	routes := make(map[string][]Route)
	for _, alias := range principal.aliases {
		route := principal.routes[alias]
		routes[route.Backend] = append(routes[route.Backend], route)
	}

	type inventory struct {
		backend  string
		pods     []jsonObject
		instance string
	}
	results := make(chan inventory, len(routes))
	for backend, allowed := range routes {
		go func() {
			status, body, err := g.backendJSON(r.Context(), allowed[0], http.MethodGet, "/v1/pods", nil)
			var pods []jsonObject
			if err == nil && status == http.StatusOK && json.Unmarshal(body["pods"], &pods) == nil {
				instance, _ := stringField(body, "instance")
				results <- inventory{backend, pods, instance}
				return
			}
			results <- inventory{backend: backend}
		}()
	}

	rows := make([]jsonObject, 0)
	unavailable := make([]string, 0)
	for range routes {
		result := <-results
		if result.pods == nil {
			unavailable = append(unavailable, result.backend)
			continue
		}
		slots := make(map[string]workspaceRoute)
		if result.instance != "" {
			for _, workspace := range workspaces[result.backend] {
				slot := podspec.WorkspaceName(workspace.route.Principal, workspace.backendWorkspace, result.instance)
				_, legacy := workspaceid.Pair(slot)
				slots[slot], slots[legacy] = workspace, workspace
			}
		}
		for _, pod := range result.pods {
			pool, _ := stringField(pod, "profile")
			privileged, valid := boolField(pod, "privileged")
			if !valid {
				continue
			}
			allowed := routes[result.backend]
			index := slices.IndexFunc(allowed, func(route Route) bool {
				return route.Pool == pool && route.Privileged == privileged
			})
			if index < 0 {
				continue
			}
			row := keep(pod, "name", "namespace", "warmPool", "state", "phase", "reason", "createdAt")
			if id, _ := stringField(pod, "reservationId"); inventoryReservationID.MatchString(id) {
				row["reservationId"] = quoted(id)
			}
			row["profile"] = quoted(allowed[index].Alias)
			row["controller"] = quoted(result.backend)
			slot, _ := stringField(pod, "workspaceSlot")
			warm, known := boolField(pod, "warmPool")
			if workspace, found := slots[slot]; found && known && !warm &&
				workspace.route.Pool == pool && workspace.route.Privileged == privileged {
				row["profile"] = quoted(workspace.route.Alias)
				row["workspaceId"] = quoted(workspace.id)
			}
			rows = append(rows, row)
		}
	}
	slices.Sort(unavailable)
	sendJSON(w, http.StatusOK, map[string]any{"pods": rows, "unavailable": unavailable})
	return nil
}

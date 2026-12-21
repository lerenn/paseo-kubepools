package podspec

import (
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
)

func pvcSource(claim, subPath string) string { return "PVC " + claim + ":/" + subPath }

func worktreePlaceholder(v Volume) string {
	if v.PathDepth == nil || *v.PathDepth < 2 {
		return "<worktree>"
	}
	if *v.PathDepth == 2 {
		if strings.HasSuffix(v.BasePath, "/.paseo/worktrees") {
			return "<project-hash>/<worktree>"
		}
		return "<project>/<worktree>"
	}
	parts := make([]string, *v.PathDepth)
	for i := 0; i < len(parts)-1; i++ {
		parts[i] = fmt.Sprintf("<dir-%d>", i+1)
	}
	parts[len(parts)-1] = "<worktree>"
	return strings.Join(parts, "/")
}

func repositoryPlaceholder(v Volume) string {
	levels := 1
	if v.PathDepth != nil {
		levels = max(1, *v.PathDepth-1)
	}
	named := []string{"<repository>", "<owner>", "<host>"}
	parts := make([]string, levels)
	for i := range parts {
		if i < len(named) {
			parts[levels-1-i] = named[i]
		} else {
			parts[levels-1-i] = fmt.Sprintf("<dir-%d>", levels-i)
		}
	}
	return strings.Join(parts, "/")
}

func mappingRow(label, name, source, destination, kind, instance, access, container string) Object {
	return Object{"label": label, "name": name, "source": source, "destination": destination,
		"access": access, "container": container, "mapping": true, "kind": kind, "group": "Workspace", "sandbox": instance}
}

// RequiredMounts describes the same approved Pod shape to both old and new
// Paseo clients. Use a placeholder workspace for fixed mounts and exclude its
// generated worktree mount, whose inventory entry uses the actual pool path.
func (p Pool) RequiredMounts() ([]Object, error) {
	worktree := p.Worktree
	containers := "main"
	if p.Privileged() {
		containers += ", docker"
	}
	rows := []Object{mappingRow("Worktree", "Paseo worktree", pvcSource(worktree.ClaimName, worktree.SubPath),
		worktree.BasePath, "worktree", worktree.BasePath+"/"+worktreePlaceholder(worktree), "rw", containers)}
	if repo := p.Repository; repo != nil {
		sourceSubPath := "…"
		if repo.SubPath != "" {
			sourceSubPath = repo.SubPath + "/…"
		}
		base := repo.BasePath + "/…"
		instance := repo.BasePath + "/" + repositoryPlaceholder(*repo)
		rows = append(rows, mappingRow("Source checkout", "Source code", pvcSource(repo.ClaimName, sourceSubPath), base, "source", instance, "ro", "main"))
		git := func(label, name, suffix, access string) Object {
			return mappingRow(label, name, pvcSource(repo.ClaimName, sourceSubPath+"/"+suffix), base+"/"+suffix, "repository", instance+"/"+suffix, access, "main")
		}
		rows = append(rows, git("Linked Git metadata", "Git metadata", ".git", "ro"),
			git("Git objects", "Git objects", ".git/objects", "rw"), git("Git refs", "Git refs", ".git/refs", "rw"),
			git("Workspace Git admin", "Workspace Git admin", ".git/worktrees/<worktree>", "rw"))
	}

	placeholder := p
	placeholder.Worktree.BasePath = "/inventory"
	placeholder.Worktree.PathDepth = nil
	// This fixture holds no data. Docker's source checkout requirement is only
	// checked on actual linked-worktree launches.
	request := map[string]json.RawMessage{"root": json.RawMessage(`"/inventory/workspace"`), "git": json.RawMessage(`{"layout":"none"}`)}
	if p.SSH != nil {
		request["ssh"] = json.RawMessage(`["config","id_KEY","id_KEY.pub","known_hosts"]`)
	}
	pod, err := Build("workspace-00000000000000000000000000000000", "inventory", "inventory", placeholder, request, Object{"name": "inventory"}, nil, "")
	if err != nil {
		return nil, err
	}
	volumes := make(map[string]Object)
	for _, volume := range objects(pod.Spec["volumes"]) {
		volumes[str(volume["name"])] = volume
	}
	allContainers := objects(pod.Spec["containers"])
	if i := slices.IndexFunc(allContainers, func(c Object) bool { return c["name"] == "docker" }); i >= 0 {
		docker := allContainers[i]
		allContainers = append(slices.Delete(allContainers, i, i+1), docker)
	}
	for _, c := range append(allContainers, objects(pod.Spec["initContainers"])...) {
		for _, mount := range objects(c["volumeMounts"]) {
			if mount["name"] != "worktree" {
				rows = append(rows, p.inventoryMount(c, mount, volumes[str(mount["name"])]))
			}
		}
	}
	for _, session := range p.SessionPersistence.Mappings() {
		group := harnessTitle(session.Harness)
		destination := session.ConfigDir + "/" + session.Directory
		name := "sessions"
		if session.Directory == "archived_sessions" {
			name = "archived sessions"
		}
		rows = append(rows, Object{
			"label": group + " " + strings.ReplaceAll(session.Directory, "_", " "), "name": group + " " + name,
			"source":      "Session storage:/<workspace>/" + session.Harness + "/" + session.Directory,
			"destination": destination, "access": "rw", "container": "main", "link": true,
			"kind": "session", "group": p.inventoryGroup(destination), "sandbox": destination,
		})
	}
	var merged []Object
	for _, row := range rows {
		index := slices.IndexFunc(merged, func(previous Object) bool {
			for _, key := range []string{"kind", "name", "sandbox", "access", "source"} {
				if previous[key] != row[key] {
					return false
				}
			}
			return true
		})
		if index < 0 {
			merged = append(merged, row)
			continue
		}
		merged[index]["container"] = str(merged[index]["container"]) + ", " + str(row["container"])
	}
	for _, row := range merged {
		for _, key := range []string{"name", "label", "source", "destination", "sandbox"} {
			row[key] = strings.ReplaceAll(str(row[key]), "id_KEY", "id_*")
		}
	}
	return merged, nil
}

func (p Pool) inventoryMount(container, mount, volume Object) Object {
	id := str(mount["name"])
	target := str(mount["mountPath"])
	claim := object(volume["persistentVolumeClaim"])
	if id == sessionstorage.Volume {
		return Object{"label": "Session storage", "name": "Session slot",
			"source": pvcSource(str(claim["claimName"]), "data/slots/<pod>"), "destination": target, "access": "rw",
			"container": container["name"], "kind": "slot", "group": "Internal", "sandbox": target}
	}
	subPath := str(mount["subPath"])
	expression := str(mount["subPathExpr"])
	if expression != "" {
		subPath = "expression " + expression
	}
	access, kind, source, name := "rw", "internal", "", id
	if yes(mount["readOnly"]) || yes(claim["readOnly"]) || volume["secret"] != nil ||
		volume["configMap"] != nil || volume["projected"] != nil || volume["downwardAPI"] != nil {
		access = "ro"
	}
	isHome := id == sharedHomeVolume && expression == ""
	switch {
	case claim != nil:
		source, kind = pvcSource(str(claim["claimName"]), subPath), "volume"
	case volume["secret"] != nil:
		source = "secret " + str(object(volume["secret"])["secretName"])
	case volume["configMap"] != nil:
		source = "configMap " + str(object(volume["configMap"])["name"])
	default:
		kindName := "Volume"
		for _, key := range slices.Sorted(maps.Keys(volume)) {
			if key != "name" {
				kindName = key
				break
			}
		}
		source = kindName + " " + id
	}
	if claim == nil && subPath != "" {
		source += ":/" + subPath
	}
	switch {
	case isHome:
		kind, name = "home", p.inventoryFileName(target)
	case id == "docker-state":
		file := path.Base(target)
		name = strings.ToUpper(file[:1]) + file[1:] + " data"
	case id == relayName:
		name = "MCP relay certificate"
	case id == "docker-socket":
		name = "Docker socket"
	case id == sshVolume:
		name = "SSH git settings"
	}
	group := p.inventoryGroup(target)
	if id == sshVolume {
		group = "SSH"
	} else if kind == "internal" {
		group = "Internal"
	}
	row := Object{"label": id, "name": name, "source": source, "destination": target, "container": container["name"],
		"access": access, "kind": kind, "group": group, "sandbox": target}
	if isHome {
		row["homePath"] = str(mount["subPath"])
	}
	return row
}

func harnessTitle(harness string) string {
	if harness == "claude" {
		return "Claude"
	}
	return "Codex"
}

func (p Pool) harnessFor(target string) (string, string) {
	if p.SessionPersistence == nil {
		return "", ""
	}
	for _, name := range []string{"claude", "codex"} {
		if h, ok := p.SessionPersistence.Harnesses[name]; ok &&
			(target == h.ConfigDir || strings.HasPrefix(target, h.ConfigDir+"/")) {
			return harnessTitle(name), h.ConfigDir
		}
	}
	return "", ""
}

func sshDirectory(target string) bool { return slices.Contains(strings.Split(target, "/"), ".ssh") }

func (p Pool) inventoryGroup(target string) string {
	if group, _ := p.harnessFor(target); group != "" {
		return group
	}
	if sshDirectory(target) {
		return "SSH"
	}
	return "Other"
}

func (p Pool) inventoryFileName(target string) string {
	file := path.Base(target)
	if sshDirectory(target) {
		switch {
		case file == "known_hosts":
			return "SSH known hosts"
		case file == "config":
			return "SSH config"
		case strings.HasPrefix(file, "id_"):
			name := strings.TrimSuffix(file, ".pub")
			if name != file {
				name += ", public"
			}
			return "SSH key (" + name + ")"
		default:
			return "SSH " + file
		}
	}
	group, directory := p.harnessFor(target)
	if group == "" {
		return file
	}
	switch relative := path.Base(directory) + strings.TrimPrefix(target, directory); {
	case slices.Contains(credentialFiles, relative):
		return group + " credentials"
	case relative == ".claude/settings.json" || relative == ".codex/config.toml":
		return group + " settings"
	default:
		return group + " " + file
	}
}

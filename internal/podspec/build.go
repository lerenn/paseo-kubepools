package podspec

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/sessionstorage"
)

const (
	ManagedBy     = "paseo-sandbox-controller"
	sshHome       = "/home/paseo/.ssh"
	sshVolume     = "sandbox-git"
	sshConfigPath = "/etc/paseo/gitconfig"
	relayCAPath   = "/mcp-trust"
	RelayCommand  = "/paseo-mcp-relay"
)

var (
	sshFile        = regexp.MustCompile(`^(id_[A-Za-z0-9_-]{1,64}(\.pub)?|known_hosts|config)$`)
	relayResources = Object{
		"requests": Object{"cpu": "10m", "memory": "32Mi"},
		"limits":   Object{"memory": "128Mi"},
	}
)

type Pod struct {
	APIVersion string  `json:"apiVersion"`
	Kind       string  `json:"kind"`
	Metadata   PodMeta `json:"metadata"`
	Spec       Object  `json:"spec"`
}

type PodMeta struct {
	Name            string            `json:"name"`
	Finalizers      []string          `json:"finalizers,omitempty"`
	Labels          map[string]string `json:"labels"`
	OwnerReferences []Object          `json:"ownerReferences"`
	Annotations     map[string]string `json:"annotations"`
}

type treeMount struct {
	name, destination, subPath string
}

func (m treeMount) below(suffix string) treeMount {
	return treeMount{m.name, m.destination + "/" + suffix, m.subPath + "/" + suffix}
}

func (m treeMount) object(readOnly bool) Object {
	obj := Object{"name": m.name, "mountPath": m.destination, "subPath": m.subPath}
	if readOnly {
		obj["readOnly"] = true
	}
	return obj
}

type buildVolumeSet struct {
	volumes []Object
	mounts  []Object
}

func (v *buildVolumeSet) empty(name string) {
	v.volumes = append(v.volumes, Object{"name": name, "emptyDir": Object{}})
}

func (v *buildVolumeSet) pvc(name, claim string) {
	v.volumes = append(v.volumes, Object{"name": name, "persistentVolumeClaim": Object{"claimName": claim}})
}

func (v *buildVolumeSet) gitRepository(base treeMount) {
	for _, path := range []string{"objects", "refs"} {
		v.mounts = append(v.mounts, base.below(path).object(false))
	}
	v.mounts = append(v.mounts, base.below("refs/replace").object(true))
}

// Build applies only the validated profile and the worktree-specific request.
// Its returned manifest does not alias arrays or maps the caller may later edit.
func Build(name, principal, profileName string, profile Profile, request map[string]json.RawMessage,
	owner Object, optional []Mount, releaseRevision string) (Pod, error) {
	var pod Pod
	var root, gitDir string
	if err := json.Unmarshal(request["root"], &root); err != nil {
		return pod, errors.New("launch requires a workspace root")
	}
	layout, err := ParseGitLayout(request["git"], request["gitDir"])
	if err != nil {
		return pod, err
	}
	if layout.Layout == "linked" {
		if err := json.Unmarshal(request["gitDir"], &gitDir); err != nil {
			return pod, err
		}
	}
	if len(request["ssh"]) > 0 && !json.Valid(request["ssh"]) {
		return pod, errors.New("invalid SSH file list")
	}
	sshFiles, err := ParseSSHFiles(request["ssh"])
	if err != nil {
		return pod, err
	}
	if profile.SSH == nil || !slices.ContainsFunc(sshFiles, func(file string) bool {
		return strings.HasPrefix(file, "id_") && !strings.HasSuffix(file, ".pub")
	}) {
		sshFiles = nil
	}

	worktreePath, err := profile.Worktree.subPath(root)
	if err != nil {
		return pod, err
	}
	worktree := treeMount{"worktree", root, worktreePath}
	var built buildVolumeSet
	built.pvc(worktree.name, profile.Worktree.ClaimName)
	built.mounts = append(built.mounts, worktree.object(false))
	switch layout.Layout {
	case "standalone":
		git := worktree.below(".git")
		built.mounts = append(built.mounts, git.object(true))
		built.gitRepository(git)
		built.empty("git-logs")
		built.mounts = append(built.mounts, Object{"name": "git-logs", "mountPath": git.destination + "/logs"})
	case "linked":
		if err := built.linked(profile, worktree, layout, gitDir, optional); err != nil {
			return pod, err
		}
	}

	if home := profile.SharedHome; home != nil {
		built.pvc(sharedHomeVolume, home.ClaimName)
		for _, mount := range home.Mounts {
			built.mounts = append(built.mounts, Object{
				"name": sharedHomeVolume, "mountPath": mount.MountPath, "subPath": mount.SubPath, "readOnly": mount.Access == "ro",
			})
		}
	}
	seenOptional := make(map[string]bool)
	for index, mount := range optional {
		mount.Access = access(mount.Access)
		if seenOptional[mount.MountPath] || !profile.approvedMount(mount) {
			return pod, errors.New("workspace requested an unapproved or duplicate optional mount")
		}
		seenOptional[mount.MountPath] = true
		name := "optional-" + strconv.Itoa(index)
		readOnly := mount.Access == "ro"
		built.volumes = append(built.volumes, Object{"name": name, "persistentVolumeClaim": Object{"claimName": mount.ClaimName, "readOnly": readOnly}})
		built.mounts = append(built.mounts, Object{"name": name, "mountPath": mount.MountPath, "subPath": mount.SubPath, "readOnly": readOnly})
	}
	if storage := profile.SessionPersistence; storage != nil {
		slot, err := sessionstorage.SlotSubPath(name)
		if err != nil {
			return pod, err
		}
		built.pvc(sessionstorage.Volume, storage.ClaimName)
		built.mounts = append(built.mounts, treeMount{sessionstorage.Volume, sessionstorage.Mount, slot}.object(false))
	}

	main := restricted(profile.Container)
	main["name"], main["image"], main["workingDir"] = "main", profile.Image, root
	main["command"] = []string{"sh", "-c", "while :; do sleep 3600 & wait $!; done"}
	main["volumeMounts"] = append(slices.Clone(objects(main["volumeMounts"])), built.mounts...)
	if layout.Layout != "none" {
		env, err := ComposeGitEnvironment(objects(main["env"]))
		if err != nil {
			return pod, err
		}
		main["env"] = env
	}
	if len(sshFiles) != 0 {
		built.ssh(profile.SSH, sshFiles, main)
	}

	containers := []Object{main}
	if profile.FirecrackerImage != "" {
		built.volumes = append(built.volumes, Object{"name": firecrackerName, "emptyDir": Object{"sizeLimit": "12Gi"}})
		mount := Object{"name": firecrackerName, "mountPath": firecrackerMount}
		main["volumeMounts"] = append(objects(main["volumeMounts"]), mount)
		if profile.FirecrackerJobCA != "" {
			built.volumes = append(built.volumes, firecrackerAuth(profile.FirecrackerJobCA))
			if str(owner["namespace"]) == "" {
				return pod, errors.New("Firecracker Jobs require the controller Service namespace")
			}
			configureFirecrackerClient(main, str(owner["name"]), str(owner["namespace"]))
		} else {
			main["env"] = append(objects(main["env"]), Object{
				"name": "E2E_FIRECRACKER_SOCKET", "value": firecrackerMount + "/control/supervisor.sock",
			})
			containers = append(containers, firecrackerSidecar(profile.FirecrackerImage, mount))
		}
	}
	for _, sidecar := range profile.Sidecars {
		containers = append(containers, restricted(sidecar))
	}
	if profile.Privileged() {
		containers = append(containers, built.docker(profile.Docker, worktree, main))
	}
	if profile.MCPRelay != nil {
		containers = append(containers, built.relay(profile.MCPRelay))
	}

	spec := cloneObject(profile.PodSpec)
	if _, exists := spec["terminationGracePeriodSeconds"]; !exists {
		spec["terminationGracePeriodSeconds"] = 5
	}
	spec["restartPolicy"], spec["automountServiceAccountToken"] = "Never", false
	spec["volumes"] = append(slices.Clone(objects(spec["volumes"])), built.volumes...)
	spec["containers"] = containers
	if profile.GoCacheStorageClass != "" {
		configureGoCache(spec, main, profile)
	}
	if spec["initContainers"] != nil {
		init := objects(spec["initContainers"])
		safe := make([]Object, len(init))
		for i, container := range init {
			safe[i] = restricted(container)
		}
		spec["initContainers"] = safe
	}

	profileRevision, settingsRevision := profile.Revisions()
	controllerOwner := cloneObject(owner)
	delete(controllerOwner, "namespace")
	meta := PodMeta{
		Name: name, OwnerReferences: []Object{controllerOwner},
		Labels: map[string]string{"app.kubernetes.io/managed-by": ManagedBy, "app.kubernetes.io/instance": str(owner["name"]), "paseo.dev/principal": principal},
		Annotations: map[string]string{
			"paseo.dev/profile": profileName, "paseo.dev/profile-revision": profileRevision, "paseo.dev/settings-revision": settingsRevision,
			"paseo.dev/worktree": root, "paseo.dev/repository": gitDir, "paseo.dev/git-layout": layout.Layout,
			"paseo.dev/git-admin": layout.AdminPath(), "paseo.dev/git-submodules": layout.SubmoduleAnnotation(),
			"paseo.dev/ssh-files": strings.Join(sshFiles, ","),
		},
	}
	if profile.SessionPersistence != nil {
		meta.Finalizers = []string{sessionstorage.Finalizer}
	}
	if releaseRevision != "" {
		meta.Annotations["paseo.dev/sandbox-pod-revision"] = releaseRevision
	}
	return Pod{APIVersion: "v1", Kind: "Pod", Metadata: meta, Spec: spec}, nil
}

func restricted(in Object) Object {
	container := cloneObject(in)
	security := cloneObject(object(container["securityContext"]))
	security["seccompProfile"] = Object{"type": "RuntimeDefault"}
	security["privileged"] = false
	security["allowPrivilegeEscalation"] = false
	security["capabilities"] = Object{"drop": []string{"ALL"}}
	container["securityContext"] = security
	return container
}

func access(mode string) string {
	if mode == "" {
		return "ro"
	}
	return mode
}

func (p Profile) approvedMount(chosen Mount) bool {
	for _, allowed := range p.OptionalMounts {
		if allowed.ClaimName == chosen.ClaimName && allowed.MountPath == chosen.MountPath &&
			allowed.SubPath == chosen.SubPath && access(allowed.Access) == chosen.Access {
			return true
		}
	}
	return false
}

func (v *buildVolumeSet) linked(profile Profile, worktree treeMount, layout GitLayout, gitDir string, optional []Mount) error {
	repository := profile.Repository
	if repository == nil || !strings.HasSuffix(gitDir, "/.git") || PathsOverlap(gitDir, worktree.destination) {
		return errors.New("linked worktree needs a separate repository volume ending in /.git")
	}
	subPath, err := repository.subPath(gitDir)
	if err != nil {
		return err
	}
	git := treeMount{"repository", gitDir, subPath}
	v.pvc(git.name, repository.ClaimName)
	source, sourceSub := strings.TrimSuffix(gitDir, "/.git"), strings.TrimSuffix(subPath, "/.git")
	if strings.HasSuffix(subPath, "/.git") && sourceSub != "" && !PathsOverlap(source, worktree.destination) &&
		safeSource(profile, optional, source, sourceSub) {
		v.mounts = append(v.mounts, treeMount{git.name, source, sourceSub}.object(true))
	} else if profile.Privileged() {
		return errors.New("source checkout overlaps mapped storage or is a whole volume; this Docker profile cannot launch it")
	}
	v.mounts = append(v.mounts, git.object(true))
	v.gitRepository(git)
	v.empty("git-logs")
	v.mounts = append(v.mounts, Object{"name": "git-logs", "mountPath": gitDir + "/logs"})
	v.empty("git-worktrees")
	v.mounts = append(v.mounts, Object{"name": "git-worktrees", "mountPath": gitDir + "/worktrees"})
	admin := git.below("worktrees/" + layout.Admin)
	admin.subPath = git.subPath + "/" + layout.AdminPath()
	v.mounts = append(v.mounts, admin.object(false), admin.below("commondir").object(true), admin.below("gitdir").object(true))
	v.empty("git-admin-logs")
	v.mounts = append(v.mounts, Object{"name": "git-admin-logs", "mountPath": admin.destination + "/logs"})
	const logs = "git-submodule-logs"
	if len(layout.Submodules) > 0 {
		v.empty(logs)
	}
	for index, module := range layout.Submodules {
		base := git.below("modules/" + module.Module)
		v.gitRepository(base)
		v.mounts = append(v.mounts, treeMount{logs, base.destination + "/logs", fmt.Sprintf("%d/logs", index)}.object(false))
		admin := base.below("worktrees/" + module.Admin)
		v.mounts = append(v.mounts, admin.object(false), admin.below("commondir").object(true), admin.below("gitdir").object(true),
			treeMount{logs, admin.destination + "/logs", fmt.Sprintf("%d/admin-logs", index)}.object(false))
	}
	v.mounts = append(v.mounts, worktree.below(".git").object(true))
	return nil
}

func safeSource(p Profile, optional []Mount, source, sourceSub string) bool {
	inside := func(parent, child string) bool { return parent == child || strings.HasPrefix(child, parent+"/") }
	exposes := func(claim, target, subPath string) bool {
		return (target != "" && inside(source, target)) ||
			(claim == p.Repository.ClaimName && (subPath == "" || inside(sourceSub, subPath)))
	}
	if exposes(p.Worktree.ClaimName, p.Worktree.BasePath, p.Worktree.SubPath) {
		return false
	}
	if p.SharedHome != nil {
		for _, m := range p.SharedHome.Mounts {
			if exposes(p.SharedHome.ClaimName, m.MountPath, m.SubPath) {
				return false
			}
		}
	}
	for _, m := range optional {
		if exposes(m.ClaimName, m.MountPath, m.SubPath) {
			return false
		}
	}
	return true
}

func ParseSSHFiles(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil || names == nil || len(names) > 16 {
		return nil, errors.New("invalid SSH file list")
	}
	seen := make(map[string]bool)
	for _, name := range names {
		if !sshFile.MatchString(name) || seen[name] {
			return nil, errors.New("invalid SSH file list")
		}
		seen[name] = true
	}
	slices.Sort(names)
	return names, nil
}

func (v *buildVolumeSet) ssh(settings *SSH, names []string, main Object) {
	mounts := objects(main["volumeMounts"])
	for _, name := range names {
		mounts = append(mounts, treeMount{sharedHomeVolume, sshHome + "/" + name, settings.Path + "/" + name}.object(true))
	}
	v.volumes = append(v.volumes, Object{"name": sshVolume, "configMap": Object{
		"name": settings.GitConfigMap, "items": []Object{{"key": "gitconfig", "path": "gitconfig"}},
	}})
	main["volumeMounts"] = append(mounts, treeMount{sshVolume, sshConfigPath, "gitconfig"}.object(true))
	setEnv(main, "GIT_CONFIG_SYSTEM", sshConfigPath)
}

func setEnv(container Object, name, value string) {
	var env []Object
	for _, entry := range objects(container["env"]) {
		if entry["name"] != name {
			env = append(env, entry)
		}
	}
	container["env"] = append(env, Object{"name": name, "value": value})
}

func (v *buildVolumeSet) docker(settings *Docker, worktree treeMount, main Object) Object {
	const socketName = "docker-socket"
	const stateName = "docker-state"
	const socketPath = "/run/paseo-docker"
	host := "unix://" + socketPath + "/docker.sock"
	args := []string{"dockerd", "--host=" + host, "--group=" + strconv.Itoa(settings.SocketGroup)}
	if settings.StorageDriver != "" {
		args = append(args, "--storage-driver="+settings.StorageDriver)
	}
	socket := Object{"name": socketName, "mountPath": socketPath}
	state := Object{}
	if settings.SizeLimit != "" {
		state["sizeLimit"] = settings.SizeLimit
	}
	v.empty(socketName)
	v.volumes = append(v.volumes, Object{"name": stateName, "emptyDir": state})
	main["volumeMounts"] = append(objects(main["volumeMounts"]), socket)
	setEnv(main, "DOCKER_HOST", host)
	container := Object{
		"name": "docker", "image": settings.Image, "command": []string{"dockerd-entrypoint.sh"}, "args": args,
		"securityContext": Object{"privileged": true, "runAsNonRoot": false, "runAsUser": 0},
		"volumeMounts": []Object{worktree.object(false), socket, treeMount{stateName, "/var/lib/docker", "docker"}.object(false),
			treeMount{stateName, "/var/lib/containerd", "containerd"}.object(false)},
		"readinessProbe": Object{
			"exec":          Object{"command": []string{"docker", "--host", host, "version", "--format", "{{.Server.Version}}"}},
			"periodSeconds": 5, "timeoutSeconds": 3,
		},
	}
	if settings.Resources != nil {
		container["resources"] = settings.Resources
	}
	return container
}

func (v *buildVolumeSet) relay(settings *Relay) Object {
	v.volumes = append(v.volumes, Object{"name": relayName, "secret": Object{
		"secretName": settings.CASecretName, "items": []Object{{"key": "ca.crt", "path": "ca.crt"}},
	}})
	return restricted(Object{
		"name": relayName, "image": settings.Image, "command": []string{RelayCommand},
		"env":             []Object{{"name": "MCP_RELAY_UPSTREAM", "value": settings.UpstreamURL}},
		"volumeMounts":    []Object{{"name": relayName, "mountPath": relayCAPath, "readOnly": true}},
		"securityContext": Object{"readOnlyRootFilesystem": true, "runAsNonRoot": true, "runAsUser": 1000},
		"readinessProbe":  Object{"exec": Object{"command": []string{RelayCommand, "--probe"}}, "periodSeconds": 5, "timeoutSeconds": 4},
		"resources":       relayResources,
	})
}

// UseDockerStateClaim changes the Docker data source while keeping the two
// DinD mounts and the pod-local socket unchanged. The Stack profile's 6 GiB
// request also covers disk-backed Docker data on the EmptyDir path. With a PVC
// the request only needs to cover node-local DinD scratch.
func UseDockerStateClaim(pod Pod, claim string) bool {
	for _, volume := range objects(pod.Spec["volumes"]) {
		if volume["name"] == "docker-state" && volume["emptyDir"] != nil {
			delete(volume, "emptyDir")
			volume["persistentVolumeClaim"] = Object{"claimName": claim}
			// A fresh claim needs initial group setup. A reattached Docker
			// filesystem must retain the modes and groups inside image layers.
			security := object(pod.Spec["securityContext"])
			if security["fsGroup"] != nil {
				security = cloneObject(security)
				security["fsGroupChangePolicy"] = "OnRootMismatch"
				pod.Spec["securityContext"] = security
			}
			for _, container := range objects(pod.Spec["containers"]) {
				if container["name"] != "docker" {
					continue
				}
				resources := object(container["resources"])
				requests := object(resources["requests"])
				if requests["ephemeral-storage"] == "6Gi" {
					// Profiles are reused by concurrent launches. Copy both
					// levels before applying the PVC-only request.
					resources = cloneObject(resources)
					requests = cloneObject(requests)
					requests["ephemeral-storage"] = "1Gi"
					resources["requests"] = requests
					container["resources"] = resources
				}
				break
			}
			return true
		}
	}
	return false
}

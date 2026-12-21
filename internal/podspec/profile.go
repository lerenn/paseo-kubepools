// Package podspec validates controller profiles and builds sandbox Pod manifests.
package podspec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/sessionstorage"
)

type Object = map[string]any

type Volume struct {
	ClaimName string `json:"claimName"`
	BasePath  string `json:"basePath"`
	SubPath   string `json:"subPath"`
	PathDepth *int   `json:"pathDepth"`
}

type Mount struct {
	ClaimName      string `json:"claimName"`
	MountPath      string `json:"mountPath"`
	SubPath        string `json:"subPath"`
	Access         string `json:"access"`
	AllowSensitive bool   `json:"allowSensitive"`
}

type SharedHome struct {
	ClaimName string  `json:"claimName"`
	Mounts    []Mount `json:"mounts"`
}

type Docker struct {
	Enabled       bool   `json:"enabled"`
	Image         string `json:"image"`
	SocketGroup   int    `json:"socketGroup"`
	SizeLimit     string `json:"sizeLimit"`
	StorageDriver string `json:"storageDriver"`
	Resources     Object `json:"resources"`
}

type Relay struct {
	Image        string `json:"image"`
	UpstreamURL  string `json:"upstreamURL"`
	CASecretName string `json:"caSecretName"`
}

type SSH struct {
	Path         string   `json:"path"`
	Hosts        []string `json:"hosts"`
	GitConfigMap string   `json:"gitConfigMap"`
}

type SessionHarness struct {
	ConfigDir string `json:"configDir"`
}

type Sessions struct {
	ClaimName string                    `json:"claimName"`
	GID       int                       `json:"gid"`
	Harnesses map[string]SessionHarness `json:"harnesses"`
}

func (s *Sessions) Mappings() []sessionstorage.Mapping {
	var result []sessionstorage.Mapping
	if s == nil {
		return result
	}
	for _, harness := range []string{"claude", "codex"} {
		mapping, ok := s.Harnesses[harness]
		if !ok {
			continue
		}
		dirs := []string{"projects"}
		if harness == "codex" {
			dirs = []string{"sessions", "archived_sessions"}
		}
		for _, dir := range dirs {
			result = append(result, sessionstorage.Mapping{Harness: harness, ConfigDir: mapping.ConfigDir, Directory: dir})
		}
	}
	return result
}

type WarmPoolSizing struct {
	Min *int `json:"min"`
	Max *int `json:"max"`
}

type Profile struct {
	Image                  string            `json:"image"`
	Label                  string            `json:"label"`
	Description            string            `json:"description"`
	AppendPrivilegedSuffix *bool             `json:"appendPrivilegedSuffix"`
	IdleMinutes            *int              `json:"idleMinutes"`
	WarmPoolCount          int               `json:"warmPoolCount"`
	WarmPoolSizing         *WarmPoolSizing   `json:"warmPoolSizing"`
	ProfileChange          string            `json:"profileChange"`
	Worktree               Volume            `json:"worktree"`
	Repository             *Volume           `json:"repository"`
	Container              Object            `json:"container"`
	Sidecars               []Object          `json:"sidecars"`
	PodSpec                Object            `json:"podSpec"`
	SharedHome             *SharedHome       `json:"sharedHome"`
	OptionalMounts         map[string]Mount  `json:"optionalMounts"`
	SessionPersistence     *Sessions         `json:"sessionPersistence"`
	FirecrackerImage       string            `json:"firecrackerImage"`
	GoCacheStorageClass    string            `json:"goCacheStorageClass,omitempty"`
	FirecrackerJobCA       string            `json:"firecrackerJobCA,omitempty"`
	JobSelector            map[string]string `json:"-"`
	FirecrackerResource    string            `json:"firecrackerResource,omitempty"`
	Docker                 *Docker           `json:"docker"`
	MCPRelay               *Relay            `json:"mcpRelay"`
	SSH                    *SSH              `json:"ssh"`
	profileRevision        string
	settingsRevision       string
}

const (
	sharedHomeVolume = "shared-home"
	relayName        = "mcp-relay"
	home             = "/home/paseo"
)

var (
	digestImage    = regexp.MustCompile(`^[^@[:space:]]+@sha256:[0-9a-f]{64}$`)
	identifier     = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	controlChar    = regexp.MustCompile(`[\x00-\x1f\x7f-\x9f]`)
	optionalPath   = regexp.MustCompile(`^[\w.-]+(?:/[\w.-]+)*$`)
	optionalTarget = regexp.MustCompile(`^[\w./-]+$`)
	sensitivePath  = regexp.MustCompile(`(?i)(?:^|/)(?:\.[^/]+|[^/]*(?:auth|credential|secret|token|password|kubeconfig|id_rsa|id_ed25519|private[-_]?key)[^/]*|[^/]+\.(?:pem|key|p12|pfx|kdbx))(?:/|$)`)
	sshHostPart    = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	sshOwnerPart   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,99}$`)
	sshConfigMap   = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,251}[a-z0-9])?$`)
	relayUpstream  = regexp.MustCompile(`^https://[A-Za-z0-9.-]+(?::[0-9]{1,5})?/mcp/agents$`)
)

func AbsolutePath(value string) bool {
	return strings.HasPrefix(value, "/") && !strings.HasSuffix(value, "/") &&
		len(utf16.Encode([]rune(value))) <= 4096 && !strings.ContainsRune(value, 0) && path.Clean(value) == value
}

func relativePath(value string) bool {
	if len(utf16.Encode([]rune(value))) > 4096 || strings.ContainsRune(value, 0) {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func PathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func (v Volume) subPath(target string) (string, error) {
	if !AbsolutePath(target) || !strings.HasPrefix(target, v.BasePath+"/") {
		return "", errors.New("workspace path must be inside its configured volume base path")
	}
	rel := strings.TrimPrefix(target, v.BasePath+"/")
	if v.PathDepth != nil && len(strings.Split(rel, "/")) != *v.PathDepth {
		return "", errors.New("workspace path must have the configured depth below its volume base path")
	}
	return path.Join(v.SubPath, rel), nil
}

func (v Volume) validate() error {
	if !identifier.MatchString(v.ClaimName) || !AbsolutePath(v.BasePath) ||
		(v.SubPath != "" && !relativePath(v.SubPath)) || (v.PathDepth != nil && *v.PathDepth < 1) {
		return errors.New("volume needs a claim, normalized base path, relative subPath and positive path depth")
	}
	return nil
}

func object(value any) Object {
	result, _ := value.(map[string]any)
	return result
}

func objects(value any) []Object {
	switch items := value.(type) {
	case []Object:
		return items
	case []any:
		result := make([]Object, 0, len(items))
		for _, item := range items {
			result = append(result, object(item))
		}
		return result
	}
	return nil
}

func str(value any) string { s, _ := value.(string); return s }
func yes(value any) bool   { b, _ := value.(bool); return b }

func containerList(p Profile) []Object {
	out := append([]Object{p.Container}, p.Sidecars...)
	return append(out, objects(p.PodSpec["initContainers"])...)
}

func hasVolume(container Object, name string) bool {
	for _, key := range []string{"volumeMounts", "volumeDevices"} {
		for _, mount := range objects(container[key]) {
			if mount["name"] == name {
				return true
			}
		}
	}
	return false
}

func decoded(input json.RawMessage, target any) error {
	d := json.NewDecoder(bytes.NewReader(input))
	d.UseNumber()
	return d.Decode(target)
}

func strict(input json.RawMessage, target any) error {
	d := json.NewDecoder(bytes.NewReader(input))
	d.DisallowUnknownFields()
	return d.Decode(target)
}

func DecodeProfiles(raw map[string]json.RawMessage) (map[string]Profile, error) {
	if len(raw) == 0 {
		return nil, errors.New("configure at least one shared-worktree profile")
	}
	profiles := make(map[string]Profile, len(raw))
	sessionClaims := make(map[string]bool)
	for id, input := range raw {
		profile, err := DecodeProfile(id, input)
		if err != nil {
			return nil, fmt.Errorf("profile %q: %w", id, err)
		}
		profiles[id] = profile
		if storage := profile.SessionPersistence; storage != nil {
			sessionClaims[storage.ClaimName] = true
		}
	}
	var uid int
	for _, p := range profiles {
		claims := []string{p.Worktree.ClaimName}
		if p.Repository != nil {
			claims = append(claims, p.Repository.ClaimName)
		}
		if p.SharedHome != nil {
			claims = append(claims, p.SharedHome.ClaimName)
		}
		for _, m := range p.OptionalMounts {
			claims = append(claims, m.ClaimName)
		}
		for _, v := range objects(p.PodSpec["volumes"]) {
			claims = append(claims, str(object(v["persistentVolumeClaim"])["claimName"]))
		}
		for _, claim := range claims {
			if sessionClaims[claim] {
				return nil, errors.New("a session PVC cannot also be used for other sandbox mounts")
			}
		}
		if p.SessionPersistence != nil {
			current := p.sandboxID("runAsUser")
			if uid != 0 && current != uid {
				return nil, errors.New("profiles that share session storage require the same sandbox UID")
			}
			uid = current
		}
	}
	return profiles, nil
}

func DecodeProfile(id string, input json.RawMessage) (Profile, error) {
	var p Profile
	var fields map[string]json.RawMessage
	if err := decoded(input, &p); err != nil {
		return p, err
	}
	if err := json.Unmarshal(input, &fields); err != nil {
		return p, err
	}
	for _, key := range []string{"label", "description", "idleMinutes", "appendPrivilegedSuffix", "profileChange",
		"warmPoolCount", "warmPoolSizing", "sharedHome", "ssh", "optionalMounts", "sessionPersistence", "mcpRelay"} {
		if bytes.Equal(fields[key], []byte("null")) {
			return p, fmt.Errorf("profile %s cannot be null", key)
		}
	}
	if _, exists := fields["trustedSharedProjects"]; exists {
		return p, errors.New("trustedSharedProjects was removed; warm pods mount one prepared checkout")
	}
	if !identifier.MatchString(id) || strings.TrimSpace(p.Image) == "" {
		return p, errors.New("each sandbox profile requires a valid name and image")
	}
	if _, exists := fields["label"]; exists && (strings.TrimSpace(p.Label) == "" || len(utf16.Encode([]rune(p.Label))) > 80) {
		return p, errors.New("profile label must contain 1 to 80 characters")
	}
	if _, exists := fields["description"]; exists && (strings.TrimSpace(p.Description) == "" || len(utf16.Encode([]rune(p.Description))) > 200 || controlChar.MatchString(p.Description)) {
		return p, errors.New("profile description must be one line of 1 to 200 characters")
	}
	if _, exists := fields["profileChange"]; exists && !slices.Contains([]string{"graceful", "immediate"}, p.ProfileChange) {
		return p, errors.New("profileChange must be graceful or immediate")
	}
	if (p.IdleMinutes != nil && *p.IdleMinutes < 0) || p.WarmPoolCount < 0 || p.WarmPoolCount > 64 {
		return p, errors.New("idleMinutes and warmPoolCount must be within their supported ranges")
	}
	if sizing := p.WarmPoolSizing; sizing != nil {
		if strict(fields["warmPoolSizing"], sizing) != nil || id != "standard" || sizing.Min == nil || sizing.Max == nil ||
			*sizing.Min < 1 || *sizing.Min > *sizing.Max || *sizing.Max > 64 {
			return p, errors.New("warmPoolSizing requires the standard profile and integer bounds 1 <= min <= max <= 64")
		}
	}

	if p.Docker != nil {
		var docker map[string]json.RawMessage
		if err := json.Unmarshal(fields["docker"], &docker); err != nil {
			return p, err
		}
		if enabled := string(docker["enabled"]); enabled != "true" && enabled != "false" {
			return p, errors.New("Docker sidecar requires explicit enablement")
		}
		if p.Docker.SocketGroup < 0 || (p.Docker.Enabled && (id == "standard" || strings.TrimSpace(p.Docker.Image) == "")) {
			return p, errors.New("enable Docker in a separate profile with an image and a non-negative socket group")
		}
	}
	if id == "docker" && !p.Privileged() {
		return p, errors.New("enable Docker for the docker profile")
	}
	if p.GoCacheStorageClass != "" && (!sshConfigMap.MatchString(p.GoCacheStorageClass) || len(objects(p.PodSpec["initContainers"])) != 0) {
		return p, errors.New("goCacheStorageClass requires a valid storage class and no custom init containers")
	}
	if p.FirecrackerJobCA != "" && (p.FirecrackerImage == "" || !sshConfigMap.MatchString(p.FirecrackerJobCA)) {
		return p, errors.New("Firecracker Jobs require a Firecracker image and CA ConfigMap")
	}
	if p.FirecrackerImage != "" {
		if !p.Privileged() || !digestImage.MatchString(p.FirecrackerImage) {
			return p, errors.New("Firecracker requires a Docker-enabled profile and a digest-pinned image")
		}
		if p.FirecrackerResource == "" {
			p.FirecrackerResource = defaultFirecrackerResource
		}
		if len(strings.TrimSuffix(p.FirecrackerResource, "/firecracker")) > 253 ||
			!firecrackerResourceName.MatchString(p.FirecrackerResource) {
			return p, errors.New("Firecracker resource must be a DNS subdomain followed by /firecracker")
		}
		for _, c := range containerList(p) {
			if c["name"] == firecrackerName || hasVolume(c, firecrackerName) || hasVolume(c, firecrackerAuthName) {
				return p, errors.New("Firecracker container and mounts are controller-managed")
			}
			for _, m := range objects(c["volumeMounts"]) {
				if PathsOverlap(str(m["mountPath"]), firecrackerMount) || PathsOverlap(str(m["mountPath"]), firecrackerAuthMount) {
					return p, errors.New("mount overlaps Firecracker state")
				}
			}
		}
		for _, volume := range objects(p.PodSpec["volumes"]) {
			if volume["name"] == firecrackerName || volume["name"] == firecrackerAuthName {
				return p, errors.New("Firecracker volume is controller-managed")
			}
		}
	}
	if err := p.Worktree.validate(); err != nil {
		return p, err
	}
	if p.Repository != nil {
		if err := p.Repository.validate(); err != nil {
			return p, err
		}
	}
	if err := p.validateContainers(); err != nil {
		return p, err
	}
	if p.SharedHome != nil {
		for _, mount := range p.SharedHome.Mounts {
			if mount.ClaimName != "" || mount.AllowSensitive {
				return p, errors.New("invalid shared home mount fields")
			}
		}
		var shared struct {
			Mounts []json.RawMessage `json:"mounts"`
		}
		if err := json.Unmarshal(fields["sharedHome"], &shared); err != nil {
			return p, err
		}
		for _, mount := range shared.Mounts {
			var shape struct {
				MountPath string `json:"mountPath"`
				SubPath   string `json:"subPath"`
				Access    string `json:"access"`
			}
			if err := strict(mount, &shape); err != nil {
				return p, err
			}
		}
		if err := p.validateSharedHome(); err != nil {
			return p, err
		}
	}
	if p.SSH != nil {
		if err := strict(fields["ssh"], &SSH{}); err != nil {
			return p, err
		}
		if err := p.validateSSH(); err != nil {
			return p, err
		}
	}
	if _, err := ComposeGitEnvironment(objects(p.Container["env"])); err != nil {
		return p, err
	}
	if p.OptionalMounts != nil {
		var options map[string]json.RawMessage
		if err := json.Unmarshal(fields["optionalMounts"], &options); err != nil {
			return p, err
		}
		for name, option := range options {
			if bytes.Equal(option, []byte("null")) {
				return p, errors.New("optional mount cannot be null")
			}
			if err := strict(option, &Mount{}); err != nil {
				return p, err
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(option, &fields); err != nil {
				return p, err
			}
			if _, set := fields["access"]; set {
				if mode := p.OptionalMounts[name].Access; mode != "ro" && mode != "rw" {
					return p, errors.New("optional mount access must be ro or rw")
				}
			}
			if sensitive, set := fields["allowSensitive"]; set && string(sensitive) != "true" && string(sensitive) != "false" {
				return p, errors.New("optional mount allowSensitive must be a boolean")
			}
		}
		if err := p.validateOptionalMounts(); err != nil {
			return p, err
		}
	}
	if p.SessionPersistence != nil {
		var session struct {
			Harnesses map[string]json.RawMessage `json:"harnesses"`
		}
		if err := json.Unmarshal(fields["sessionPersistence"], &session); err != nil {
			return p, err
		}
		for _, mapping := range session.Harnesses {
			if err := strict(mapping, &SessionHarness{}); err != nil {
				return p, err
			}
		}
		if err := p.validateSession(); err != nil {
			return p, err
		}
	}
	var err error
	p.profileRevision, p.settingsRevision, err = profileRevisions(input)
	return p, err
}

func (p Profile) Privileged() bool            { return p.Docker != nil && p.Docker.Enabled }
func (p Profile) Revisions() (string, string) { return p.profileRevision, p.settingsRevision }

func (p Profile) validateContainers() error {
	pod := p.PodSpec
	if yes(pod["hostNetwork"]) || yes(pod["hostPID"]) || yes(pod["hostIPC"]) {
		return errors.New("sandbox profiles cannot use host namespaces")
	}
	for _, volume := range objects(pod["volumes"]) {
		if volume["hostPath"] != nil {
			return errors.New("sandbox profiles cannot use hostPath volumes")
		}
		if volume["name"] == relayName {
			return errors.New("relay requires a dedicated volume")
		}
	}
	if p.MCPRelay == nil || !identifier.MatchString(p.MCPRelay.CASecretName) ||
		p.MCPRelay.Image == "" || yes(pod["shareProcessNamespace"]) {
		return errors.New("configure a dedicated isolated MCP relay with an image and CA Secret")
	}
	upstream, err := url.Parse(p.MCPRelay.UpstreamURL)
	if err != nil || !relayUpstream.MatchString(p.MCPRelay.UpstreamURL) {
		return errors.New("MCP relay requires an HTTPS /mcp/agents upstream")
	}
	if port := upstream.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return errors.New("invalid MCP relay upstream port")
		}
	}
	for _, c := range containerList(p) {
		security := object(c["securityContext"])
		add, _ := object(security["capabilities"])["add"].([]any)
		if yes(security["privileged"]) || yes(security["allowPrivilegeEscalation"]) || len(add) > 0 {
			return errors.New("only the controller-managed Docker sidecar may be elevated")
		}
		if c["name"] == relayName || hasVolume(c, relayName) {
			return errors.New("the isolated MCP relay must not share its container or CA volume")
		}
	}
	return nil
}

var credentialFiles = []string{".claude/.credentials.json", ".codex/auth.json", ".codex/.credentials.json"}
var mirroredFiles = []string{
	".paseo-sandbox/credentials/.claude/.credentials.json", ".paseo-sandbox/credentials/.claude/settings.json",
	".paseo-sandbox/credentials/.codex/auth.json", ".paseo-sandbox/credentials/.codex/config.toml",
	".paseo-sandbox/credentials/.codex/.credentials.json",
}

func (p Profile) validateSharedHome() error {
	h := p.SharedHome
	if !identifier.MatchString(h.ClaimName) || len(h.Mounts) == 0 || len(h.Mounts) > 32 ||
		p.Worktree.PathDepth == nil || yes(p.PodSpec["shareProcessNamespace"]) {
		return errors.New("shared home requires a claim, 1 to 32 mounts, worktree depth and isolated process namespaces")
	}
	for _, v := range objects(p.PodSpec["volumes"]) {
		if v["name"] == sharedHomeVolume || object(v["persistentVolumeClaim"])["claimName"] == h.ClaimName {
			return errors.New("shared home requires the controller-managed volume")
		}
	}
	for _, c := range containerList(p) {
		if hasVolume(c, sharedHomeVolume) {
			return errors.New("shared-home mounts belong to the controller-managed main container")
		}
	}
	var sources, targets []string
	for _, mount := range objects(p.Container["volumeMounts"]) {
		targets = append(targets, str(mount["mountPath"]))
	}
	for _, mount := range h.Mounts {
		if !relativePath(mount.SubPath) || !AbsolutePath(mount.MountPath) || !strings.HasPrefix(mount.MountPath, home+"/") ||
			(mount.Access != "ro" && mount.Access != "rw") || PathsOverlap(mount.SubPath, ".paseo") ||
			PathsOverlap(mount.MountPath, home+"/.paseo") || mount.SubPath == ".claude" || mount.SubPath == ".codex" ||
			mount.MountPath == home+"/.claude" || mount.MountPath == home+"/.codex" {
			return errors.New("shared home requires safe explicit paths outside daemon state")
		}
		if overlapsAny(mount.SubPath, credentialFiles) ||
			(PathsOverlap(mount.SubPath, ".paseo-sandbox") && !(mount.Access == "ro" && slices.Contains(mirroredFiles, mount.SubPath))) {
			return errors.New("only the read-only mirror may expose provider credentials")
		}
		if overlapsAny(mount.SubPath, sources) || overlapsAny(mount.MountPath, targets) {
			return errors.New("shared-home mount sources and targets must be disjoint")
		}
		sources, targets = append(sources, mount.SubPath), append(targets, mount.MountPath)
		for _, v := range []*Volume{&p.Worktree, p.Repository} {
			if v != nil && (PathsOverlap(v.BasePath, mount.MountPath) ||
				(v.ClaimName == h.ClaimName && (v.SubPath == "" || PathsOverlap(v.SubPath, mount.SubPath)))) {
				return errors.New("shared-home mounts must be separate from worktree and repository mappings")
			}
		}
	}
	return nil
}

func overlapsAny(value string, choices []string) bool {
	return slices.ContainsFunc(choices, func(other string) bool { return PathsOverlap(value, other) })
}

func (p Profile) validateSSH() error {
	s, h := p.SSH, p.SharedHome
	if h == nil || !relativePath(s.Path) || len(s.Hosts) == 0 || len(s.Hosts) > 16 || !sshConfigMap.MatchString(s.GitConfigMap) {
		return errors.New("SSH requires a shared home, an explicit subpath, hosts and the generated Git config")
	}
	for _, scope := range s.Hosts {
		parts := strings.Split(scope, "/")
		if len(scope) > 300 || len(parts[0]) > 253 ||
			!allMatch(strings.Split(parts[0], "."), sshHostPart) || !allMatch(parts[1:], sshOwnerPart) {
			return errors.New("invalid SSH host or host/owner scope")
		}
	}
	sources := []string{".paseo", ".paseo-sandbox", ".claude", ".codex"}
	var targets []string
	for _, mount := range h.Mounts {
		sources = append(sources, mount.SubPath)
		targets = append(targets, mount.MountPath)
	}
	for _, m := range objects(p.Container["volumeMounts"]) {
		targets = append(targets, str(m["mountPath"]))
	}
	for _, v := range []*Volume{&p.Worktree, p.Repository} {
		if v != nil && v.ClaimName == h.ClaimName {
			sources = append(sources, v.SubPath)
		}
	}
	if slices.Contains(sources, "") || overlapsAny(s.Path, sources) || overlapsAny(sshHome, targets) || overlapsAny(sshConfigPath, targets) {
		return errors.New("SSH sources and destinations must be separate from other mappings")
	}
	return nil
}

func allMatch(items []string, expression *regexp.Regexp) bool {
	return !slices.ContainsFunc(items, func(s string) bool { return !expression.MatchString(s) })
}

func (p Profile) validateOptionalMounts() error {
	if p.Privileged() || len(p.OptionalMounts) > 32 {
		return errors.New("optional mounts require a non-Docker profile and at most 32 entries")
	}
	claims := []string{p.Worktree.ClaimName}
	targets := []string{p.Worktree.BasePath}
	if r := p.Repository; r != nil {
		claims, targets = append(claims, r.ClaimName), append(targets, r.BasePath)
	}
	if h := p.SharedHome; h != nil {
		claims = append(claims, h.ClaimName)
		for _, m := range h.Mounts {
			targets = append(targets, m.MountPath)
		}
	}
	if s := p.SessionPersistence; s != nil {
		claims, targets = append(claims, s.ClaimName), append(targets, sessionstorage.Mount)
		for _, m := range s.Mappings() {
			targets = append(targets, m.ConfigDir+"/"+m.Directory)
		}
	}
	for _, m := range objects(p.Container["volumeMounts"]) {
		targets = append(targets, str(m["mountPath"]))
	}
	for _, v := range objects(p.PodSpec["volumes"]) {
		if strings.HasPrefix(str(v["name"]), "optional-") {
			return errors.New("optional- volume name prefix is reserved")
		}
		claims = append(claims, str(object(v["persistentVolumeClaim"])["claimName"]))
	}
	var seen []Mount
	for name, m := range p.OptionalMounts {
		if !identifier.MatchString(name) || !identifier.MatchString(m.ClaimName) || !relativePath(m.SubPath) ||
			!optionalPath.MatchString(m.SubPath) || len(m.SubPath) > 1024 || !AbsolutePath(m.MountPath) ||
			!strings.HasPrefix(m.MountPath, home+"/mounts/") || !optionalTarget.MatchString(m.MountPath) ||
			(m.Access != "" && m.Access != "ro" && m.Access != "rw") ||
			(!m.AllowSensitive && (sensitivePath.MatchString(m.SubPath) || sensitivePath.MatchString(m.MountPath))) {
			return errors.New("optional mount must use approved literal paths below /home/paseo/mounts")
		}
		if slices.Contains(claims, m.ClaimName) || slices.Contains(targets, "/") || overlapsAny(m.MountPath, targets) {
			return errors.New("optional mounts must use dedicated PVCs and disjoint destinations")
		}
		for _, previous := range seen {
			if PathsOverlap(m.MountPath, previous.MountPath) || (m.ClaimName == previous.ClaimName && PathsOverlap(m.SubPath, previous.SubPath)) {
				return errors.New("optional mounts must use disjoint sources and destinations")
			}
		}
		seen = append(seen, m)
	}
	return nil
}

func (p Profile) sandboxID(key string) int {
	value := object(p.Container["securityContext"])[key]
	if value == nil {
		value = object(p.PodSpec["securityContext"])[key]
	}
	number, _ := value.(json.Number)
	n, err := number.Float64()
	if err != nil || n < 0 || n > 1<<53-1 || math.Trunc(n) != n {
		return 0
	}
	return int(n)
}

func (p Profile) validateSession() error {
	s := p.SessionPersistence
	if !identifier.MatchString(s.ClaimName) || s.GID < 1 || s.GID > 2147483647 || len(s.Harnesses) == 0 ||
		p.sandboxID("runAsUser") < 1 || p.sandboxID("runAsUser") == sessionstorage.ControllerUID ||
		p.sandboxID("runAsGroup") != s.GID || yes(p.PodSpec["shareProcessNamespace"]) {
		return errors.New("session storage requires a dedicated claim, non-root sandbox UID and matching group")
	}
	if _, set := object(p.PodSpec["securityContext"])["fsGroup"]; set {
		return errors.New("session storage is incompatible with fsGroup")
	}
	for name, mapping := range s.Harnesses {
		if (name != "claude" && name != "codex") || !AbsolutePath(mapping.ConfigDir) {
			return errors.New("session storage requires a recognized harness and normalized config directory")
		}
	}
	targets := []string{sessionstorage.Mount}
	for _, m := range s.Mappings() {
		target := m.ConfigDir + "/" + m.Directory
		if overlapsAny(target, targets) {
			return errors.New("session directories must be disjoint")
		}
		targets = append(targets, target)
	}
	for _, v := range []*Volume{&p.Worktree, p.Repository} {
		if v != nil && (v.ClaimName == s.ClaimName || overlapsAny(v.BasePath, targets)) {
			return errors.New("session storage must be separate from workspace storage and paths")
		}
	}
	if p.SharedHome != nil {
		if p.SharedHome.ClaimName == s.ClaimName {
			return errors.New("session PVC cannot be shared with home")
		}
		for _, mount := range p.SharedHome.Mounts {
			if overlapsAny(mount.MountPath, targets) {
				return errors.New("shared home overlaps session paths")
			}
		}
	}
	for _, v := range objects(p.PodSpec["volumes"]) {
		if v["name"] == sessionstorage.Volume || object(v["persistentVolumeClaim"])["claimName"] == s.ClaimName {
			return errors.New("session storage uses a dedicated controller-managed PVC")
		}
	}
	for _, c := range containerList(p) {
		if hasVolume(c, sessionstorage.Volume) {
			return errors.New("session mounts are controller-managed")
		}
	}
	for _, m := range objects(p.Container["volumeMounts"]) {
		if overlapsAny(str(m["mountPath"]), targets) {
			return errors.New("main container mount overlaps session paths")
		}
	}
	return nil
}

func (p Profile) Info(id string) Object {
	privileged := p.Privileged()
	label := strings.TrimSpace(p.Label)
	if label == "" {
		label = id
		if id == "standard" {
			label = "Pod"
		} else if privileged {
			label = "Pod (+ Docker)"
		}
	}
	if privileged && (p.AppendPrivilegedSuffix == nil || *p.AppendPrivilegedSuffix) {
		label += " (privileged)"
	}
	resources := []Object{containerResources("main", "main", object(p.Container["resources"]))}
	for _, c := range p.Sidecars {
		resources = append(resources, containerResources("sidecar", str(c["name"]), object(c["resources"])))
	}
	if privileged {
		resources = append(resources, containerResources("sidecar", "docker", p.Docker.Resources))
	}
	if p.FirecrackerImage != "" && p.FirecrackerJobCA == "" {
		resources = append(resources, containerResources("sidecar", firecrackerName, firecrackerResources(p.FirecrackerResource)))
	}
	if p.MCPRelay != nil {
		resources = append(resources, containerResources("sidecar", relayName, relayResources))
	}
	for _, c := range objects(p.PodSpec["initContainers"]) {
		resources = append(resources, containerResources("init", str(c["name"]), object(c["resources"])))
	}
	result := Object{"id": id, "label": label, "privileged": privileged, "resources": resources}
	if p.Description != "" {
		result["description"] = strings.TrimSpace(p.Description)
	}
	if p.SSH != nil {
		result["ssh"] = Object{"path": p.SSH.Path, "hosts": p.SSH.Hosts}
	}
	warmCount := p.WarmPoolCount
	if sizing := p.WarmPoolSizing; sizing != nil {
		warmCount = min(*sizing.Max, max(*sizing.Min, warmCount))
		result["warmPoolSizing"] = sizing
	}
	if warmCount > 0 {
		result["warmPoolCount"] = warmCount
		result["warmPoolSurge"] = true
	}
	return result
}

func containerResources(kind, name string, resources Object) Object {
	result := Object{"kind": kind, "name": name}
	for _, field := range []string{"requests", "limits"} {
		quantities := make(map[string]string)
		for _, quantity := range []string{"cpu", "memory", "ephemeral-storage"} {
			switch value := object(resources[field])[quantity].(type) {
			case string:
				quantities[quantity] = value
			case json.Number:
				quantities[quantity] = value.String()
			}
		}
		result[field] = quantities
	}
	return result
}

func cloneObject(input Object) Object {
	if input == nil {
		return make(Object)
	}
	return maps.Clone(input)
}

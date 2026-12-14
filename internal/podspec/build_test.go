package podspec

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const fixtureProfile = `{
  "image":"sandbox:test",
  "label":"My Pod",
  "description":"careful & ready",
  "worktree":{"claimName":"worktrees","basePath":"/home/paseo/worktrees","subPath":"trees","pathDepth":1},
  "repository":{"claimName":"repos","basePath":"/home/paseo/src","subPath":"src"},
  "container":{
    "env":[{"name":"GIT_CONFIG_COUNT","value":"1"},{"name":"GIT_CONFIG_KEY_0","value":"user.name"},{"name":"GIT_CONFIG_VALUE_0","value":"Sandbox"}],
    "resources":{"limits":{"memory":"1Gi"}},
    "securityContext":{"runAsUser":1000,"runAsGroup":1000}
  },
  "sidecars":[{"name":"side","image":"side:test"}],
  "podSpec":{"initContainers":[{"name":"init","image":"init:test"}],"nodeSelector":{"pool":"anyshift"}},
  "sharedHome":{"claimName":"home","mounts":[
    {"subPath":".paseo-sandbox/credentials/.codex/auth.json","mountPath":"/home/paseo/.codex/auth.json","access":"ro"}
  ]},
  "ssh":{"path":".ssh","hosts":["github.com/example"],"gitConfigMap":"sandbox-git-config"},
  "sessionPersistence":{"claimName":"sessions","gid":1000,"harnesses":{"claude":{"configDir":"/home/paseo/.claude"},"codex":{"configDir":"/home/paseo/.codex"}}},
  "mcpRelay":{"upstreamURL":"https://paseo.example.test/mcp/agents","caSecretName":"paseo-ca","image":"controller:test"}
}`

const fixtureOwnerUID = "service-uid"
const fixturePodName = "sbx-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

var fixtureOwner = Object{"apiVersion": "v1", "kind": "Service", "name": "controller", "uid": fixtureOwnerUID}

func parseRequest(t *testing.T, data string) map[string]json.RawMessage {
	t.Helper()
	var request map[string]json.RawMessage
	if err := json.Unmarshal([]byte(data), &request); err != nil {
		t.Fatal(err)
	}
	return request
}

func TestGoPodMatchesLegacyBuilder(t *testing.T) {
	docker := strings.TrimSpace(fixtureProfile)
	docker = strings.TrimSuffix(docker, "}") + `,
	"docker":{"enabled":true,"image":"docker:dind","socketGroup":1000,"storageDriver":"overlay2","sizeLimit":"20Gi","resources":{"requests":{"cpu":"100m"}}}}`
	approved := strings.TrimSuffix(strings.TrimSpace(fixtureProfile), "}") + `,
	"optionalMounts":{"docs":{"claimName":"documents","subPath":"manuals","mountPath":"/home/paseo/mounts/manuals"}}}`
	const linked = `{"root":"/home/paseo/worktrees/one","gitDir":"/home/paseo/src/org/repo/.git","git":{
		"layout":"linked","parked":true,"admin":"ad","submodules":[
			{"module":"Module","admin":"a"},{"module":"module","admin":"b"},{"module":"m_d/nested.repo","admin":"gitdir"}]},"ssh":["known_hosts","id_test.pub","config","id_test"]}`
	cases := []struct {
		name, id, profile, request, revision string
		optional                             []Mount
	}{
		{name: "standard without Git", id: "standard", profile: fixtureProfile, request: `{"root":"/home/paseo/worktrees/one","git":{"layout":"none"}}`},
		{name: "Docker with parked linked worktree", id: "docker", profile: docker, request: linked, revision: strings.Repeat("a", 64)},
		{name: "standard with optional mount", id: "standard", profile: approved, request: linked,
			optional: []Mount{{ClaimName: "documents", MountPath: "/home/paseo/mounts/manuals", SubPath: "manuals", Access: "ro"}}},
		{name: "standalone Git", id: "standard", profile: fixtureProfile, request: `{"root":"/home/paseo/worktrees/one","git":{"layout":"standalone"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := DecodeProfile(tc.id, json.RawMessage(tc.profile))
			if err != nil {
				t.Fatal(err)
			}
			request := parseRequest(t, tc.request)
			got, err := Build(fixturePodName, "daemon", tc.id, p, request, fixtureOwner, tc.optional, tc.revision)
			if err != nil {
				t.Fatal(err)
			}
			legacy, err := os.ReadFile("testdata/" + strings.ReplaceAll(tc.name, " ", "-") + ".json")
			if err != nil {
				t.Fatal(err)
			}
			goJSON, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			var v1, v2 any
			if err := json.Unmarshal(legacy, &v1); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(goJSON, &v2); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(v1, v2) {
				a, _ := json.MarshalIndent(v1, "", " ")
				b, _ := json.MarshalIndent(v2, "", " ")
				t.Fatalf("different Pod manifests\nlegacy:\n%s\nGo:\n%s", a, b)
			}
		})
	}
}

func TestCodexMCPOAuthUsesReadOnlyMirror(t *testing.T) {
	const mirror = ".paseo-sandbox/credentials/.codex/.credentials.json"
	const raw = ".codex/.credentials.json"
	profile := strings.ReplaceAll(fixtureProfile, ".codex/auth.json", raw)
	if _, err := DecodeProfile("standard", json.RawMessage(profile)); err != nil {
		t.Fatalf("read-only mirror rejected: %v", err)
	}
	for _, unsafe := range []string{
		strings.Replace(profile, mirror, raw, 1),
		strings.Replace(profile, `"access":"ro"`, `"access":"rw"`, 1),
	} {
		if _, err := DecodeProfile("standard", json.RawMessage(unsafe)); err == nil {
			t.Fatal("unsafe Codex MCP OAuth mount accepted")
		}
	}
}

func TestUnsafeProfileMountsCannotBuild(t *testing.T) {
	for _, tc := range []struct{ old, new string }{
		{`".paseo-sandbox/credentials/.codex/auth.json"`, `".codex/auth.json"`},
		{`"access":"ro"`, `"access":"rw"`},
		{`"nodeSelector":{`, `"hostPID":true,"nodeSelector":{`},
		{`"runAsGroup":1000`, `"runAsGroup":1001`},
		{`"subPath":"trees"`, `"subPath":"../trees"`},
		{`"upstreamURL":"https://paseo.example.test/mcp/agents"`, `"upstreamURL":"https://paseo.example.test/other"`},
	} {
		if _, err := DecodeProfile("standard", json.RawMessage(strings.Replace(fixtureProfile, tc.old, tc.new, 1))); err == nil {
			t.Errorf("unsafe profile accepted: %s", tc.new)
		}
	}
	p, err := DecodeProfile("standard", json.RawMessage(fixtureProfile))
	if err != nil {
		t.Fatal(err)
	}
	for _, request := range []string{
		`{"root":"/home/paseo/worktrees/../escape","git":{"layout":"none"}}`,
		`{"root":"/home/paseo/worktrees/one/nested","git":{"layout":"none"}}`,
		`{"root":"/home/paseo/worktrees/one","git":{"layout":"standalone","parked":false}}`,
		`{"root":"/home/paseo/worktrees/one","git":{"layout":"linked","admin":"../escape"},"gitDir":"/home/paseo/src/repo/.git"}`,
		`{"root":"/home/paseo/worktrees/one","git":{"layout":"none"},"ssh":["id_key","../key"]}`,
	} {
		if _, err := Build(fixturePodName, "daemon", "standard", p, parseRequest(t, request), fixtureOwner, nil, ""); err == nil {
			t.Errorf("unsafe request accepted: %s", request)
		}
	}
}

func TestRequiredMountsMatchLegacyBuilder(t *testing.T) {
	docker := strings.TrimSuffix(strings.TrimSpace(fixtureProfile), "}") + `,"docker":{"enabled":true,"image":"docker:dind"}}`
	for _, tc := range []struct{ id, profile string }{{"standard", fixtureProfile}, {"docker", docker}} {
		t.Run(tc.id, func(t *testing.T) {
			p, err := DecodeProfile(tc.id, json.RawMessage(tc.profile))
			if err != nil {
				t.Fatal(err)
			}
			rows, err := p.RequiredMounts()
			if err != nil {
				t.Fatal(err)
			}
			legacyRows, err := os.ReadFile("testdata/" + tc.id + "-required-mounts.json")
			if err != nil {
				t.Fatal(err)
			}
			var expected []Object
			if err := json.Unmarshal(legacyRows, &expected); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(expected, rows) {
				a, _ := json.MarshalIndent(expected, "", " ")
				b, _ := json.MarshalIndent(rows, "", " ")
				t.Fatalf("different inventory\nlegacy:\n%s\nGo:\n%s", a, b)
			}
		})
	}
}

func TestAnyshiftStackFirecrackerDevicesStayInSidecar(t *testing.T) {
	image := "registry.example/firecracker@sha256:" + strings.Repeat("a", 64)
	raw := json.RawMessage(strings.TrimSuffix(fixtureProfile, "}") +
		`,"docker":{"enabled":true,"image":"docker:dind","socketGroup":1000},"firecrackerImage":"` + image + `"}`)
	if _, err := DecodeProfile("docker", raw); err == nil {
		t.Fatal("Docker profile accepted a Firecracker image")
	}
	profile, err := DecodeProfile("anyshift-stack", raw)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := Build(fixturePodName, "daemon", "anyshift-stack", profile,
		parseRequest(t, `{"root":"/home/paseo/worktrees/one","git":{"layout":"none"}}`), fixtureOwner, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	var sidecarFound bool
	for _, container := range objects(pod.Spec["containers"]) {
		limits := object(object(container["resources"])["limits"])
		if container["name"] != firecrackerName {
			if limits["lab.lerenn.net/firecracker"] != nil {
				t.Fatalf("device exposed to %s", container["name"])
			}
			continue
		}
		sidecarFound = true
		if container["image"] != image || limits["lab.lerenn.net/firecracker"] != "1" {
			t.Fatalf("unexpected Firecracker container: %#v", container)
		}
		security := object(container["securityContext"])
		if security["privileged"] != false || security["allowPrivilegeEscalation"] != false ||
			!reflect.DeepEqual(object(security["capabilities"])["add"], []string{"NET_ADMIN"}) {
			t.Fatalf("unexpected Firecracker security context: %#v", security)
		}
	}
	if !sidecarFound {
		t.Fatal("Firecracker sidecar missing")
	}
}

func TestAnyshiftStackFirecrackerJobsLeaveWorkspaceWithoutDevice(t *testing.T) {
	image := "registry.example/firecracker@sha256:" + strings.Repeat("a", 64)
	raw := json.RawMessage(strings.TrimSuffix(fixtureProfile, "}") +
		`,"docker":{"enabled":true,"image":"docker:dind","socketGroup":1000},"firecrackerImage":"` + image +
		`","firecrackerJobCA":"firecracker-ca"}`)
	profile, err := DecodeProfile("anyshift-stack", raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := profile.RequiredMounts(); err != nil {
		t.Fatalf("on-demand profile cannot start the controller: %v", err)
	}
	owner := cloneObject(fixtureOwner)
	owner["namespace"] = "workspaces"
	pod, err := Build(fixturePodName, "daemon", "anyshift-stack", profile,
		parseRequest(t, `{"root":"/home/paseo/worktrees/one","git":{"layout":"none"}}`), owner, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, container := range objects(pod.Spec["containers"]) {
		limits := object(object(container["resources"])["limits"])
		if container["name"] == firecrackerName || limits["lab.lerenn.net/firecracker"] != nil {
			t.Fatalf("workspace reserved a Firecracker device: %v", container)
		}
	}
	main := objects(pod.Spec["containers"])[0]
	for _, entry := range objects(main["env"]) {
		if entry["name"] == "E2E_FIRECRACKER_URL" && entry["value"] == "https://controller.workspaces.svc:8444" {
			return
		}
	}
	t.Fatal("workspace missing Firecracker controller endpoint")
}

func TestAnyshiftStackGoCacheVolume(t *testing.T) {
	fixture := strings.Replace(fixtureProfile, `"initContainers":[{"name":"init","image":"init:test"}],`, "", 1)
	profile, err := DecodeProfile("anyshift-stack", json.RawMessage(strings.TrimSuffix(fixture, "}")+
		`,"docker":{"enabled":true,"image":"docker:dind","socketGroup":1000},`+
		`"firecrackerImage":"registry.example/firecracker@sha256:`+strings.Repeat("a", 64)+`",`+
		`"firecrackerJobCA":"firecracker-ca","goCacheStorageClass":"cache-class"}`))
	if err != nil {
		t.Fatal(err)
	}
	owner := cloneObject(fixtureOwner)
	owner["namespace"] = "workspaces"
	pod, err := Build(fixturePodName, "daemon", "anyshift-stack", profile,
		parseRequest(t, `{"root":"/home/paseo/worktrees/one","git":{"layout":"none"}}`), owner, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(objects(pod.Spec["volumes"]), func(v Object) bool {
		claim := object(object(object(v["ephemeral"])["volumeClaimTemplate"])["spec"])
		return v["name"] == goCacheName && claim["storageClassName"] == "cache-class" &&
			object(object(claim["resources"])["requests"])["storage"] == "8Gi"
	}) {
		t.Fatal("missing bounded pod-owned cache claim")
	}
	for _, c := range objects(pod.Spec["containers"]) {
		if hasVolume(c, goCacheName) != (c["name"] == "main") {
			t.Fatalf("unexpected cache mount for %s", c["name"])
		}
	}
	if !HasGoCache(pod) || len(objects(pod.Spec["initContainers"])) != 0 ||
		object(pod.Spec["securityContext"])["fsGroup"] != nil {
		t.Fatal("cache should reuse the direct-exec group without creating a root initializer")
	}
}

func TestDockerStateClaimReducesOnlyStackSidecarEphemeralRequest(t *testing.T) {
	resources := Object{
		"requests": Object{"cpu": "100m", "memory": "1Gi", "ephemeral-storage": "6Gi"},
		"limits":   Object{"memory": "8Gi", "ephemeral-storage": "30Gi"},
	}
	main := Object{"name": "main", "resources": Object{"requests": Object{"ephemeral-storage": "2Gi"}}}
	docker := Object{"name": "docker", "resources": resources}
	volume := Object{"name": "docker-state", "emptyDir": Object{"sizeLimit": "28Gi"}}
	security := Object{"runAsNonRoot": true}
	pod := Pod{Spec: Object{"volumes": []Object{volume}, "containers": []Object{main, docker}, "securityContext": security}}

	if !UseDockerStateClaim(pod, "sbx-test-docker-state") {
		t.Fatal("PVC conversion failed")
	}
	gotSecurity := object(pod.Spec["securityContext"])
	if gotSecurity["fsGroupChangePolicy"] != "OnRootMismatch" || gotSecurity["runAsNonRoot"] != true || gotSecurity["fsGroup"] != nil {
		t.Fatalf("unexpected PVC security context: %v", gotSecurity)
	}
	if security["fsGroupChangePolicy"] != nil {
		t.Fatalf("shared legacy security context changed: %v", security)
	}
	pvcResources := object(docker["resources"])
	if got := object(pvcResources["requests"])["ephemeral-storage"]; got != "1Gi" {
		t.Fatalf("PVC-backed DinD request = %v, want 1Gi", got)
	}
	if got := object(resources["requests"])["ephemeral-storage"]; got != "6Gi" {
		t.Fatalf("shared profile request changed: %v", got)
	}
	if got := object(pvcResources["limits"])["ephemeral-storage"]; got != "30Gi" {
		t.Fatalf("scratch limit changed: %v", got)
	}
	if got := object(object(main["resources"])["requests"])["ephemeral-storage"]; got != "2Gi" {
		t.Fatalf("main request changed: %v", got)
	}
}

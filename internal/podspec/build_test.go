package podspec

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

const fixturePool = `{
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
  "podSpec":{"initContainers":[{"name":"init","image":"init:test"}],"nodeSelector":{"pool":"sandbox"}},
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
	docker := strings.TrimSpace(fixturePool)
	docker = strings.TrimSuffix(docker, "}") + `,
	"docker":{"enabled":true,"image":"docker:dind","socketGroup":1000,"storageDriver":"overlay2","sizeLimit":"20Gi","resources":{"requests":{"cpu":"100m"}}}}`
	approved := strings.TrimSuffix(strings.TrimSpace(fixturePool), "}") + `,
	"optionalMounts":{"docs":{"claimName":"documents","subPath":"manuals","mountPath":"/home/paseo/mounts/manuals"}}}`
	const linked = `{"root":"/home/paseo/worktrees/one","gitDir":"/home/paseo/src/org/repo/.git","git":{
		"layout":"linked","parked":true,"admin":"ad","submodules":[
			{"module":"Module","admin":"a"},{"module":"module","admin":"b"},{"module":"m_d/nested.repo","admin":"gitdir"}]},"ssh":["known_hosts","id_test.pub","config","id_test"]}`
	cases := []struct {
		name, id, pool, request, revision string
		optional                          []Mount
	}{
		{name: "standard without Git", id: "standard", pool: fixturePool, request: `{"root":"/home/paseo/worktrees/one","git":{"layout":"none"}}`},
		{name: "Docker with parked linked worktree", id: "docker", pool: docker, request: linked, revision: strings.Repeat("a", 64)},
		{name: "standard with optional mount", id: "standard", pool: approved, request: linked,
			optional: []Mount{{ClaimName: "documents", MountPath: "/home/paseo/mounts/manuals", SubPath: "manuals", Access: "ro"}}},
		{name: "standalone Git", id: "standard", pool: fixturePool, request: `{"root":"/home/paseo/worktrees/one","git":{"layout":"standalone"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := DecodePool(tc.id, json.RawMessage(tc.pool))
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
			// Compare with the preserved historical builder output, including its
			// original managed-by label. Only this label changes for the same key.
			if got.Metadata.Labels["app.kubernetes.io/managed-by"] != "paseo-pool-controller" {
				t.Fatal("wrong workspace manager")
			}
			got.Metadata.Labels["app.kubernetes.io/managed-by"] = "paseo-sandbox-controller"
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
	pool := strings.ReplaceAll(fixturePool, ".codex/auth.json", raw)
	if _, err := DecodePool("standard", json.RawMessage(pool)); err != nil {
		t.Fatalf("read-only mirror rejected: %v", err)
	}
	for _, unsafe := range []string{
		strings.Replace(pool, mirror, raw, 1),
		strings.Replace(pool, `"access":"ro"`, `"access":"rw"`, 1),
	} {
		if _, err := DecodePool("standard", json.RawMessage(unsafe)); err == nil {
			t.Fatal("unsafe Codex MCP OAuth mount accepted")
		}
	}
}

func TestUnsafePoolMountsCannotBuild(t *testing.T) {
	for _, tc := range []struct{ old, new string }{
		{`".paseo-sandbox/credentials/.codex/auth.json"`, `".codex/auth.json"`},
		{`"access":"ro"`, `"access":"rw"`},
		{`"nodeSelector":{`, `"hostPID":true,"nodeSelector":{`},
		{`"runAsGroup":1000`, `"runAsGroup":1001`},
		{`"subPath":"trees"`, `"subPath":"../trees"`},
		{`"upstreamURL":"https://paseo.example.test/mcp/agents"`, `"upstreamURL":"https://paseo.example.test/other"`},
	} {
		if _, err := DecodePool("standard", json.RawMessage(strings.Replace(fixturePool, tc.old, tc.new, 1))); err == nil {
			t.Errorf("unsafe pool accepted: %s", tc.new)
		}
	}
	p, err := DecodePool("standard", json.RawMessage(fixturePool))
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
	docker := strings.TrimSuffix(strings.TrimSpace(fixturePool), "}") + `,"docker":{"enabled":true,"image":"docker:dind"}}`
	for _, tc := range []struct{ id, pool string }{{"standard", fixturePool}, {"docker", docker}} {
		t.Run(tc.id, func(t *testing.T) {
			p, err := DecodePool(tc.id, json.RawMessage(tc.pool))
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

func TestFirecrackerDevicesStayInSidecar(t *testing.T) {
	image := "registry.example/firecracker@sha256:" + strings.Repeat("a", 64)
	raw := json.RawMessage(strings.TrimSuffix(fixturePool, "}") +
		`,"docker":{"enabled":true,"image":"docker:dind","socketGroup":1000},"firecrackerImage":"` + image + `"}`)
	if _, err := DecodePool("standard", raw); err == nil {
		t.Fatal("Unprivileged pool accepted a Firecracker image")
	}
	pool, err := DecodePool("docker", raw)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := Build(fixturePodName, "daemon", "docker", pool,
		parseRequest(t, `{"root":"/home/paseo/worktrees/one","git":{"layout":"none"}}`), fixtureOwner, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	var sidecarFound bool
	for _, container := range objects(pod.Spec["containers"]) {
		limits := object(object(container["resources"])["limits"])
		if container["name"] != firecrackerName {
			if limits[defaultFirecrackerResource] != nil {
				t.Fatalf("device exposed to %s", container["name"])
			}
			continue
		}
		sidecarFound = true
		if container["image"] != image || limits[defaultFirecrackerResource] != "1" {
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

func TestPoolChangeAliasesPreserveRevisions(t *testing.T) {
	decode := func(fields string) (Pool, error) {
		return DecodePool("standard", json.RawMessage(strings.Replace(fixturePool, "{", "{"+fields+",", 1)))
	}
	old, err := decode(`"profileChange":"graceful"`)
	if err != nil {
		t.Fatal(err)
	}
	for _, fields := range []string{`"poolChange":"graceful"`, `"profileChange":"graceful","poolChange":"graceful"`} {
		got, err := decode(fields)
		if err != nil || got.PoolChange != old.PoolChange || got.executionRevision != old.executionRevision || got.settingsRevision != old.settingsRevision {
			t.Fatal("matching aliases changed a pool revision", err)
		}
	}
	if _, err := decode(`"profileChange":"graceful","idleMinutes":5,"poolChange":"graceful"`); err == nil || !strings.Contains(err.Error(), "field order") {
		t.Fatal("accepted a shifted change policy that would change the execution revision", err)
	}
	for _, fields := range []string{`"poolChange":"immediate","profileChange":"graceful"`, `"poolChange":"immediate","profileChange":null`} {
		if _, err := decode(fields); err == nil {
			t.Fatal("accepted conflicting pool changes")
		}
	}
}

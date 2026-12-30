package controller

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
)

func cacheFixture(t *testing.T) (*manualFixture, *leadership.VolumeClaim) {
	t.Helper()
	pool := strings.ReplaceAll(parkingPool, "transient", "go-cache")
	pool = strings.Replace(pool, `"emptyDir":{}`, `"ephemeral":{"volumeClaimTemplate":{"spec":{"storageClassName":"local","accessModes":["ReadWriteOnce"],"volumeMode":"Filesystem","resources":{"requests":{"storage":"16Gi"}}}}}`, 1)
	pool = strings.Replace(pool, `"podSpec":{`, `"podSpec":{"initContainers":[{"name":"cache-trim","image":"trim:test","restartPolicy":"Always","command":["trim"],"volumeMounts":[{"name":"go-cache","mountPath":"/tmp/go-cache"}],"securityContext":{"runAsNonRoot":true,"readOnlyRootFilesystem":true}}],`, 1)
	f := newManual(t, pool)
	f.launch(t)
	name := f.name + "-go-cache"
	claim := temporaryClaim(f.api.pod, name)
	f.api.claims[name] = claim
	if s := f.status(t, ""); !s.CanPark {
		t.Fatalf("expected cache writer to be eligible: %#v", s)
	}
	return f, claim
}

func TestCacheSidecarDrift(t *testing.T) {
	for _, test := range []struct{ name, from, to string }{
		{"image", "trim:test", "untrusted:test"},
		{"command", `["trim"]`, `["other"]`},
		{"policy", "Always", "Never"},
		{"path", "/tmp/go-cache", "/workspace"},
		{"retained", "go-cache", "session-storage"},
		{"privileged", `"privileged":false`, `"privileged":true`},
		{"device", `"restartPolicy"`, `"volumeDevices":[{}],"restartPolicy"`},
		{"storage", `"16Gi"`, `"32Gi"`},
		{"clone", `"storageClassName"`, `"dataSource":{"name":"sessions"},"storageClassName"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, _ := cacheFixture(t)
			s := f.status(t, "")
			pod := f.api.pod
			raw := &pod.Spec.InitContainers[0]
			if test.name == "storage" || test.name == "clone" {
				for i, v := range pod.Spec.Volumes {
					if strings.Contains(string(v), `"go-cache"`) {
						raw = &pod.Spec.Volumes[i]
					}
				}
			}
			changed := strings.Replace(string(*raw), test.from, test.to, 1)
			if changed == string(*raw) || !json.Valid([]byte(changed)) {
				t.Fatal("fixture mismatch")
			}
			*raw = json.RawMessage(changed)
			if f.status(t, "").CanPark {
				t.Fatal("accepted changed cache")
			}
			f.rejectPark(t, s.Revision)
		})
	}
}

func TestCacheClaimBoundToObservation(t *testing.T) {
	f, claim := cacheFixture(t)
	before := f.status(t, "")
	claim.Metadata.UID = "replaced"
	f.rejectPark(t, before.Revision)
	current := f.status(t, "")
	if !current.CanPark || current.Revision == before.Revision {
		t.Fatal("PVC replacement not visible")
	}
	claim.Spec.VolumeName = "replacement"
	f.rejectPark(t, current.Revision)
	claim.Spec.VolumeName = f.api.claims["sessions"].Spec.VolumeName
	if f.status(t, "").CanPark {
		t.Fatal("accepted cache alias of retained storage")
	}
}

func TestCacheRetirementRequiresTerminationAndClaimDeletion(t *testing.T) {
	f, claim := cacheFixture(t)
	pod := f.api.pod
	if s := f.apply(t, "park", "pause", f.status(t, "")); s.State != "parking" {
		t.Fatal(s)
	}
	stoppedContainers(t, pod)
	for _, reason := range []string{"", "ContainerStatusUnknown", "Completed"} {
		if reason != "" {
			if err := json.Unmarshal([]byte(`[{"name":"cache-trim","state":{"terminated":{"containerID":"cache","reason":"`+reason+`"}}}]`), &pod.Status.InitContainerStatuses); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.c.writers.retireCandidate(t.Context(), pod); err != nil {
			t.Fatal(err)
		}
		if (f.api.pod == nil) != (reason == "Completed") {
			t.Fatalf("unexpected retirement %q", reason)
		}
	}
	if f.status(t, "").CanRequeue {
		t.Fatal("cache still allocated")
	}
	delete(f.api.claims, claim.Metadata.Name)
	if !f.status(t, "").CanRequeue {
		t.Fatal("cache retirement not recognized")
	}
}

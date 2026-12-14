package controller

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/podspec"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/sessionstorage"
)

type memoryDockerClaims struct {
	claim   *leadership.DockerStateClaim
	creates int
}

func (m *memoryDockerClaims) ListDockerStateClaims(context.Context) ([]leadership.DockerStateClaim, error) {
	if m.claim == nil {
		return nil, nil
	}
	return []leadership.DockerStateClaim{*m.claim}, nil
}

func (m *memoryDockerClaims) GetDockerStateClaim(_ context.Context, name string) (*leadership.DockerStateClaim, error) {
	if m.claim != nil && m.claim.Metadata.Name == name {
		return m.claim, nil
	}
	return nil, nil
}

func (m *memoryDockerClaims) CreateDockerStateClaim(_ context.Context, claim *leadership.DockerStateClaim) error {
	m.creates++
	claim.Metadata.UID, claim.Metadata.ResourceVersion = "claim-uid", "1"
	m.claim = claim
	return nil
}

func (m *memoryDockerClaims) MarkDockerStateClaim(_ context.Context, claim *leadership.DockerStateClaim, annotation string) error {
	claim.Metadata.Annotations[annotation] = "true"
	return nil
}

func (m *memoryDockerClaims) DeleteDockerStateClaim(context.Context, *leadership.DockerStateClaim) error {
	m.claim = nil
	return nil
}

func TestDockerStateRetainedAcrossReplacementAndReconciledAfterStop(t *testing.T) {
	ctx := context.Background()
	call := Request{Principal: "principal", Workspace: "workspace"}
	kube := &deletionTestClient{}
	claims := &memoryDockerClaims{}
	root := t.TempDir()
	if err := os.Chmod(root, os.ModeSetgid|0700); err != nil {
		t.Fatal(err)
	}
	store, err := sessionstorage.Open(root, uint32(os.Getuid()), uint32(os.Getgid()), sessionstorage.SyncDirectory)
	if err != nil {
		t.Fatal(err)
	}
	c := &Controller{
		client: kube, store: store, crashes: newCrashTracker(nil),
		writers: writerManager{serviceName: "controller", serviceUID: "owner"},
	}
	name := c.workspaceName(call)
	c.dockerState = dockerStateCanary{sandbox: name, owner: "owner", client: claims}
	for range 2 {
		volume := podspec.Object{"name": "docker-state", "emptyDir": podspec.Object{"sizeLimit": "28Gi"}}
		manifest := podManifest{object: podspec.Pod{Spec: podspec.Object{"volumes": []podspec.Object{volume}}}}
		if err := c.dockerState.prepare(ctx, &manifest); err != nil {
			t.Fatal(err)
		}
		if volume["emptyDir"] != nil || volume["persistentVolumeClaim"].(podspec.Object)["claimName"] != c.dockerState.name() {
			t.Fatalf("unexpected volume: %v", volume)
		}
	}
	if claims.creates != 1 || claims.claim.Spec.AccessModes[0] != "ReadWriteOncePod" {
		t.Fatal("replacement did not reuse the single-writer claim")
	}
	claims.claim.Metadata.Annotations[dockerStateOwner] = "foreign"
	if _, err := c.dockerState.claim(ctx); err == nil {
		t.Fatal("foreign claim was accepted")
	}
	claims.claim.Metadata.Annotations[dockerStateOwner] = "owner"
	if err := c.reconcileDockerState(ctx); err != nil || claims.claim == nil {
		t.Fatalf("a missing Pod without a teardown request must retain its claim: %v", err)
	}

	c.profiles = map[string]controllerProfile{"anyshift-stack": {}}
	c.principals = map[string]Principal{call.Principal: {Profiles: []string{"anyshift-stack"}}}
	kube.pod = &leadership.SandboxPod{}
	kube.pod.Metadata.Name = name
	kube.pod.Metadata.Annotations = map[string]string{profileAnnotation: "anyshift-stack"}
	kube.pod.Metadata.Labels = map[string]string{managedLabel: managedBy, instanceLabel: "controller", principalLabel: call.Principal}
	kube.pod.Metadata.Owners = []leadership.Owner{{UID: "owner"}}
	kube.err = errors.New("temporary Pod deletion error")
	if _, err := c.Stop(ctx, call); !errors.Is(err, kube.err) || claims.claim.Metadata.Annotations[dockerStateTeardown] != "true" {
		t.Fatalf("stop did not persist teardown before attempting Pod deletion: %v", err)
	}

	// A new fleet controller can discover and finish a teardown recorded by
	// the single-sandbox controller without the old sandbox configured.
	kube.pod = nil
	limit := 0
	restarted := &Controller{
		client: kube, store: store,
		dockerState: dockerStateCanary{owner: "owner", client: claims, limit: &limit},
	}
	for range 2 {
		if err := restarted.reconcileDockerState(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if claims.claim != nil {
		t.Fatal("teardown did not delete the claim")
	}
}

func TestFleetDockerStateLimitRetriesAndAllowsReattachment(t *testing.T) {
	ctx := context.Background()
	limit := 1
	claims := &memoryDockerClaims{}
	c := &Controller{dockerState: dockerStateCanary{owner: "owner", client: claims}}
	name := c.workspaceName(Request{Principal: dockerStatePrincipal, Workspace: "fleet-test"})
	if _, enabled := c.dockerState.forWorkspace(name, dockerStatePrincipal); enabled {
		t.Fatal("omitted limit must leave the fleet disabled")
	}
	c.dockerState.limit = &limit
	d, enabled := c.dockerState.forWorkspace(name, dockerStatePrincipal)
	if !enabled {
		t.Fatal("configured Stack principal must use persistent storage")
	}
	if _, enabled := c.dockerState.forWorkspace(name, "different-principal"); enabled {
		t.Fatal("fleet leaked to another principal")
	}
	newManifest := func() podManifest {
		volume := podspec.Object{"name": "docker-state", "emptyDir": podspec.Object{"sizeLimit": "28Gi"}}
		return podManifest{object: podspec.Pod{Spec: podspec.Object{"volumes": []podspec.Object{volume}}}}
	}
	first := newManifest()
	if err := c.prepareDockerState(ctx, d, &first); err != nil {
		t.Fatal(err)
	}
	limit = 0
	replacement := newManifest()
	if err := c.prepareDockerState(ctx, d, &replacement); err != nil || claims.creates != 1 {
		t.Fatalf("draining must allow reattachment: %v", err)
	}
	other := d
	other.sandbox = "sbx-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	fresh := newManifest()
	var refusal *Refusal
	if err := c.prepareDockerState(ctx, other, &fresh); !errors.As(err, &refusal) || !refusal.Retry || refusal.Status != 503 {
		t.Fatalf("new workspace must enter retry path at cap: %v", err)
	}
	if claims.creates != 1 {
		t.Fatal("capacity refusal allocated a claim")
	}
}

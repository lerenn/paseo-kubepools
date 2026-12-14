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

func (m *memoryDockerClaims) GetDockerStateClaim(context.Context, string) (*leadership.DockerStateClaim, error) {
	return m.claim, nil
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

	// A new controller can finish teardown from the claim alone.
	kube.pod = nil
	restarted := &Controller{client: kube, store: store, dockerState: c.dockerState}
	for range 2 {
		if err := restarted.reconcileDockerState(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if claims.claim != nil {
		t.Fatal("teardown did not delete the claim")
	}
}

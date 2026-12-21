package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
)

func TestPodInventoryReportsLifecycleAndFiltersOwnership(t *testing.T) {
	makePod := func(name, principal, pool, owner string) leadership.WorkspacePod {
		var pod leadership.WorkspacePod
		pod.Metadata.Name = name
		pod.Metadata.Namespace = "sandboxes"
		pod.Metadata.Labels = map[string]string{
			managedLabel: managedBy, instanceLabel: "instance", principalLabel: principal,
		}
		pod.Metadata.Annotations = map[string]string{poolAnnotation: pool}
		pod.Metadata.Owners = []leadership.Owner{{UID: owner}}
		return pod
	}
	warm := makePod("warm", "paseo", "standard", "owner")
	warm.Metadata.Labels[poolLabel] = "standard"
	if err := json.Unmarshal([]byte(`{"phase":"Pending","containerStatuses":[{"state":{"waiting":{"reason":"ContainerCreating"}}}]}`), &warm.Status); err != nil {
		t.Fatal(err)
	}
	claimed := makePod("claimed", "paseo", "standard", "owner")
	claimed.Metadata.Labels[poolLabel] = "standard"
	claimed.Metadata.Labels[assignmentLabel] = "workspace"
	if err := json.Unmarshal([]byte(`{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}`), &claimed.Status); err != nil {
		t.Fatal(err)
	}
	terminating := makePod("terminating", "paseo", "standard", "owner")
	now := time.Now()
	terminating.Metadata.DeletionTimestamp = &now
	warm.Metadata.CreationTimestamp = &now
	claimed.Metadata.CreationTimestamp = &now
	terminated := makePod("terminated", "paseo", "standard", "owner")
	terminated.Status.Phase = "Failed"
	client := &stubWorkspaceClient{items: []leadership.WorkspacePod{
		warm, claimed, terminating, terminated,
		makePod("foreign-principal", "other", "standard", "owner"),
		makePod("foreign-owner", "paseo", "standard", "other"),
		makePod("forbidden-profile", "paseo", "docker", "owner"),
	}}
	controller := Controller{
		writers:    writerManager{serviceName: "instance", serviceUID: "owner", client: client},
		pools:      map[string]controllerPool{"standard": {}, "docker": {docker: true}},
		principals: map[string]Principal{"paseo": {Pools: []string{"standard"}}},
	}
	value, err := controller.Pods(context.Background(), Request{Principal: "paseo"})
	if err != nil {
		t.Fatal(err)
	}
	pods := value.(map[string]any)["pods"].([]podInventoryRow)
	if len(pods) != 4 {
		t.Fatalf("unexpected pods: %+v", pods)
	}
	for i, state := range []string{"starting", "ready", "terminating", "terminated"} {
		if pods[i].State != state || pods[i].WarmPool != (i == 0) || pods[i].Namespace != "sandboxes" {
			t.Errorf("pod %d: %+v", i, pods[i])
		}
	}
	if pods[0].WorkspaceSlot != "" || pods[1].WorkspaceSlot != "workspace" || pods[2].WorkspaceSlot != "terminating" {
		t.Fatalf("unexpected workspace slots: %+v", pods)
	}
	if pods[0].CreatedAt == nil || !pods[0].CreatedAt.Equal(now) || pods[1].CreatedAt != nil {
		t.Fatalf("unexpected startup timestamps: %+v", pods)
	}
	if pods[0].Reason != "ContainerCreating" {
		t.Errorf("missing transition reason: %+v", pods[0])
	}
}

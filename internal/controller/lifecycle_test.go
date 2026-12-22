package controller

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/lifecycle"
)

type memoryJournal struct{ data json.RawMessage }

func (j *memoryJournal) LoadHandoff() (json.RawMessage, error) { return j.data, nil }
func (j *memoryJournal) SaveHandoff(value any) error {
	data, err := json.Marshal(value)
	if err == nil {
		j.data = data
	}
	return err
}
func (j *memoryJournal) ClearHandoff() error { j.data = nil; return nil }

func TestDurableReplacementFence(t *testing.T) {
	journal := &memoryJournal{}
	queue := newReplacementQueue(journal)
	first := replacementItem{
		Workspace: "workspace-1", PodName: "pod-1", PodUID: "uid-1", Reason: "SandboxUpdated",
		Identity: lifecycle.Identity{WorkspaceKey: lifecycle.WorkspaceKey("Paseo workspace"),
			LaunchID: "8aa49f2f-5cd9-4c30-94c8-eebcb0228482", PodUID: "4ee05cf3-40c3-4628-9d6c-7a69fc326469"},
	}
	second := replacementItem{Workspace: "workspace-2", PodName: "pod-2", PodUID: "uid-2", Reason: "SandboxUpdated"}
	queue.enqueue(first)
	state, _, err := queue.run("", nil, func(item replacementItem, started bool, begin func() error) (replacementResult, error) {
		if item != first || started {
			t.Fatalf("unexpected first handoff %+v, started = %t", item, started)
		}
		return replacementResult{pending: true}, begin()
	})
	if state != replacementProcessed || err != nil {
		t.Fatalf("first run = %s, %v", state, err)
	}

	queue = newReplacementQueue(journal)
	queue.enqueue(second)
	release := func(item replacementItem, started bool, _ func() error) (replacementResult, error) {
		if item != first || !started {
			t.Fatalf("unexpected resumed handoff %+v, started = %t", item, started)
		}
		return replacementResult{}, nil
	}
	if state, _, err := queue.run(second.Workspace, nil, release); state != replacementBusy || err != nil {
		t.Fatalf("second launch should wait for durable handoff: %s, %v", state, err)
	}
	if state, _, err := queue.run("", nil, release); state != replacementProcessed || err != nil {
		t.Fatalf("resumed run = %s, %v", state, err)
	}
	if len(journal.data) != 0 || !queue.has(second.Workspace) {
		t.Fatal("resumed handoff did not preserve the next request")
	}
}

func TestCrashLoopAfterFailedReplacement(t *testing.T) {
	now := time.Now()
	tracker := newCrashTracker(func() time.Time { return now })
	first := Failure{Reason: "OOMKilled", Container: "main", Limit: "2Gi"}
	if !tracker.died("workspace", "old", first) || tracker.replaced("workspace") == nil {
		t.Fatal("first crash was not replaced")
	}
	now = now.Add(time.Minute)
	if tracker.died("workspace", "replacement", first) || tracker.last("workspace").Replaced ||
		tracker.loopMessage("workspace", "replacement") == "" {
		t.Fatal("replacement crash did not activate loop guard")
	}
	tracker.clear("workspace")
	tracker.replacing("workspace", "updated", Failure{Reason: "SandboxUpdated"})
	tracker.replaced("workspace")
	if !tracker.died("workspace", "fresh", first) {
		t.Fatal("release replacement should not count as a crash")
	}
}

type deletionTestClient struct {
	workspaceClient
	pod    *leadership.WorkspacePod
	err    error
	events chan string
}

func (c *deletionTestClient) GetWorkspace(_ context.Context, name string) (*leadership.WorkspacePod, error) {
	if c.pod != nil && c.pod.Metadata.Name != name {
		return nil, nil
	}
	return c.pod, nil
}

func (c *deletionTestClient) DeleteWorkspace(context.Context, *leadership.WorkspacePod, bool) error {
	return c.err
}

func (c *deletionTestClient) CreateEvent(_ context.Context, _ *leadership.WorkspacePod, _, reason, message, _ string) error {
	c.events <- reason + " " + message
	return nil
}

func TestIdleAndStopDeletionReportFailureThenRetry(t *testing.T) {
	for _, cause := range []string{"idle-timeout", "deleted-by-request"} {
		t.Run(cause, func(t *testing.T) {
			ctx := context.Background()
			call := Request{Principal: "principal", Workspace: "ws"}
			pod := &leadership.WorkspacePod{}
			pod.Metadata.UID = "4ee05cf3-40c3-4628-9d6c-7a69fc326469"
			pod.Metadata.Labels = map[string]string{managedLabel: managedBy, instanceLabel: "controller", principalLabel: call.Principal}
			pod.Metadata.Annotations = map[string]string{poolAnnotation: "standard", workspaceKeyAnnotation: lifecycle.WorkspaceKey(call.Workspace)}
			pod.Metadata.Owners = []leadership.Owner{{UID: "owner"}}
			kube := &deletionTestClient{pod: pod, err: errors.New("sensitive-api-overflow"), events: make(chan string, 1)}
			c := &Controller{
				client: kube, writers: writerManager{serviceName: "controller", serviceUID: "owner"},
				pools:        map[string]controllerPool{"standard": {idle: time.Minute}},
				principals:   map[string]Principal{call.Principal: {Pools: []string{"standard"}}},
				replacements: newReplacementQueue(&memoryJournal{}), crashes: newCrashTracker(time.Now),
			}
			pod.Metadata.Name = c.workspaceName(call)
			c.activity = map[string]activityEntry{pod.Metadata.Name: {last: time.Now().Add(-2 * time.Minute)}}

			// Explicit Stop must still remove an idle workspace with retention enabled.
			c.disableIdleEviction = cause == "deleted-by-request"
			remove := func() error {
				if cause == "idle-timeout" {
					return c.sweepOwned(ctx, pod, pod.Metadata.Name, false)
				}
				_, err := c.Stop(ctx, call)
				return err
			}
			if err := remove(); !errors.Is(err, kube.err) {
				t.Fatalf("deletion returned %v, want the backend error", err)
			}
			key := transitionKey{phase: "deletion", reason: cause}
			if got := c.notices.transitions[pod.Metadata.UID][key]; got != "failed" {
				t.Fatalf("after the failed attempt: %q", got)
			}

			kube.err = nil
			if err := remove(); err != nil {
				t.Fatal(err)
			}
			if got := c.notices.transitions[pod.Metadata.UID][key]; got != "requested" {
				t.Fatalf("after the successful retry: %q", got)
			}
			select {
			case event := <-kube.events:
				if !strings.HasPrefix(event, "SandboxDeleted ") || !strings.Contains(event, cause) || strings.Contains(event, "sensitive-api-overflow") {
					t.Fatalf("unexpected Kubernetes Event: %q", event)
				}
			case <-time.After(time.Second):
				t.Fatal("successful deletion did not write a Kubernetes Event")
			}
		})
	}
}

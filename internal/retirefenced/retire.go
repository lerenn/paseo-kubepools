// Package retirefenced releases one isolated session writer after an operator
// confirms the stopped writer on its node. It never removes session data.
package retirefenced

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
	"github.com/lerenn/paseo-kubepools/internal/sessionstorage"
	"github.com/lerenn/paseo-kubepools/internal/workspaceid"
)

type Kubernetes interface {
	ServiceUID(context.Context, string) (string, error)
	GetWorkspace(context.Context, string) (*leadership.WorkspacePod, error)
	RemoveWorkspaceFinalizer(context.Context, *leadership.WorkspacePod, string) error
}

type Storage interface {
	BoundPod(string) (string, error)
	Retire(string, string) error
}

type Options struct {
	Service, Pod, UID string
	Confirmed, DryRun bool
	Now               time.Time
	Output            io.Writer
}

func Run(ctx context.Context, kube Kubernetes, store Storage, options Options) error {
	if options.Service == "" || options.Pod == "" || options.UID == "" {
		return fmt.Errorf("controller Service, Pod name and Pod UID are required")
	}
	if !options.DryRun && !options.Confirmed {
		return fmt.Errorf("pass --confirm-writer-stopped only after proving the writer is gone on its node")
	}
	if options.Now.IsZero() {
		options.Now = time.Now()
	}
	if options.Output == nil {
		options.Output = io.Discard
	}
	output := json.NewEncoder(options.Output)
	owner, err := kube.ServiceUID(ctx, options.Service)
	if err != nil {
		return err
	}
	pod, err := kube.GetWorkspace(ctx, options.Pod)
	if err != nil {
		return err
	}
	workspace, seconds, err := check(pod, options, owner)
	if err != nil {
		return err
	}
	bound, err := store.BoundPod(workspace)
	if err != nil {
		return err
	}
	if bound != "" && bound != options.Pod {
		return fmt.Errorf("workspace %s is bound to Pod %s, not %s", workspace, bound, options.Pod)
	}
	if err := output.Encode(map[string]any{"step": "verified", "pod": options.Pod, "uid": options.UID, "workspace": workspace, "terminatingSeconds": seconds}); err != nil {
		return err
	}
	if options.DryRun {
		return output.Encode(map[string]string{"step": "dry-run", "wouldRetire": fmt.Sprintf("slots/%s/%s -> workspaces/%s", options.Pod, workspace, workspace), "wouldRelease": sessionstorage.Finalizer})
	}
	if err := store.Retire(options.Pod, workspace); err != nil {
		return err
	}
	if err := output.Encode(map[string]string{"step": "storage-retired", "workspace": workspace}); err != nil {
		return err
	}
	current, err := kube.GetWorkspace(ctx, options.Pod)
	if err != nil {
		return err
	}
	if current == nil {
		return output.Encode(map[string]string{"step": "released", "note": "The Pod was already removed."})
	}
	currentWorkspace, _, err := check(current, options, owner)
	if err != nil {
		return err
	}
	if currentWorkspace != workspace {
		return fmt.Errorf("Pod %s changed workspace assignment; its finalizer remains", options.Pod)
	}
	if err := kube.RemoveWorkspaceFinalizer(ctx, current, sessionstorage.Finalizer); err != nil {
		return err
	}
	return output.Encode(map[string]string{"step": "released", "pod": options.Pod, "uid": options.UID, "finalizer": sessionstorage.Finalizer})
}

func check(pod *leadership.WorkspacePod, options Options, owner string) (string, int, error) {
	if pod == nil {
		return "", 0, fmt.Errorf("Pod %s no longer exists", options.Pod)
	}
	metadata := pod.Metadata
	if metadata.UID != options.UID || metadata.Name != options.Pod {
		return "", 0, fmt.Errorf("Pod identity changed; check the current name and UID")
	}
	owned := owner != "" && slices.ContainsFunc(metadata.Owners, func(ref leadership.Owner) bool { return ref.UID == owner })
	if !owned || !workspaceid.Valid(metadata.Name) || metadata.Labels["app.kubernetes.io/managed-by"] != "paseo-pool-controller" ||
		metadata.Labels["app.kubernetes.io/instance"] != options.Service {
		return "", 0, fmt.Errorf("Pod %s is not a workspace of this controller", options.Pod)
	}
	if !slices.Contains(metadata.Finalizers, sessionstorage.Finalizer) {
		return "", 0, fmt.Errorf("Pod %s no longer holds the session-writer finalizer", options.Pod)
	}
	workspace, claimed := metadata.Labels["paseo.dev/assignment"]
	if !claimed && metadata.Labels["paseo.dev/pool"] == "" {
		workspace = metadata.Name
	}
	if !workspaceid.Valid(workspace) || metadata.DeletionTimestamp == nil || pod.SessionWriterStopped() ||
		options.Now.Sub(*metadata.DeletionTimestamp) < 10*time.Minute {
		return "", 0, fmt.Errorf("Pod %s is not a stuck workspace writer that has been terminating for at least 10 minutes", options.Pod)
	}
	return workspace, int(options.Now.Sub(*metadata.DeletionTimestamp) / time.Second), nil
}

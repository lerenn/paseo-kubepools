package controller

import (
	"context"
	"github.com/lerenn/paseo-kubepools/internal/workspaceid"
	"time"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
)

type podInventoryRow struct {
	Name          string     `json:"name"`
	Namespace     string     `json:"namespace"`
	Pool          string     `json:"profile"`
	Privileged    bool       `json:"privileged"`
	ReservationID string     `json:"reservationId,omitempty"`
	WorkspaceSlot string     `json:"workspaceSlot,omitempty"`
	WarmPool      bool       `json:"warmPool"`
	State         string     `json:"state"`
	Phase         string     `json:"phase"`
	Reason        string     `json:"reason,omitempty"`
	CreatedAt     *time.Time `json:"createdAt,omitempty"`
}

func (c *Controller) Pods(ctx context.Context, call Request) (any, error) {
	selector := managedSelector + "," + instanceLabel + "=" + c.writers.serviceName + "," + principalLabel + "=" + call.Principal
	pods, err := c.writers.client.ListWorkspacePods(ctx, selector)
	if err != nil {
		return nil, err
	}
	slots := map[string]string{}
	for current, prior := range c.keys {
		slots[prior] = current
	}
	rows := make([]podInventoryRow, 0, len(pods))
	for _, pod := range pods {
		if !c.writers.owns(&pod, call.Principal) {
			continue
		}
		name := pod.Metadata.Annotations[poolAnnotation]
		if pool, ok := c.pool(call.Principal, name); ok {
			row := inventoryRow(&pod, name, pool.docker)
			key, _ := workspaceid.Pair(row.WorkspaceSlot)
			// Only the correlation key follows the Gateway's current Service.
			if slot, ok := slots[key]; ok {
				row.WorkspaceSlot = slot
			}
			rows = append(rows, row)
		}
	}
	return map[string]any{"pods": rows, "instance": c.writers.serviceName}, nil
}

func inventoryRow(pod *leadership.WorkspacePod, pool string, privileged bool) podInventoryRow {
	status := podStatus(pod)
	slot := slotWorkspace(pod)
	row := podInventoryRow{
		Name: pod.Metadata.Name, Namespace: pod.Metadata.Namespace,
		Pool: pool, Privileged: privileged,
		WorkspaceSlot: slot,
		WarmPool:      slot == "",
		Phase:         status.Phase, Reason: limitMessage(inventoryReason(pod)),
	}
	if id := pod.Metadata.Labels[reservationLabel]; reservationID.MatchString(id) {
		row.ReservationID = id
	}
	switch {
	case status.Deleting:
		row.State = "terminating"
	case status.Phase == "Failed" || status.Phase == "Succeeded":
		row.State = "terminated"
	case status.Ready:
		row.State = "ready"
	case status.Phase == "Unknown":
		row.State = "unknown"
	default:
		row.State = "starting"
		row.CreatedAt = pod.Metadata.CreationTimestamp
	}
	return row
}

func inventoryReason(pod *leadership.WorkspacePod) string {
	if pod.Status.Reason != "" {
		return pod.Status.Reason
	}
	for _, containers := range [][]leadership.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, container := range containers {
			if waiting := container.State.Waiting; waiting != nil && waiting.Reason != "" {
				return waiting.Reason
			}
		}
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == "PodScheduled" && condition.Status == "False" {
			return condition.Reason
		}
	}
	return ""
}

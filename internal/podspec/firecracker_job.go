package podspec

import (
	"crypto/sha256"
	"fmt"
	"regexp"
)

const FirecrackerWorkspaceLabel = "paseo.dev/firecracker-workspace"

var firecrackerGuestName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`)

// FirecrackerJob builds a single-guest worker owned by the requesting sandbox
// Pod. The guest disk is streamed into the worker after it is scheduled.
func (p Profile) FirecrackerJob(workspaceName, workspaceUID, guestName string) (Object, error) {
	if !firecrackerResourceName.MatchString(p.FirecrackerResource) || p.FirecrackerImage == "" || workspaceName == "" || workspaceUID == "" ||
		!firecrackerGuestName.MatchString(guestName) {
		return nil, fmt.Errorf("invalid Firecracker worker configuration")
	}
	name := FirecrackerJobName(workspaceUID, guestName)
	labels := map[string]string{FirecrackerWorkspaceLabel: workspaceUID}
	worker := firecrackerSidecar(p.FirecrackerImage, p.FirecrackerResource, Object{
		"name": firecrackerName, "mountPath": firecrackerMount,
	})
	worker["args"] = []string{"await-guest", guestName}

	return Object{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata": Object{
			"name": name, "labels": labels,
			"ownerReferences": []Object{{
				"apiVersion": "v1", "kind": "Pod", "name": workspaceName, "uid": workspaceUID,
			}},
		},
		"spec": Object{
			"backoffLimit": 0, "ttlSecondsAfterFinished": 300,
			"template": Object{
				"metadata": Object{"labels": labels},
				"spec": Object{
					"automountServiceAccountToken": false,
					"restartPolicy":                "Never",
					"enableServiceLinks":           false,
					"nodeSelector":                 p.JobSelector,
					"containers":                   []Object{worker},
					"volumes": []Object{{
						"name":     firecrackerName,
						"emptyDir": Object{"sizeLimit": "12Gi"},
					}},
				},
			},
		},
	}, nil
}

func FirecrackerJobName(workspaceUID, guestName string) string {
	id := sha256.Sum256([]byte(workspaceUID + "\x00" + guestName))
	return fmt.Sprintf("fc-%x", id[:16])
}

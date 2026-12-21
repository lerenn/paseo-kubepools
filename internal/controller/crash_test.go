package controller

import (
	"encoding/json"
	"testing"

	"github.com/lerenn/paseo-kubepools/internal/leadership"
)

func TestPodFailure(t *testing.T) {
	const spec = `"spec":{"containers":[{"name":"main","resources":{"limits":{"memory":"6Gi"}}},{"name":"docker"}]}`
	cases := []struct {
		name, metadata, status, description string
	}{
		{name: "running", status: `{"phase":"Running","containerStatuses":[{"name":"main","state":{"running":{}}}]}`},
		{name: "pending", status: `{"phase":"Pending"}`},
		{name: "reported OOM", status: `{"phase":"Running","containerStatuses":[{"name":"main","state":{"terminated":{"reason":"OOMKilled","exitCode":137}}}]}`,
			description: "OOMKilled in main (limit 6Gi)"},
		{name: "likely OOM", status: `{"phase":"Running","containerStatuses":[{"name":"main","state":{"terminated":{"reason":"Error","exitCode":137}}}]}`,
			description: "Killed in main (exit code 137, likely out of memory; limit 6Gi)"},
		{name: "sidecar", status: `{"phase":"Running","containerStatuses":[{"name":"main","state":{"running":{}}},{"name":"docker","state":{"terminated":{"reason":"Error","exitCode":1}}}]}`,
			description: "Error in docker (exit code 1)"},
		{name: "normal exit", status: `{"phase":"Succeeded","containerStatuses":[{"name":"main","state":{"terminated":{"reason":"Completed","exitCode":0}}}]}`,
			description: "Completed in main (exit code 0)"},
		{name: "eviction overrides container exit", status: `{"phase":"Failed","reason":"Evicted","message":"Node low on memory.","containerStatuses":[{"name":"main","state":{"terminated":{"reason":"Error","exitCode":137}}}]}`,
			description: "Evicted: Node low on memory."},
		{name: "init failure", status: `{"phase":"Failed","initContainerStatuses":[{"name":"setup","state":{"terminated":{"reason":"Error","exitCode":2}}}]}`,
			description: "Error in setup (exit code 2)"},
		{name: "deleting", metadata: `"metadata":{"deletionTimestamp":"2026-12-02T15:00:00Z"},`,
			status: `{"phase":"Failed","reason":"Evicted"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var pod leadership.WorkspacePod
			if err := json.Unmarshal([]byte("{"+tc.metadata+spec+`,"status":`+tc.status+"}"), &pod); err != nil {
				t.Fatal(err)
			}
			failure := podFailure(&pod)
			if tc.description == "" {
				if failure != nil {
					t.Fatalf("unexpected failure: %+v", failure)
				}
			} else if failure == nil || failure.describe() != tc.description {
				t.Fatalf("want %q, got %+v", tc.description, failure)
			}
		})
	}
}

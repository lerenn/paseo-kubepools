package parking

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStrictParkingInput(t *testing.T) {
	for _, body := range []string{
		`{"workspaceId":"example","operationId":""}`,
		`{"workspaceId":"example","expectedRevision":"x"}`,
		`{"workspaceId":"example","privileged":true}`,
		`{"workspaceId":"example","workspace\u0049d":"other"}`,
		`{"workspaceId":"example","operationId":null}`,
		`{"workspaceId":"example"}{}`,
		`{"WorkspaceId":"example"}`,
		strings.Repeat(" ", MaxBody) + `{"workspaceId":"example"}`,
	} {
		if _, ok := ParseRequest(strings.NewReader(body), "status"); ok {
			t.Fatal("invalid query")
		}
	}
	for _, action := range []string{"status", "park", "requeue", "restore"} {
		_, ok := ParseRequest(strings.NewReader(`{"workspaceId":"example"}`), action)
		if ok != (action == "status") {
			t.Fatal(action)
		}
	}
}

func TestSnapshotRequiresExactFields(t *testing.T) {
	s := Snapshot{Principal: "one", Sandbox: "work", Profile: "small", Revision: strings.Repeat("b", 64), State: "parking",
		Operation: &Operation{Action: "park", ID: "one", ExpectedRevision: strings.Repeat("a", 64)}}
	valid, _ := json.Marshal(s)
	for _, tc := range []struct{ from, to string }{
		{`"id"`, `"id":"one","id"`},
		{`"action"`, `"Action"`},
		{`"canPark":false,`, ""},
		{`"canPark":false`, `"canPark":null`},
		{`"profile"`, `"issuer":"one","profile"`},
	} {
		if _, ok := ParseSnapshot(strings.NewReader(strings.Replace(string(valid), tc.from, tc.to, 1))); ok {
			t.Fatal(tc.from)
		}
	}
	if v, ok := ParseSnapshot(strings.NewReader(string(valid))); !ok || !v.Matches("one", "work", "one") {
		t.Fatal("valid snapshot refused")
	}
}

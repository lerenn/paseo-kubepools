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
	s := Snapshot{Principal: "one", Sandbox: "work", Pool: "small", Revision: strings.Repeat("b", 64), State: "parking",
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

func TestLogicalWorkspaceIDs(t *testing.T) {
	ids := []string{"repo/feature", "repo%2Ffeature", "repo//feature", "../x", "é", "e\u0301", "作業/🌍", "�", `\uD800`, strings.Repeat("🌍", 100)}
	seen := map[string]bool{}
	for _, id := range ids {
		for _, action := range []string{"status", "park", "requeue"} {
			req := Request{WorkspaceID: id, OperationID: "op-1"}
			if action != "status" {
				req.ExpectedRevision = strings.Repeat("a", 64)
			}
			data, err := json.Marshal(req)
			q, ok := ParseGatewayRequest(strings.NewReader(string(data)), action)
			if err != nil || !ok || q.Request != req {
				t.Fatal("gateway lost exact identity", id, action, err)
			}
			if _, ok := ParseRequest(strings.NewReader(string(data)), action); ok {
				t.Fatal("logical ID accepted as a backend ID", id)
			}
			result, err := json.Marshal(q.Unknown())
			v, ok := ParseResult(strings.NewReader(string(result)), action, req)
			if err != nil || !ok || v.WorkspaceID != id {
				t.Fatal("response mismatch", id)
			}
			if action == "status" {
				if seen[q.WorkspaceID] {
					t.Fatal("alias", id)
				}
				seen[q.WorkspaceID] = true
			}
		}
	}
	for _, input := range []string{
		`""`, `"abc\u0000def"`, `"\ud800"`, `"\udc00"`, `"\ud800\ud800"`, `"\udc00\ud800"`, `"\ud800\\uDC00"`,
		`"` + string([]byte{0xff}) + `"`, `"` + strings.Repeat("a", 201) + `"`, `"` + strings.Repeat("🌍", 100) + `a"`,
	} {
		if _, ok := ParseGatewayRequest(strings.NewReader(`{"workspaceId":`+input+`}`), "status"); ok {
			t.Fatal("accepted invalid identity", input)
		}
	}
	if q, ok := ParseGatewayRequest(strings.NewReader(`{"workspaceId":"\uD83C\uDF0D"}`), "status"); !ok || q.WorkspaceID != "🌍" {
		t.Fatal("escaped scalar rejected")
	}
	for _, op := range []string{"repo/feature", "é", "..", strings.Repeat("a", 201)} {
		if _, ok := ParseGatewayRequest(strings.NewReader(`{"workspaceId":"repo/feature","operationId":"`+op+`"}`), "status"); ok {
			t.Fatal("operation grammar broadened")
		}
	}
}

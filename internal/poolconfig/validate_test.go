package poolconfig

import "testing"

func TestCanonicalSettings(t *testing.T) {
	for _, gateway := range []bool{false, true} {
		for _, raw := range []string{
			`{"legacyWorkspaceNames":false}`, `{"legacyWorkspaceNames":true}`,
			`{"profiles":{},"pools":{}}`, `{"profiles":{"a":{}}}`,
			`{"principals":{"user":{"profiles":[],"pools":[]}}}`,
			`{"workloadAPI":{"Profiles":{"b":{}}}}`,
			`{"principals":{},"Principals":{"other":{"Profiles":["s"]}}}`, `{"sandbox":{}}`,
		} {
			if Validate([]byte(raw), gateway) == nil {
				t.Error("accepted", raw)
			}
		}
		if err := Validate([]byte(`{"pools":{"profile":{"securityContext":{"seccompProfile":{"type":"RuntimeDefault"}}}},"principals":{"profiles":{"pools":["profile"]}},"workloadAPI":{"pools":{}}}`), gateway); err != nil {
			t.Fatal(err)
		}
	}
	if Validate([]byte(`{"pools":{"a":{"poolChange":"immediate","profileChange":"immediate"}}}`), false) == nil ||
		Validate([]byte(`{"Pools":{"a":{"pool":"x","profile":"x"}}}`), true) == nil {
		t.Fatal("duplicate spellings accepted")
	}
}

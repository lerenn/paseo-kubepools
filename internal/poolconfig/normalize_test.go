package poolconfig

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestInputAliases(t *testing.T) {
	for _, tc := range []struct {
		gateway      bool
		old, current string
	}{
		{true, `{"profiles":{"profile":{"profile":"pool"}},"principals":{"profiles":{"profiles":["profile"]}}}`, `{"pools":{"profile":{"pool":"pool"}},"principals":{"profiles":{"pools":["profile"]}}}`},
		{false, `{"profiles":{"small":{"securityContext":{"seccompProfile":{"type":"RuntimeDefault"}}}},"workloadAPI":{"Profiles":{"small":{}}}}`, `{"pools":{"small":{"securityContext":{"seccompProfile":{"type":"RuntimeDefault"}}}},"workloadAPI":{"pools":{"small":{}}}}`},
	} {
		for _, input := range []string{tc.old, tc.current} {
			got, err := Normalize([]byte(input), tc.gateway)
			var actual, expected any
			if err != nil || json.Unmarshal(got, &actual) != nil || json.Unmarshal([]byte(tc.current), &expected) != nil || !reflect.DeepEqual(actual, expected) {
				t.Fatalf("normalize %s got %s, %v", input, got, err)
			}
		}
	}
	if _, err := Normalize([]byte(`{"profiles":{"a":{"profileChange":"immediate"}},"pools":{"a":{"poolChange":"immediate"}}}`), false); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		`{"profiles":{"a":{"profile":"small"}},"pools":{"a":{"pool":"small"}}}`,
		`{"pools":{"a":{"pool":"small","profile":"small"}},"profiles":{"a":{"profile":"small","pool":"small"}}}`,
		`{"principals":{"caller":{"profiles":[],"pools":[]}}}`,
		`{"workloadAPI":{"pools":{},"Profiles":{}}}`,
	} {
		if _, err := Normalize([]byte(raw), true); err != nil {
			t.Fatalf("rejected equivalent values %s: %v", raw, err)
		}
	}
	for _, raw := range []string{`{"pools":{},"profiles":{"other":{}}}`, `{"principals":{"caller":{"profiles":[],"pools":["a"]}}}`, `{"pools":{"a":{"pool":"current","profile":"old"}}}`, `{"workloadAPI":{"pools":{},"Profiles":{"x":{}}}}`, `{"pools":{"a":{"n":9007199254740992}},"profiles":{"a":{"n":9007199254740993}}}`} {
		if _, err := Normalize([]byte(raw), true); err == nil {
			t.Fatalf("accepted conflicting config %s", raw)
		}
	}
}

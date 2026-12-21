package workspaceid

import (
	"strings"
	"testing"
)

func TestOnlyGeneratedKeysShareAnIdentity(t *testing.T) {
	digest := strings.Repeat("a0", 16)
	for _, key := range []string{Prefix + digest, LegacyPrefix + digest} {
		current, old := Pair(key)
		if !Valid(key) || current != Prefix+digest || old != LegacyPrefix+digest {
			t.Fatal(key)
		}
	}
	for _, key := range []string{"sbx-project", "workspace-project", Prefix + digest + "a", LegacyPrefix + strings.ToUpper(digest), LegacyPrefix + digest[1:], "../" + Prefix + digest} {
		current, old := Pair(key)
		if Valid(key) || current != key || old != key {
			t.Fatal(key)
		}
	}
}

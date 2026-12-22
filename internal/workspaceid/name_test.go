package workspaceid

import (
	"strings"
	"testing"
)

func TestCanonicalKeyOnly(t *testing.T) {
	digest := strings.Repeat("a0", 16)
	if !Valid(Prefix + digest) {
		t.Fatal("valid key refused")
	}
	for _, key := range []string{"sbx-" + digest, "wks_" + digest, Prefix + "project", Prefix + digest + "a", Prefix + strings.ToUpper(digest), Prefix + digest[1:], "../" + Prefix + digest} {
		if Valid(key) {
			t.Fatal(key)
		}
	}
}

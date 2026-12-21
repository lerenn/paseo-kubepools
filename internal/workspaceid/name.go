// Package workspaceid maps only generated instance keys. A Paseo workspace ID
// is opaque and must never be passed through prefix substitution.
package workspaceid

import (
	"regexp"
	"strings"
)

const Prefix = "workspace-"
const LegacyPrefix = "sbx-"

var generated = regexp.MustCompile("^(workspace|sbx)-[0-9a-f]{32}$")

func Valid(name string) bool { return generated.MatchString(name) }

// Pair returns the preferred and historical names for a generated key.
// Locking unrelated identifiers must remain an exact string comparison.
func Pair(name string) (string, string) {
	if !Valid(name) {
		return name, name
	}
	_, suffix, _ := strings.Cut(name, "-")
	return Prefix + suffix, LegacyPrefix + suffix
}

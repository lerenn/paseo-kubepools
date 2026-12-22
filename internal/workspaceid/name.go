// Package workspaceid validates generated instance keys. Paseo workspace IDs are opaque.
package workspaceid

import "regexp"

const Prefix = "workspace-"

var generated = regexp.MustCompile("^" + Prefix + "[0-9a-f]{32}$")

func Valid(name string) bool { return generated.MatchString(name) }

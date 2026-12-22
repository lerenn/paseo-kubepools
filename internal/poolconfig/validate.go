// Package poolconfig checks configuration boundaries without rewriting the
// ordered pool definitions or inspecting arbitrary Pod specs and user IDs.
package poolconfig

import (
	"encoding/json"
	"fmt"
	"strings"
)

type object = map[string]json.RawMessage

func reject(fields object, key, replacement string) error {
	for name := range fields {
		if strings.EqualFold(name, key) {
			return fmt.Errorf("removed %s setting: %s", key, replacement)
		}
	}
	return nil
}

func Validate(raw []byte, gateway bool) error {
	var root object
	if err := json.Unmarshal(raw, &root); err != nil {
		return err
	}
	if err := reject(root, "legacyWorkspaceNames", "use a canonical workspace store"); err != nil {
		return err
	}
	if err := reject(root, "profiles", "use pools and preserve field order"); err != nil {
		return err
	}
	if err := reject(root, "sandbox", "use pool defaults in each pool"); err != nil {
		return err
	}
	// encoding/json matches struct fields case-insensitively. Inspect every
	// matching section, including when a second spelling is also present.
	for name, data := range root {
		key := strings.ToLower(name)
		var entries map[string]object
		switch key {
		case "workloadapi":
			var fields object
			if err := json.Unmarshal(data, &fields); err != nil {
				return err
			}
			if err := reject(fields, "profiles", "use pools"); err != nil {
				return err
			}
			continue
		case "pools", "principals":
		default:
			continue
		}
		if err := json.Unmarshal(data, &entries); err != nil {
			return err
		}
		for _, fields := range entries {
			if key == "principals" {
				if err := reject(fields, "profiles", "use pools"); err != nil {
					return err
				}
			} else if gateway {
				if err := reject(fields, "profile", "use pool"); err != nil {
					return err
				}
			} else if err := reject(fields, "profileChange", "use poolChange"); err != nil {
				return err
			}
		}
	}
	return nil
}

// Package poolconfig reads both generations of the controller and Gateway
// configuration. Protocol messages and stored route records keep their keys.
package poolconfig

import (
	"encoding/json"
	"fmt"
)

type object = map[string]json.RawMessage

func alias(fields object, canonical, legacy string) error {
	if old, ok := fields[legacy]; ok {
		if _, duplicate := fields[canonical]; duplicate {
			return fmt.Errorf("set only %s or its legacy spelling %s", canonical, legacy)
		}
		fields[canonical] = old
		delete(fields, legacy)
	}
	return nil
}

// Normalize never walks into arbitrary Pod specs or treats a user ID as a key
// to rename. Preserve the order of the fields within each raw pool definition.
func Normalize(raw []byte, gateway bool) ([]byte, error) {
	var root object
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, err
	}
	if err := alias(root, "pools", "profiles"); err != nil {
		return nil, err
	}
	for _, key := range []string{"principals", "pools", "workloadAPI"} {
		data, ok := root[key]
		if !ok || key == "pools" && !gateway {
			continue
		}
		var entries object
		if key == "workloadAPI" {
			entries = object{key: data}
		} else if err := json.Unmarshal(data, &entries); err != nil {
			return nil, err
		}
		for id, entry := range entries {
			var fields object
			if err := json.Unmarshal(entry, &fields); err != nil {
				return nil, err
			}
			var err error
			switch key {
			case "pools":
				err = alias(fields, "pool", "profile")
			case "workloadAPI":
				for _, old := range []string{"Profiles", "profiles", "Pools"} {
					if err = alias(fields, "pools", old); err != nil {
						break
					}
				}
			default:
				err = alias(fields, "pools", "profiles")
			}
			if err != nil {
				return nil, fmt.Errorf("%s.%s: %w", key, id, err)
			}
			entries[id], err = json.Marshal(fields)
			if err != nil {
				return nil, err
			}
		}
		if key == "workloadAPI" {
			root[key] = entries[key]
		} else {
			encoded, err := json.Marshal(entries)
			if err != nil {
				return nil, err
			}
			root[key] = encoded
		}
	}
	return json.Marshal(root)
}

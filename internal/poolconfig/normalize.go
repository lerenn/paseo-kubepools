// Package poolconfig reads both generations of the controller and Gateway
// configuration. Protocol messages and stored route records keep their keys.
package poolconfig

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/lerenn/paseo-kubepools/internal/podspec"
)

type object = map[string]json.RawMessage

func alias(fields object, canonical, legacy string) error {
	if old, ok := fields[legacy]; ok {
		if current, duplicate := fields[canonical]; duplicate {
			// Compare objects independent of key order without losing integer
			// precision or re-encoding the chosen pool and changing its revision.
			var a, b any
			left, right := json.NewDecoder(bytes.NewReader(current)), json.NewDecoder(bytes.NewReader(old))
			left.UseNumber()
			right.UseNumber()
			if left.Decode(&a) != nil || right.Decode(&b) != nil || !reflect.DeepEqual(a, b) {
				return fmt.Errorf("%s and %s must agree", canonical, legacy)
			}
		} else {
			fields[canonical] = old
		}
		delete(fields, legacy)
	}
	return nil
}

// Compare old and new parent maps after resolving only their documented
// child aliases. Keep the original raw definitions for revision hashing.
func comparePools(root object, gateway bool) error {
	if root["pools"] == nil || root["profiles"] == nil {
		return nil
	}
	canonical, old := "poolChange", "profileChange"
	if gateway {
		canonical, old = "pool", "profile"
	}
	comparable := object{}
	for _, key := range []string{"pools", "profiles"} {
		var entries map[string]object
		if err := json.Unmarshal(root[key], &entries); err != nil {
			return err
		}
		for _, fields := range entries {
			if err := alias(fields, canonical, old); err != nil {
				return err
			}
		}
		data, err := json.Marshal(entries)
		if err != nil {
			return err
		}
		comparable[key] = data
	}
	if err := alias(comparable, "pools", "profiles"); err != nil {
		return err
	}
	if !gateway {
		var oldPools, pools object
		if err := json.Unmarshal(root["profiles"], &oldPools); err != nil {
			return err
		}
		if err := json.Unmarshal(root["pools"], &pools); err != nil {
			return err
		}
		for id, data := range pools {
			same, err := podspec.SamePoolRevisions(oldPools[id], data)
			if err != nil {
				return fmt.Errorf("pool %q: %w", id, err)
			}
			if !same {
				return fmt.Errorf("pool %q would change revision: copy the original field order from profiles into pools, including nested objects", id)
			}
		}
	}
	delete(root, "profiles")
	return nil
}

// Normalize never walks into arbitrary Pod specs or treats a user ID as a key
// to rename. Preserve the order of the fields within each raw pool definition.
func Normalize(raw []byte, gateway bool) ([]byte, error) {
	var root object
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, err
	}
	if err := comparePools(root, gateway); err != nil {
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

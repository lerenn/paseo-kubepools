package podspec

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
)

type jsonField struct {
	key   string
	value string
}

type orderedJSON []jsonField

// MountSelectionKey and Mount.Revision preserve existing ConfigMap selections
// across a controller upgrade. Enabled states refer to this exact mount.
func MountSelectionKey(principal, pool string) string {
	return hashString("[" + jsString(principal) + "," + jsString(pool) + "]")
}

func (m Mount) Revision(id string) string {
	return hashString(orderedJSON{
		{"id", jsString(id)}, {"claimName", jsString(m.ClaimName)}, {"subPath", jsString(m.SubPath)},
		{"mountPath", jsString(m.MountPath)}, {"access", jsString(access(m.Access))},
	}.render())
}

// SamePoolRevisions checks both persisted identifiers before a config reader
// discards a duplicate definition. Semantic JSON equality alone is insufficient.
func SamePoolRevisions(a, b []byte) (bool, error) {
	execA, settingsA, err := executionRevisions(a)
	if err != nil {
		return false, err
	}
	execB, settingsB, err := executionRevisions(b)
	return execA == execB && settingsA == settingsB, err
}

// Node's revisions hash JSON.stringify output. Preserve normal object-key
// order from the configuration while spelling JSON scalars the same way.
func executionRevisions(data []byte) (string, string, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return "", "", errors.New("pool must be an object")
	}
	fields, err := readFields(decoder)
	if err != nil {
		return "", "", err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return "", "", errors.New("invalid pool JSON")
	}
	// Under either spelling keep the old key and its original position.
	// With both spellings, dropping either must produce the same revision.
	current := slices.IndexFunc(fields, func(f jsonField) bool { return f.key == "poolChange" })
	legacy := slices.IndexFunc(fields, func(f jsonField) bool { return f.key == "profileChange" })
	if current >= 0 && legacy >= 0 {
		if fields[current].value != fields[legacy].value {
			return "", "", errors.New("poolChange and profileChange must agree")
		}
		for _, field := range fields[min(current, legacy)+1 : max(current, legacy)] {
			if field.key != "optionalMounts" && field.key != "warmPoolSizing" {
				return "", "", errors.New("keep poolChange next to profileChange to preserve the original field order")
			}
		}
		fields = slices.Delete(fields, current, current+1)
	} else if current >= 0 {
		fields[current].key = "profileChange"
	}
	encode := func(skip ...string) string {
		var kept orderedJSON
		for _, field := range fields {
			if !slices.Contains(skip, field.key) {
				kept = append(kept, field)
			}
		}
		return hashString(kept.render())
	}
	return encode("optionalMounts", "warmPoolSizing"), encode("optionalMounts", "label", "description", "idleMinutes", "warmPoolCount", "warmPoolSizing",
		"profileChange", "appendPrivilegedSuffix"), nil
}

func readFields(decoder *json.Decoder) (orderedJSON, error) {
	var fields orderedJSON
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		value, err := readValue(decoder)
		if err != nil {
			return nil, err
		}
		name := key.(string)
		index := slices.IndexFunc(fields, func(field jsonField) bool { return field.key == name })
		if index < 0 {
			fields = append(fields, jsonField{name, value})
		} else {
			fields[index].value = value
		}
	}
	_, err := decoder.Token()
	return fields, err
}

func readValue(decoder *json.Decoder) (string, error) {
	token, err := decoder.Token()
	if err != nil {
		return "", err
	}
	switch value := token.(type) {
	case json.Delim:
		if value == '{' {
			fields, err := readFields(decoder)
			if err != nil {
				return "", err
			}
			return fields.render(), nil
		}
		var elements []string
		for decoder.More() {
			item, err := readValue(decoder)
			if err != nil {
				return "", err
			}
			elements = append(elements, item)
		}
		_, err := decoder.Token()
		return "[" + strings.Join(elements, ",") + "]", err
	case string:
		return jsString(value), nil
	case json.Number:
		number, err := value.Float64()
		if err != nil {
			return "", err
		}
		if number == 0 {
			return "0", nil
		}
		data, err := json.Marshal(number)
		return string(data), err
	default:
		data, err := json.Marshal(value)
		return string(data), err
	}
}

func (j orderedJSON) render() string {
	index := func(key string) (uint64, bool) {
		value, err := strconv.ParseUint(key, 10, 32)
		return value, err == nil && value < 4294967295 && strconv.FormatUint(value, 10) == key
	}
	slices.SortStableFunc(j, func(a, b jsonField) int {
		left, aNumeric := index(a.key)
		right, bNumeric := index(b.key)
		switch {
		case aNumeric && bNumeric:
			return cmp.Compare(left, right)
		case aNumeric:
			return -1
		case bNumeric:
			return 1
		default:
			return 0
		}
	})
	var out strings.Builder
	out.WriteByte('{')
	for i, field := range j {
		if i > 0 {
			out.WriteByte(',')
		}
		out.WriteString(jsString(field.key))
		out.WriteByte(':')
		out.WriteString(field.value)
	}
	out.WriteByte('}')
	return out.String()
}

func jsString(value string) string {
	var out strings.Builder
	out.WriteByte('"')
	const hex = "0123456789abcdef"
	for _, r := range value {
		switch r {
		case '"', '\\':
			out.WriteByte('\\')
			out.WriteRune(r)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			if r < 32 {
				out.WriteString(`\u00`)
				out.WriteByte(hex[r>>4])
				out.WriteByte(hex[r&15])
			} else {
				out.WriteRune(r)
			}
		}
	}
	out.WriteByte('"')
	return out.String()
}

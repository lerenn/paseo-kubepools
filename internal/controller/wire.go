package controller

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/lerenn/paseo-kubepools/internal/podspec"
)

func wireJSON(value any) []byte {
	// All callers pass known serializable strings, string slices, or wire
	// structs. The output must match JSON.stringify for on-disk identifiers.
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		panic(err)
	}
	out := bytes.TrimSuffix(buffer.Bytes(), []byte{'\n'})
	// Go always escapes U+2028/U+2029. JavaScript preserves them. Ignore the
	// encoder's escaped backslashes so literal "\\u2028" stays a literal.
	var normalized []byte
	for index := 0; index < len(out); index++ {
		value := out[index]
		if value != '\\' || index+1 == len(out) {
			normalized = append(normalized, value)
			continue
		}
		if index+5 < len(out) && (string(out[index:index+6]) == `\u2028` || string(out[index:index+6]) == `\u2029`) {
			normalized = append(normalized, 0xe2, 0x80, 0xa8+out[index+5]-'8')
			index += 5
			continue
		}
		normalized = append(normalized, value, out[index+1])
		index++
	}
	return normalized
}

func revision(value any) string {
	digest := sha256.Sum256(wireJSON(value))
	return hex.EncodeToString(digest[:])
}

func instanceName(service, principal, workspace string) string {
	return podspec.WorkspaceName(principal, workspace, service)
}

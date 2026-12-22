package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

var routeFilename = regexp.MustCompile(`^[a-f0-9]{64}\.json$`)

type Record struct {
	Alias      string `json:"alias"`
	Backend    string `json:"backend"`
	Pool       string `json:"profile"`
	Origin     string `json:"origin"`
	Privileged bool   `json:"privileged"`
	Principal  string `json:"principal"`
}

// WorkspaceKey and WorkspacePath preserve the identifiers of existing workspaces.
func WorkspaceKey(principal, workspace string) string {
	return pairHash(principal, workspace)
}

func WorkspacePath(key, alias string) string {
	return "/v1/sandboxes/gw-" + pairHash(key, alias)
}

func pairHash(first, second string) string {
	data := "[" + jsJSONString(first) + "," + jsJSONString(second) + "]"
	hash := sha256.Sum256([]byte(data))
	return hex.EncodeToString(hash[:])
}

// Unlike encoding/json, JSON.stringify emits U+2028 and U+2029 literally.
// Build the wire spelling directly so an existing route remains discoverable.
func jsJSONString(s string) string {
	const hexDigits = "0123456789abcdef"
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				b.WriteString(`\u00`)
				b.WriteByte(hexDigits[r>>4])
				b.WriteByte(hexDigits[r&15])
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

type RouteStore struct {
	Directory string
}

// Check verifies persistent route records before a new holder accepts writes.
func (s RouteStore) Check() error {
	if err := syncDirectory(s.Directory); err != nil {
		return err
	}
	entries, err := os.ReadDir(s.Directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if routeFilename.MatchString(entry.Name()) {
			if _, err := s.Load(strings.TrimSuffix(entry.Name(), ".json")); err != nil {
				return fmt.Errorf("check persisted route %s: %w", entry.Name(), err)
			}
		}
	}
	return nil
}

// Load reads and validates a route. A missing route returns os.ErrNotExist.
// Callers authorize the result against the current principal and pool.
func (s RouteStore) Load(key string) (Record, error) {
	if !tokenHash.MatchString(key) {
		return Record{}, fmt.Errorf("invalid route key")
	}
	data, err := os.ReadFile(filepath.Join(s.Directory, key+".json"))
	if err != nil {
		return Record{}, err
	}
	if !utf8.Valid(data) {
		return Record{}, fmt.Errorf("invalid route state encoding")
	}
	var record Record
	if err := json.Unmarshal(data, &record); err != nil {
		return Record{}, err
	}
	// v0.8.20 compares JSON.stringify against a canonical six-field record.
	// Preserve the same fail-closed behavior for missing or extra fields.
	var compact bytes.Buffer
	if err := json.Compact(&compact, data); err != nil {
		return Record{}, err
	}
	canonical, err := encodeRecord(record)
	if err != nil {
		return Record{}, err
	}
	if !bytes.Equal(compact.Bytes(), canonical) {
		return Record{}, fmt.Errorf("route record does not match the canonical storage schema")
	}
	return record, nil
}

// confirmedAbsent runs under the workspace lock. ReadFile also returns
// ENOENT for a missing store or a dangling symlink at the exact filename.
func (s RouteStore) confirmedAbsent(key string, expected os.FileInfo) bool {
	if expected == nil || !expected.IsDir() || !tokenHash.MatchString(key) {
		return false
	}
	if _, err := os.Lstat(filepath.Join(s.Directory, key+".json")); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	dir, err := os.Lstat(s.Directory)
	return err == nil && os.SameFile(dir, expected)
}

// Save persists the record before the Gateway dispatches a workspace creation.
// The deployment must serialize callers across both workspaces and Lease holders.
func (s RouteStore) Save(key string, record Record) (retErr error) {
	if !tokenHash.MatchString(key) {
		return fmt.Errorf("invalid route key")
	}
	data, err := encodeRecord(record)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(s.Directory, key+".*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.Remove(file.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
			retErr = errors.Join(retErr, err)
		}
	}()
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), filepath.Join(s.Directory, key+".json")); err != nil {
		return err
	}
	return syncDirectory(s.Directory)
}

func encodeRecord(record Record) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(record); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte{'\n'}), nil
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}

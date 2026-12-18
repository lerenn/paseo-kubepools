//go:build linux

// Package parkingauthority serves a dedicated, opt-in manual parking endpoint.
// Its trust and storage are independent of the requesting controller.
package parkingauthority

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/gateway"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/podspec"
)

var (
	errHeld     = errors.New("parking evidence unavailable")
	id          = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9_.-]{0,199}$")
	challengeID = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")
)

type Config struct {
	Listen         string       `json:"listen"`
	TLSDir         string       `json:"tlsDir"`
	ControllerDNS  string       `json:"controllerDNS"`
	ControllerLeaf string       `json:"controllerLeaf"`
	Service        string       `json:"service"`
	Mode           string       `json:"mode"`
	Assignments    []Assignment `json:"assignments"`
}

type Assignment struct {
	FrontPrincipal string `json:"frontPrincipal"`
	Workspace      string `json:"workspace"`
	Alias          string `json:"alias"`
	Principal      string `json:"principal"`
	Profile        string `json:"profile"`
	Project        string `json:"project"`
	Cycle          string `json:"cycle"`
	Generation     string `json:"generation"`
	Binding        string `json:"binding"`
	ServiceUID     string `json:"serviceUID"`
	LedgerID       string `json:"ledgerID"`
	Directory      string `json:"directory"`
	Device         string `json:"device"`
	Inode          string `json:"inode"`
	HostKey        string `json:"hostKey"`
	AgentKey       string `json:"agentKey"`
	HumanKey       string `json:"humanKey"`
	AgentIssuer    string `json:"agentIssuer"`
	HumanIssuer    string `json:"humanIssuer"`
	HumanSubject   string `json:"humanSubject"`
	CustodyKey     string `json:"custodyKey"`
}

func hash(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func encoded(x any) []byte { b, _ := json.Marshal(x); return b }
func digest(s string) bool {
	b, e := hex.DecodeString(s)
	return e == nil && len(b) == 32 && hex.EncodeToString(b) == s && s != strings.Repeat("0", 64)
}
func positive(s string) bool {
	x, e := strconv.ParseUint(s, 10, 64)
	return e == nil && x > 0 && strconv.FormatUint(x, 10) == s
}
func absolute(s string) bool { return filepath.IsAbs(s) && filepath.Clean(s) == s && s != "/" }
func signature(key, domain string, x any, sig string) bool {
	k, e := hex.DecodeString(key)
	if e != nil || len(k) != ed25519.PublicKeySize {
		return false
	}
	b, e := hex.DecodeString(sig)
	return e == nil && hex.EncodeToString(b) == sig && ed25519.Verify(k, append([]byte(domain+"\x00"), encoded(x)...), b)
}

// Compare the exact JSON shape against the typed representation. Preserve
// optional omissions and reject duplicate keys, aliases and type coercion.
func strict(raw []byte, dst any) bool {
	if !utf8.Valid(raw) || json.Unmarshal(raw, dst) != nil {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	expected := json.NewDecoder(bytes.NewReader(encoded(dst)))
	expected.UseNumber()
	var value any
	if expected.Decode(&value) != nil {
		return false
	}
	var match func(any) bool
	match = func(v any) bool {
		t, e := d.Token()
		if e != nil {
			return false
		}
		switch a := v.(type) {
		case map[string]any:
			if t != json.Delim('{') {
				return false
			}
			for d.More() {
				k, e := d.Token()
				key, ok := k.(string)
				child, found := a[key]
				if e != nil || !ok || !found || !match(child) {
					return false
				}
				delete(a, key)
			}
			last, e := d.Token()
			return e == nil && last == json.Delim('}') && len(a) == 0
		case []any:
			if t != json.Delim('[') {
				return false
			}
			for _, child := range a {
				if !match(child) {
					return false
				}
			}
			last, e := d.Token()
			return e == nil && last == json.Delim(']')
		default:
			return t == v
		}
	}
	if !match(value) {
		return false
	}
	_, e := d.Token()
	return e == io.EOF
}
func bounded(path string, n int64) ([]byte, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, errHeld
	}
	defer f.Close()
	s, e := f.Stat()
	if e != nil || !s.Mode().IsRegular() || s.Size() > n {
		return nil, errHeld
	}
	b, e := io.ReadAll(io.LimitReader(f, n+1))
	if e != nil || int64(len(b)) != s.Size() {
		return nil, errHeld
	}
	return b, nil
}

type pair struct{ principal, sandbox string }
type pool struct {
	targets map[pair]Target
	accept  bool
}
type Target struct {
	life             *lifetime
	services         *Services
	a                Assignment
	pair             pair
	enrollment, leaf string
	accept           bool
}

func enroll(c Config) (pool, error) {
	var zero pool
	addr, e := netip.ParseAddrPort(c.Listen)
	if e != nil || addr.Port() == 0 || addr.Addr().IsUnspecified() || addr.Addr().IsMulticast() || addr.Addr().Zone() != "" ||
		!absolute(c.TLSDir) || !id.MatchString(c.ControllerDNS) || !id.MatchString(c.Service) || !digest(c.ControllerLeaf) ||
		len(c.Assignments) == 0 || (c.Mode != "read-only" && c.Mode != "accept") {
		return zero, errHeld
	}
	p := pool{map[pair]Target{}, c.Mode == "accept"}
	seen := map[string]bool{}
	for _, a := range c.Assignments {
		for _, s := range []string{a.FrontPrincipal, a.Workspace, a.Alias, a.Principal, a.Profile, a.Project, a.Cycle, a.Generation, a.ServiceUID, a.LedgerID, a.AgentIssuer, a.HumanIssuer, a.HumanSubject} {
			if !id.MatchString(s) {
				return zero, errHeld
			}
		}
		if !positive(a.Generation) || a.AgentIssuer == a.HumanIssuer || !positive(a.Device) || !positive(a.Inode) || !absolute(a.Directory) || !digest(a.Binding) {
			return zero, errHeld
		}
		pins := map[string]bool{}
		for _, k := range []string{a.HostKey, a.CustodyKey, a.AgentKey, a.HumanKey} {
			if !digest(k) || pins[k] {
				return zero, errHeld
			}
			pins[k] = true
		}
		key := gateway.WorkspaceKey(a.FrontPrincipal, a.Workspace)
		component := strings.TrimPrefix(gateway.SandboxPath(key, a.Alias), "/v1/sandboxes/")
		index := pair{a.Principal, podspec.SandboxName(a.Principal, component, c.Service)}
		if _, ok := p.targets[index]; ok {
			return zero, errHeld
		}
		for _, s := range []string{"route:" + key, "ledger:" + a.LedgerID, "dir:" + a.Directory, "file:" + a.Device + ":" + a.Inode} {
			if seen[s] {
				return zero, errHeld
			}
			seen[s] = true
		}
		h := hash(encoded([]any{"parking.enrollment.v1", c.Service, index.sandbox, a}))
		p.targets[index] = Target{nil, nil, a, index, h, c.ControllerLeaf, p.accept}
	}
	return p, nil
}

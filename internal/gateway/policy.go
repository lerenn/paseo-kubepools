// Package gateway contains the configuration and route-state contracts for the
// Go port of the v0.8.20 sandbox Gateway.
package gateway

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
)

var (
	parkingWorkspace = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,199}$`)
	identifier       = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	tokenHash        = regexp.MustCompile(`^[a-f0-9]{64}$`)
	bearer           = regexp.MustCompile(`^Bearer ([A-Za-z0-9_-]{43,256})$`)
	displayName      = regexp.MustCompile(`^[\pL\pN][\pL\pN ._-]*$`)
)

type Config struct {
	Backends       map[string]BackendConfig   `json:"backends"`
	Profiles       map[string]ProfileConfig   `json:"profiles"`
	Principals     map[string]PrincipalConfig `json:"principals"`
	ClientIdentity string                     `json:"clientIdentity"`
}

type BackendConfig struct {
	URL                string  `json:"url"`
	CAFile             *string `json:"caFile"`
	ClusterDisplayName *string `json:"clusterDisplayName"`
}

type ProfileConfig struct {
	Backend    string `json:"backend"`
	Profile    string `json:"profile"`
	Privileged *bool  `json:"privileged"`
}

type PrincipalConfig struct {
	ManualParking     map[string]string `json:"manualParking,omitempty"`
	TokenSHA256       string            `json:"tokenSha256"`
	Profiles          []string          `json:"profiles"`
	BackendPrincipals map[string]string `json:"backendPrincipals"`
}

type Route struct {
	parkingTarget string
	Record
	CAFile             string
	ClusterDisplayName *string
}

type Principal struct {
	parking map[string]Route
	Name    string
	hash    []byte
	routes  map[string]Route
	aliases []string
}

func (p Principal) Route(alias string) (Route, bool) {
	route, exists := p.routes[alias]
	return route, exists
}

type Policy struct {
	principals []Principal
}

func NewPolicy(cfg Config) (*Policy, error) {
	backends := make(map[string]Route, len(cfg.Backends))
	for name, backend := range cfg.Backends {
		origin, err := canonicalHTTPSOrigin(backend.URL)
		if !identifier.MatchString(name) || err != nil {
			return nil, fmt.Errorf("backend %q requires an ID and an HTTPS origin", name)
		}
		ca := "/credentials/ca.crt"
		if backend.CAFile != nil {
			ca = *backend.CAFile
		}
		var label *string
		if backend.ClusterDisplayName != nil {
			value := strings.TrimSpace(*backend.ClusterDisplayName)
			if !displayName.MatchString(value) || len(utf16.Encode([]rune(value))) > 80 {
				return nil, fmt.Errorf("invalid cluster display name for backend %q", name)
			}
			label = &value
		}
		backends[name] = Route{Record: Record{Backend: name, Origin: origin}, CAFile: ca, ClusterDisplayName: label}
	}

	routes := make(map[string]Route, len(cfg.Profiles))
	for alias, profile := range cfg.Profiles {
		route, found := backends[profile.Backend]
		if !found || !identifier.MatchString(alias) || !identifier.MatchString(profile.Profile) || profile.Privileged == nil {
			return nil, fmt.Errorf("invalid profile %q", alias)
		}
		route.Alias, route.Profile, route.Privileged = alias, profile.Profile, *profile.Privileged
		routes[alias] = route
	}
	standard, ok := routes["standard"]
	if !ok || standard.Privileged {
		return nil, fmt.Errorf("configure an unprivileged standard alias")
	}
	if docker, ok := routes["docker"]; ok && (!docker.Privileged || docker.Backend == standard.Backend) {
		return nil, fmt.Errorf("the Docker alias requires a separate privileged backend")
	}

	policy := &Policy{}
	hashes := make(map[string]struct{})
	owners := make(map[[2]string]string)
	for name, config := range cfg.Principals {
		if _, exists := hashes[config.TokenSHA256]; exists || !identifier.MatchString(name) || !tokenHash.MatchString(config.TokenSHA256) {
			return nil, fmt.Errorf("gateway principal %q requires a unique token digest", name)
		}
		hashes[config.TokenSHA256] = struct{}{}
		hash, err := hex.DecodeString(config.TokenSHA256)
		if err != nil {
			return nil, err
		}
		principal := Principal{Name: name, hash: hash, routes: make(map[string]Route)}
		for _, alias := range config.Profiles {
			route, ok := routes[alias]
			target := config.BackendPrincipals[route.Backend]
			if !ok || !identifier.MatchString(target) {
				return nil, fmt.Errorf("principal %q requires an explicit backend principal for profile %q", name, alias)
			}
			key := [2]string{route.Backend, target}
			if previous, exists := owners[key]; exists && previous != name {
				return nil, fmt.Errorf("each backend principal must belong to one Gateway principal")
			}
			owners[key] = name
			route.Principal = target
			if _, exists := principal.routes[alias]; !exists {
				principal.aliases = append(principal.aliases, alias)
			}
			principal.routes[alias] = route
		}
		if len(principal.routes) == 0 {
			return nil, fmt.Errorf("principal %q needs at least one approved profile", name)
		}
		if len(config.ManualParking) > 0 {
			principal.parking = make(map[string]Route)
			for workspace, alias := range config.ManualParking {
				route, ok := principal.Route(alias)
				if !ok || !parkingWorkspace.MatchString(workspace) {
					return nil, fmt.Errorf("manual parking requires a valid workspace and a granted profile")
				}
				principal.parking[workspace] = route
			}
		}
		policy.principals = append(policy.principals, principal)
	}
	if len(policy.principals) == 0 {
		return nil, fmt.Errorf("configure at least one gateway principal")
	}
	return policy, nil
}

func (p *Policy) Authenticate(authorization string) (Principal, bool) {
	match := bearer.FindStringSubmatch(authorization)
	if match == nil {
		return Principal{}, false
	}
	hash := sha256.Sum256([]byte(match[1]))
	var principal Principal
	for _, candidate := range p.principals {
		if subtle.ConstantTimeCompare(hash[:], candidate.hash) == 1 {
			principal = candidate
		}
	}
	return principal, principal.Name != ""
}

func canonicalHTTPSOrigin(raw string) (string, error) {
	uri, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	if !strings.EqualFold(uri.Scheme, "https") || uri.Hostname() == "" || uri.User != nil ||
		(uri.EscapedPath() != "" && uri.EscapedPath() != "/") || uri.ForceQuery || uri.RawQuery != "" ||
		uri.Fragment != "" || strings.Contains(raw, "#") {
		return "", fmt.Errorf("invalid HTTPS origin")
	}
	hostname := strings.ToLower(uri.Hostname())
	if strings.Contains(hostname, ":") {
		address, err := netip.ParseAddr(hostname)
		if err != nil || address.Zone() != "" {
			return "", fmt.Errorf("invalid HTTPS IPv6 origin")
		}
		hostname = address.String()
		if address.Is4In6() {
			ip := address.As16()
			hostname = fmt.Sprintf("::ffff:%x:%x", uint16(ip[12])<<8|uint16(ip[13]), uint16(ip[14])<<8|uint16(ip[15]))
		}
		hostname = "[" + hostname + "]"
	}
	if rawPort := uri.Port(); rawPort != "" {
		port, err := strconv.ParseUint(rawPort, 10, 16)
		if err != nil {
			return "", fmt.Errorf("invalid HTTPS origin port")
		}
		if port != 443 {
			hostname += ":" + strconv.FormatUint(port, 10)
		}
	}
	return "https://" + hostname, nil
}

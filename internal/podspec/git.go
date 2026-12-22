package podspec

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lerenn/paseo-kubepools/internal/workspaceid"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const parkedAdmin = "paseo-sandbox-reserved"
const maxSubmodules = 128

type Submodule struct {
	Module string `json:"module"`
	Admin  string `json:"admin"`
}

type GitLayout struct {
	Layout     string      `json:"layout"`
	Admin      string      `json:"admin,omitempty"`
	Parked     bool        `json:"parked,omitempty"`
	Submodules []Submodule `json:"submodules,omitempty"`
}

var (
	gitAdminName   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	gitPathSegment = regexp.MustCompile(`^[A-Za-z0-9._+() @-]{1,255}$`)
	gitConfigName  = regexp.MustCompile(`^GIT_CONFIG_(COUNT|KEY_[0-9]+|VALUE_[0-9]+)$`)
	gitCount       = regexp.MustCompile(`^(0|[1-9][0-9]?)$`)
)

func ParseGitLayout(raw, gitDir json.RawMessage) (GitLayout, error) {
	var layout GitLayout
	var fields map[string]json.RawMessage
	if err := strict(raw, &layout); err != nil {
		return layout, fmt.Errorf("invalid Git layout: %w", err)
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return layout, err
	}
	switch layout.Layout {
	case "none", "standalone":
		if len(gitDir) != 0 || len(fields) != 1 {
			return layout, errors.New("invalid Git layout")
		}
	case "linked":
		var path string
		if err := json.Unmarshal(gitDir, &path); err != nil || path == "" || !gitAdminName.MatchString(layout.Admin) ||
			bytes.Equal(fields["parked"], []byte("null")) || bytes.Equal(fields["submodules"], []byte("null")) {
			return layout, errors.New("linked Git layout requires an admin name and a repository path")
		}
		if len(layout.Submodules) > maxSubmodules {
			return layout, fmt.Errorf("workspace supports at most %d submodule repositories", maxSubmodules)
		}
		seen := make(map[string]bool, len(layout.Submodules))
		for _, sub := range layout.Submodules {
			if !validModulePath(sub.Module) || !validModuleAdmin(sub.Admin) || seen[sub.Module] {
				return layout, errors.New("invalid or duplicate Git submodule layout")
			}
			seen[sub.Module] = true
		}
		for _, sub := range layout.Submodules {
			parts := strings.Split(sub.Module, "/")
			for i := 1; i < len(parts); i++ {
				if seen[strings.Join(parts[:i], "/")] && (parts[i] != "modules" || i == len(parts)-1) {
					return layout, errors.New("overlapping Git submodule layout")
				}
			}
		}
		slices.SortFunc(layout.Submodules, func(a, b Submodule) int { return compareModule(a.Module, b.Module) })
	default:
		return layout, errors.New("this controller requires the workspace's Git layout")
	}
	return layout, nil
}

// Keep the comma and colon annotation delimiters outside the path grammar.
func validGitPathSegment(segment string) bool {
	return gitPathSegment.MatchString(segment) && strings.TrimSpace(segment) == segment &&
		segment != "." && segment != ".." && !strings.EqualFold(segment, ".git")
}

func validModuleAdmin(admin string) bool {
	return len(admin) <= 128 && validGitPathSegment(admin)
}

func validModulePath(path string) bool {
	if len(path) > 1024 {
		return false
	}
	for _, segment := range strings.Split(path, "/") {
		if !validGitPathSegment(segment) || segment == "worktrees" {
			return false
		}
	}
	return true
}

// Module paths are validated ASCII. Match the JS order of punctuation and
// letters, then distinguish lowercase from uppercase for otherwise equal paths.
func compareModule(left, right string) int {
	weight := func(b byte) byte {
		switch b {
		case '_':
			return 1
		case '-':
			return 2
		case '.':
			return 3
		case '/':
			return 4
		default:
			if b >= 'A' && b <= 'Z' {
				return b + ('a' - 'A')
			}
			return b
		}
	}
	var caseDifference int
	for i := 0; i < min(len(left), len(right)); i++ {
		a, b := left[i], right[i]
		if wa, wb := weight(a), weight(b); wa != wb {
			return int(wa) - int(wb)
		}
		if a != b && caseDifference == 0 {
			caseDifference = int(b) - int(a)
		}
	}
	if len(left) != len(right) {
		return len(left) - len(right)
	}
	return caseDifference
}

func (l GitLayout) AdminPath() string {
	if l.Layout != "linked" {
		return ""
	}
	prefix := "worktrees"
	if l.Parked {
		prefix = parkedAdmin
	}
	return prefix + "/" + l.Admin
}

func (l GitLayout) SubmoduleAnnotation() string {
	values := make([]string, len(l.Submodules))
	for i, sub := range l.Submodules {
		values[i] = sub.Module + ":" + sub.Admin
	}
	return strings.Join(values, ",")
}

func SameGitAdmin(a, b string) bool {
	normalize := func(admin string) string {
		if suffix, ok := strings.CutPrefix(admin, parkedAdmin+"/"); ok {
			return "worktrees/" + suffix
		}
		return admin
	}
	return normalize(a) == normalize(b)
}

func MountedSubmodules(annotation string) []string {
	var result []string
	for _, entry := range strings.Split(annotation, ",") {
		if module, _, ok := strings.Cut(entry, ":"); ok {
			result = append(result, module)
		}
	}
	return result
}

func ComposeGitEnvironment(env []Object) ([]Object, error) {
	result := make([]Object, 0, len(env)+5)
	own := make(map[string]string)
	var ordered []Object
	for _, entry := range env {
		name := str(entry["name"])
		if !gitConfigName.MatchString(name) {
			result = append(result, entry)
			continue
		}
		_, duplicate := own[name]
		value, literal := entry["value"].(string)
		_, from := entry["valueFrom"]
		if duplicate || from || !literal {
			return nil, errors.New("Git configuration environment must use unique literal values")
		}
		own[name] = value
		if name != "GIT_CONFIG_COUNT" {
			ordered = append(ordered, entry)
		}
	}
	count := 0
	if len(own) > 0 {
		raw := own["GIT_CONFIG_COUNT"]
		if !gitCount.MatchString(raw) {
			return nil, errors.New("Git configuration requires a count from 0 to 99")
		}
		count, _ = strconv.Atoi(raw)
		if len(own) != count*2+1 {
			return nil, errors.New("Git configuration keys and values must match the declared count")
		}
		for i := 0; i < count; i++ {
			_, key := own[fmt.Sprintf("GIT_CONFIG_KEY_%d", i)]
			_, value := own[fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)]
			if !key || !value {
				return nil, errors.New("Git configuration keys and values must match the declared count")
			}
		}
	}
	result = append(result, ordered...)
	for i, pair := range [][2]string{{"gc.auto", "0"}, {"maintenance.auto", "false"}} {
		result = append(result,
			Object{"name": fmt.Sprintf("GIT_CONFIG_KEY_%d", count+i), "value": pair[0]},
			Object{"name": fmt.Sprintf("GIT_CONFIG_VALUE_%d", count+i), "value": pair[1]},
		)
	}
	return append(result, Object{"name": "GIT_CONFIG_COUNT", "value": strconv.Itoa(count + 2)}), nil
}

func KeptEnvironment(spec Object) []string {
	result := []string{"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM",
		"GIT_CONFIG_GLOBAL", "GIT_SSH_COMMAND", "GIT_SSH", "GIT_CONFIG_COUNT"}
	for _, container := range objects(spec["containers"]) {
		if container["name"] != "main" {
			continue
		}
		for _, entry := range objects(container["env"]) {
			if name := str(entry["name"]); strings.HasPrefix(name, "GIT_") && !slices.Contains(result, name) {
				result = append(result, name)
			}
		}
		break
	}
	return result
}

func WorkspaceName(principal, workspace, instance string) string {
	return workspaceid.Prefix + hashString("[" + jsString(instance) + "," + jsString(principal) + "," + jsString(workspace) + "]")[:32]
}

func hashString(value string) string {
	hash := sha256.Sum256([]byte(value))
	return hex.EncodeToString(hash[:])
}

// EnrollmentKey belongs to the immutable v1 external parking protocol.
func EnrollmentKey(principal, workspace, service string) string {
	return "sbx-" + strings.TrimPrefix(WorkspaceName(principal, workspace, service), workspaceid.Prefix)
}

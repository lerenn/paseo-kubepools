package controller

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/leadership"
	"github.com/lerenn/paseo-kubernetes-sandboxes/internal/podspec"
	"k8s.io/apimachinery/pkg/util/validation"
)

// The authenticated parent Pod selects the template. The caller supplies
// only an identifier, a bounded size and opaque input.
type workloadConfig struct {
	Port                                               uint16
	Audience, ServiceAccount, Path, Stream, SizeHeader string
	MaxSize, MaxBodyBytes                              int64
	Profiles                                           map[string]jobTemplate
}

type jobTemplate struct {
	NamePrefix, OwnerLabel      string
	NodeSelector                map[string]string
	TTLSecondsAfterFinished     int32
	Container                   podspec.Object
	Volumes                     []podspec.Object
	InputCommand, StreamCommand []string
}

var (
	workloadImage   = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)
	workloadID      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`)
	workloadPath    = regexp.MustCompile(`^(/[a-zA-Z0-9_-]+)+$`)
	workloadHeader  = regexp.MustCompile(`^X-[A-Za-z0-9-]+$`)
	invalidWorkload = errors.New("invalid temporary workload configuration")
)

func (cfg *workloadConfig) validate(profiles map[string]controllerProfile) error {
	if cfg.Port == 0 || cfg.Audience == "" || len(validation.IsDNS1123Subdomain(cfg.ServiceAccount)) != 0 || !workloadPath.MatchString(cfg.Path) || !workloadID.MatchString(cfg.Stream) || !workloadHeader.MatchString(cfg.SizeHeader) || cfg.MaxSize < 1 || cfg.MaxBodyBytes < 1 || len(cfg.Profiles) == 0 {
		return invalidWorkload
	}
	for name, t := range cfg.Profiles {
		if _, ok := profiles[name]; !ok || !t.valid() {
			return invalidWorkload
		}
	}
	return nil
}

func (t jobTemplate) valid() bool {
	c := t.Container
	image, _ := c["image"].(string)
	name, _ := c["name"].(string)
	command, _ := c["command"].([]any)
	args, _ := c["args"].([]any)
	security, _ := c["securityContext"].(map[string]any)
	if t.NamePrefix == "" || len(validation.IsDNS1123Label(t.jobName("a", "b"))) != 0 ||
		len(validation.IsQualifiedName(t.OwnerLabel)) != 0 || t.TTLSecondsAfterFinished <= 0 ||
		len(validation.IsDNS1123Label(name)) != 0 || !workloadImage.MatchString(image) ||
		security["allowPrivilegeEscalation"] != false || security["privileged"] != nil && security["privileged"] != false {
		return false
	}
	if len(command) == 0 || len(args) == 0 || len(t.InputCommand) == 0 || len(t.StreamCommand) == 0 ||
		!strings.HasPrefix(t.InputCommand[0], "/") || !strings.HasPrefix(t.StreamCommand[0], "/") {
		return false
	}
	for _, raw := range append(slices.Clone(command), args...) {
		if _, ok := raw.(string); !ok {
			return false
		}
	}
	for k := range c {
		switch k {
		case "name", "image", "imagePullPolicy", "command", "args", "resources", "securityContext", "volumeMounts":
		default:
			return false
		}
	}
	for _, v := range t.Volumes {
		name, _ := v["name"].(string)
		if _, ok := v["emptyDir"].(map[string]any); !ok || len(v) != 2 || len(validation.IsDNS1123Label(name)) != 0 {
			return false
		}
	}
	return true
}

func (t jobTemplate) jobName(uid, id string) string {
	h := sha256.Sum256([]byte(uid + "\x00" + id))
	return fmt.Sprintf("%s%x", t.NamePrefix, h[:16])
}

// Do not expand shell fragments, environment variables or object fields.
func arguments(argv []string, id string, size int64) []string {
	out := slices.Clone(argv)
	for i, a := range out {
		switch a {
		case "${id}":
			out[i] = id
		case "${size}":
			out[i] = strconv.FormatInt(size, 10)
		}
	}
	return out
}

func (t jobTemplate) manifest(p *leadership.SandboxPod, id string) podspec.Object {
	type object = podspec.Object
	uid := p.Metadata.UID
	labels := map[string]string{t.OwnerLabel: uid}
	container := maps.Clone(t.Container)
	args := slices.Clone(container["args"].([]any))
	for i, a := range args {
		if a == "${id}" {
			args[i] = id
		}
	}
	container["args"] = args
	return object{
		"apiVersion": "batch/v1", "kind": "Job",
		"metadata": object{"name": t.jobName(uid, id), "labels": labels, "ownerReferences": []object{{"apiVersion": "v1", "kind": "Pod", "name": p.Metadata.Name, "uid": uid}}},
		"spec": object{"backoffLimit": 0, "ttlSecondsAfterFinished": t.TTLSecondsAfterFinished, "template": object{
			"metadata": object{"labels": labels},
			"spec":     object{"automountServiceAccountToken": false, "restartPolicy": "Never", "enableServiceLinks": false, "nodeSelector": t.NodeSelector, "containers": []object{container}, "volumes": t.Volumes},
		}},
	}
}

func (cfg *workloadConfig) route(r *http.Request) (id string, stream bool) {
	if r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.EscapedPath() != r.URL.Path {
		return "", false
	}
	tail, ok := strings.CutPrefix(r.URL.Path, cfg.Path+"/")
	if !ok {
		return "", false
	}
	id, stream = strings.CutSuffix(tail, "/"+cfg.Stream)
	if !workloadID.MatchString(id) {
		return "", false
	}
	return id, stream
}

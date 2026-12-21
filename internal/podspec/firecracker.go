package podspec

import "regexp"

const (
	firecrackerName            = "firecracker"
	firecrackerMount           = "/run/paseo-firecracker"
	defaultFirecrackerResource = "paseo.dev/firecracker"
)

var firecrackerResourceName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/firecracker$`)

func firecrackerResources(resource string) Object {
	return Object{
		"requests": Object{"cpu": "500m", "memory": "2Gi", "ephemeral-storage": "2Gi"},
		"limits": Object{
			"cpu": "4", "memory": "4Gi", "ephemeral-storage": "12Gi",
			resource: "1",
		},
	}
}

func firecrackerSidecar(image, resource string, mount Object) Object {
	container := restricted(Object{
		"name": firecrackerName, "image": image,
		"command":      []string{"/usr/local/bin/paseo-firecracker"},
		"volumeMounts": []Object{mount},
		"resources":    firecrackerResources(resource),
	})
	security := object(container["securityContext"])
	security["runAsNonRoot"] = false
	security["runAsUser"] = 0
	security["runAsGroup"] = 1000
	security["capabilities"] = Object{"drop": []string{"ALL"}, "add": []string{"NET_ADMIN"}}
	return container
}

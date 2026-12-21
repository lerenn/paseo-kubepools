package podspec

import "slices"

const (
	goCacheName = "go-cache"
	goCachePath = "/tmp/go-cache"
	goCacheSize = "8Gi"
)

func configureGoCache(spec, main Object, profile Profile) {
	spec["volumes"] = append(objects(spec["volumes"]), Object{
		"name": goCacheName,
		"ephemeral": Object{"volumeClaimTemplate": Object{"spec": Object{
			"accessModes": []string{"ReadWriteOnce"}, "storageClassName": profile.GoCacheStorageClass,
			"volumeMode": "Filesystem", "resources": Object{"requests": Object{"storage": goCacheSize}},
		}}},
	})
	mount := Object{"name": goCacheName, "mountPath": goCachePath}
	main["volumeMounts"] = append(objects(main["volumeMounts"]), mount)
	setEnv(main, "GOCACHE", goCachePath)
}

func HasGoCache(pod Pod) bool {
	return slices.ContainsFunc(objects(pod.Spec["volumes"]), func(v Object) bool {
		return v["name"] == goCacheName && v["ephemeral"] != nil
	})
}
